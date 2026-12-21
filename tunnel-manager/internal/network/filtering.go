package network

import (
	"context"
	"errors"
	"maps"
	"math/rand/v2"
	"net/netip"
	"slices"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

var ErrAccessPending = errors.New("tunnel peer access is pending reconciliation")

// A stale snapshot can authorize removals only. Keep the original targets
// intact: the application's removal proof covers exactly those keys.
func (m *Manager) checkServingGrants(name string, s tunnelConfig, revoked removalTargets) error {
	if !grantsExpired(s.grantDeadline()) {
		return nil
	}
	g := m.generation(name)
	r := g.runtime.record
	if r == nil {
		return ErrStaleSnapshot
	}
	if err := m.withdrawStale(r, s, revoked); err != nil {
		// Incidental expirations have no explicit removal proof. Contain
		// them even when the caller's own targets were already absent.
		m.setReady(name, false)
		g.base.rebuild = true
		return errors.Join(ErrStaleSnapshot, ErrAccessPending, err, m.suspendPeerAccess(name, r))
	}
	return ErrStaleSnapshot
}

func (s tunnelConfig) expiredTargets(device *vpn.Device, revoked removalTargets) removalTargets {
	targets := make(removalTargets)
	maps.Copy(targets, revoked)
	previous := make(removalTargets)
	for _, client := range s.Clients {
		if grantsExpired(client.GrantExpiresAt) {
			if key, err := wgtypes.ParseKey(client.PublicKey); err == nil {
				targets[key] = true
			}
			maps.Copy(previous, retiredKeys(client.PreviousPublicKeys))
		}
	}
	// Only an observed match of the new owner's grants can exempt an old
	// key. A transfer in SQLite alone says nothing about the live device.
	if len(previous) != 0 {
		for key := range device.MatchingPeerAccess(s.peers) {
			delete(previous, key)
		}
		maps.Copy(targets, previous)
	}
	return targets
}

func (m *Manager) withdrawStale(r *state.HookRecord, s tunnelConfig, revoked removalTargets) error {
	// The expired grant context must not cancel the removal or its readback.
	ctx, cancel := m.operationContext(m.lifetime(r.Name))
	defer cancel()
	device, err := vpn.OpenDevice(ctx, m, r.Name)
	if err != nil {
		return err
	}
	defer device.Release()
	targets := s.expiredTargets(device, revoked)
	var keys []wgtypes.Key
	for _, p := range device.Peers {
		if targets[p.PublicKey] {
			keys = append(keys, p.PublicKey)
		}
	}
	if len(keys) == 0 && !r.HasDownHooks() {
		return nil
	}
	if len(keys) != 0 && (r.Filtering || r.GrantGuard) {
		// Removing a host can expose a broader peer to the old host's
		// firewall rules. Only a fresh policy can reopen traffic.
		m.setReady(r.Name, false)
		if err := m.guardRecordedLink(ctx, r); err != nil {
			return err
		}
	}
	if err := device.RemovePeers(keys); err != nil {
		return err
	}
	// Check the full grants, including changes made earlier in this save.
	// An expired request must never write new settings to the hook file.
	if len(keys) != 0 {
		device, _, err = m.recordedDevice(ctx, r)
		if err != nil {
			return err
		}
		for _, p := range device.Peers {
			if targets[p.PublicKey] {
				return errors.New("retired peer is still present on the serving tunnel")
			}
		}
	}
	if !r.HasDownHooks() {
		return nil
	}
	j, err := m.owner.OpenHookJournal(ctx)
	if err != nil {
		return err
	}
	defer j.Release()
	return retainDownPeers(j, r, device.Peers)
}

// A withdrawal or partial update may leave new peers waiting for DNS.
// Pin the exact subset used for the firewall and routes through confirmation.
func (g *grantSettings) observeAccess(ctx context.Context, m *Manager, name string) (vpn.SourceOwners, error) {
	device, err := vpn.OpenDevice(ctx, m, name)
	if err != nil {
		return nil, err
	}
	device.Release()
	sources, present, err := device.ObservedAccess(g.peers)
	if err != nil {
		return nil, err
	}
	g.peers = present
	return sources, nil
}

// Removing a host can reveal a different peer's site at the same prefix.
// Recompute all retained grants under the packet guards. A new peer still
// waiting for its endpoint must wait for a full sync before it can join.
func (m *Manager) withdrawGrants(name string, grants grantSettings) (vpn.SourceOwners, error) {
	var sources vpn.SourceOwners
	err := m.updatePeers(name, &grants, func(beforePeers func(bool) error) error {
		if err := m.applyPeerAccess(name, grants, beforePeers, true); err != nil {
			return err
		}
		verified, err := grants.observeAccess(m.sessionContext, m, name)
		if err != nil {
			return err
		}
		sources = verified
		if *grants.filter.Enabled {
			if allowed, reduced := verifiedClients(grants.filter.Clients, verified); reduced {
				if err := beforePeers(false); err != nil {
					return err
				}
				grants.filter.Clients = allowed
			}
		}
		return nil
	})
	return sources, err
}

// A rejected restart still commits the saved access policy to the serving
// generation. Port, route and endpoint checks do not participate in this write.
func (m *Manager) reconcileRejectedUpdate(name string, policy grantSettings, cause error) error {
	r := m.generation(name).runtime.record
	if r == nil {
		return cause
	}
	err := m.updatePeers(name, &policy, func(beforePeers func(bool) error) error {
		return m.applyPeerAccess(name, policy, beforePeers, false)
	})
	if err != nil {
		// The serving link can retain packet guards until a live apply succeeds.
		return errors.Join(cause, err, ErrAccessPending)
	}
	return cause
}

func (m *Manager) applyPeerAccess(name string, policy grantSettings, beforePeers func(bool) error, retainedOnly bool) error {
	ctx, cancel := grantContext(m.sessionContext, policy.deadline)
	defer cancel()
	device, err := vpn.OpenDevice(ctx, m, name)
	if err == nil {
		m.generation(name).link.routePlan.retainEndpointPolicy(device.Peers)
		err = device.ApplyPeerAccess(policy.peers, beforePeers, retainedOnly)
		device.Release()
	}
	if err != nil && beforePeers == nil && m.generation(name).runtime.record != nil {
		// An unfiltered device has no packet guards if its control write fails.
		return errors.Join(err, m.suspendGeneration(name, nil), m.stopForRebuild(name))
	}
	return err
}

var ErrRebuildRequired = errors.New("tunnel requires a rebuild with its previous network settings")

// Fail closed while retaining the running settings for the next valid apply.
func (m *Manager) stopForRebuild(name string) error {
	// A discarded start has no published network to rebuild. Keep its
	// serving record so the next teardown can retry peer withdrawal.
	if m.generation(name).runtime.unpublished != nil {
		return ErrAccessPending
	}
	base := m.generation(name).base
	ok := base.kind != ""
	err := m.Stop(name)
	if ok {
		base.rebuild = true
		m.generation(name).base = base
		return errors.Join(err, ErrRebuildRequired)
	}
	return err
}

// Teardown can fail before the link is removed and after the live record is
// cleared. Retry the original filter even when its link still cannot be read.
func (m *Manager) suspendPendingAccess(name string) error {
	r := m.generation(name).runtime.stoppingFilter
	if r == nil {
		return m.suspendGeneration(name, nil)
	}
	namespace, err := networkNamespace()
	if err != nil {
		return err
	}
	generation := m.generation(name).link
	if !m.owner.Held() || namespace != r.Namespace || r.Name != name ||
		generation.index == 0 || generation.index != r.Index || generation.group == 0 || generation.group != r.LinkGroup {
		return ErrForeignLink
	}
	return m.suspendPeerAccess(name, r)
}

func (m *Manager) suspendPeerAccess(name string, r *state.HookRecord) error {
	err := m.suspendGeneration(name, r)
	if err != nil && r.Filtering && !errors.Is(err, ErrForeignLink) {
		// The firewall outlives a failed userspace daemon. Its private anchor
		// can still close traffic when the primary name is absent. A renamed
		// link and a replacement at its old primary name are separate devices.
		named, lookupErr := lookupContext(m.cleanupContext, 0, name)
		if lookupErr != nil {
			return errors.Join(err, lookupErr)
		}
		if named != nil && (named.Name != name || named.Index != r.Index || !named.hasRecordMarker(r)) {
			return errors.Join(err, ErrForeignLink)
		}
		err = errors.Join(err, firewall.BlockOwned(m.sessionContext, m.cleanupContext, name, !r.Env.DisableIPv6, r.FilterID))
	}
	return err
}

// An access update can change grants and filtering, never the transport,
// routes or network. A target key may predate the latest saved rotation.
func (m *Manager) applyAccess(r reconciliation, input grantSnapshot) (err error) {
	name := r.Name
	a := m.beginUpdate(r, access, input.desiredConfig)
	defer a.finish(&err)
	g := m.generation(name)
	// Discard any proposal that could still grant the old keys. A pending
	// restoration contains only the previous network and needs fresh grants.
	g.replacement.clear()
	if g.runtime.record == nil {
		// A previous recovery may have started teardown while the app still
		// remembers this generation. Its access is gone once the link is gone
		// or the remaining, verified link is suspended.
		if g.link.index != 0 {
			return m.suspendPendingAccess(name)
		}
		link, err := m.Status(name)
		if err != nil || link == nil {
			return err
		}
		return ErrForeignLink
	}
	u, err := a.planSave(input)
	if err != nil {
		return err
	}
	err = m.reconcileServing(r, u, restrict, nil)
	a.retryLive = m.retryAfterAccess(name, u)
	return err
}

// Publish the saved configuration and enforce its peer revocations even when
// the proposed settings cannot run.
func (m *Manager) rejectSettings(name string, u savePlan, cause error) error {
	// Even an early rejection can withdraw a peer before any hook runs.
	// Carry the remaining live work through the preparation error.
	err := m.reconcileServing(reconciliation{Name: name}, u, restrict, cause)
	if m.retryAfterAccess(name, u) {
		return liveUpdateFailure{err}
	}
	return err
}

func (m *Manager) restrictAccess(r reconciliation, s tunnelConfig, cause error) error {
	g := m.generation(r.Name)
	policy := g.accessPolicy(s)
	if r.revoked != nil && g.runtime.record != nil {
		// A fallback read or route error cannot authorize adding a peer
		// whose endpoint is still pending. Leave routes for the live retry.
		_, err := m.withdrawGrants(r.Name, policy)
		cause = errors.Join(cause, err)
	} else {
		cause = m.reconcileRejectedUpdate(r.Name, policy, cause)
	}
	if err := m.exportLiveUpdate(r.Name, s, nil, true); err != nil {
		return errors.Join(cause, liveUpdateFailure{err})
	}
	return cause
}

// All guards match by name. An intervening hook, host edit or failed
// device inspection makes an earlier identity check insufficient.
func (m *Manager) guardRecordedLink(ctx context.Context, r *state.HookRecord) error {
	link, same, err := m.linkForTeardown(ctx, r)
	if err != nil {
		return err
	}
	if !same || link == nil {
		return ErrForeignLink
	}
	return firewall.Guard(ctx, r.Name, !r.Env.DisableIPv6)
}

// Only the publication path can consume a pending startup proof and release
// its guards. Other guarded generations need a fresh access check.
func needsGrantRefresh(r *state.HookRecord) bool {
	return r != nil && (r.GrantGuard || r.Unpublished) && r.AddressProof == "" && r.AddressPlan == ""
}

// updatePeers guards source-address reassignment and filtering as one IPC
// operation. When filtering is involved, apply must call beforePeers before
// its first write and whenever partial verification reduces the saved policy.
func (m *Manager) updatePeers(name string, grants *grantSettings, apply func(beforePeers func(ownershipMatches bool) error) error) error {
	r := m.generation(name).runtime.record
	cfg := grants.filter
	enabled, err := cfg.Filtering()
	if err != nil {
		return err
	}
	if r == nil {
		return errors.New("use tunnel.start before enabling per-client filtering")
	}
	refresh := needsGrantRefresh(r)
	if !enabled && !r.Filtering {
		if err := apply(nil); err != nil || !refresh {
			return err
		}
		return m.confirmGrantRefresh(r, *grants)
	}
	stop := func(cause error) error {
		m.setReady(name, false)
		return errors.Join(cause, m.suspendPeerAccess(name, r), m.stopForRebuild(name))
	}
	ctx, cancel := m.operationContext(m.lifetime(name))
	defer cancel()
	ipv6 := !r.Env.DisableIPv6
	if _, err := m.activeLink(name); err != nil {
		return stop(err)
	}
	wasFiltering := r.Filtering
	if !wasFiltering {
		if err := firewall.Check(ctx, name, ipv6, 0); err != nil {
			return stop(err)
		}
		if err := m.recordFiltering(r, true); err != nil {
			return stop(err)
		}
	}
	var guarded, matched bool
	var guardErr error
	beforePeers := func(ownershipMatches bool) error {
		if guarded {
			return guardErr
		}
		if ownershipMatches {
			matched = true
			return nil
		}
		guarded = true
		m.setReady(name, false)
		if err := m.guardRecordedLink(ctx, r); err != nil {
			// A missing tool or an xtables lock can leave just one family guarded.
			guardErr = stop(err)
		}
		return guardErr
	}
	// A known policy change or an interrupted rebuild needs guards even if
	// the device inspection that follows is slow or unavailable.
	if !wasFiltering || !enabled || !firewall.Matches(ctx, name, ipv6, r.FilterID, cfg) {
		if err := beforePeers(false); err != nil {
			return err
		}
	}
	applyErr := apply(beforePeers)
	// Device inspection can fail before the peer callback runs. Keep the
	// tunnel guarded whenever we cannot prove its active permissions.
	if !guarded && (!matched || applyErr != nil) {
		guardErr = beforePeers(false)
	}
	if applyErr != nil || guardErr != nil {
		return errors.Join(applyErr, guardErr)
	}
	if guarded {
		// A restoration must keep its packet guards through the hook
		// snapshot write, even if the new grants disable filtering.
		grantCtx, expire := grantContext(ctx, grants.deadline)
		switch {
		case enabled && r.GrantGuard:
			err = firewall.ApplyGuarded(grantCtx, name, ipv6, r.FilterID, cfg)
		case r.GrantGuard:
			err = firewall.RemoveGuarded(grantCtx, name, ipv6, r.FilterID)
		case enabled:
			err = firewall.Apply(grantCtx, name, ipv6, r.FilterID, cfg)
		default:
			err = firewall.Remove(grantCtx, name, ipv6, r.FilterID)
		}
		expire()
		if err != nil {
			// A failure releasing the last guards must also fail closed.
			if guardErr := m.guardRecordedLink(ctx, r); guardErr != nil {
				return stop(errors.Join(err, guardErr))
			}
			return err
		}
		if err := m.recordFiltering(r, enabled); err != nil {
			return stop(err)
		}
	}
	if refresh {
		return m.confirmGrantRefresh(r, *grants)
	}
	m.setReady(name, !m.generation(name).runtime.preDownCompleted)
	return nil
}

// A rejected restart can require fresh grants with or without packet guards.
func (m *Manager) confirmGrantRefresh(r *state.HookRecord, grants grantSettings) (err error) {
	m.setReady(r.Name, false)
	defer func() {
		if err == nil {
			m.setReady(r.Name, !m.generation(r.Name).runtime.preDownCompleted)
		} else if !r.GrantGuard && r.Filtering {
			err = errors.Join(err, m.guardBeforeTeardown(r))
		} else if !r.GrantGuard {
			err = errors.Join(err, m.suspendPeerAccess(r.Name, r), m.stopForRebuild(r.Name))
		}
	}()
	j, err := m.owner.OpenHookJournal(m.sessionContext)
	if err != nil {
		return err
	}
	defer j.Release()
	// Restoration hooks can revoke a peer. Leave a peer-free fallback
	// until exportLiveUpdate installs the verified shutdown snapshot.
	if r.Unpublished && r.HasDownHooks() {
		if err := j.WithdrawDownPeers(r); err != nil {
			return err
		}
	}
	return m.confirmGrants(j, r, grants.deadline, func(ctx context.Context) error {
		device, link, err := m.recordedDevice(ctx, r)
		if err != nil {
			return err
		}
		if !link.Up {
			m.generation(r.Name).base.rebuild = true
			return ErrRebuildRequired
		}
		return device.VerifyPeerAccess(grants.peers)
	})
}

func (m *Manager) recordFiltering(r *state.HookRecord, enabled bool) error {
	if r.Filtering == enabled {
		return nil
	}
	j, err := m.owner.OpenHookJournal(m.sessionContext)
	if err != nil {
		return err
	}
	defer j.Release()
	next := *r
	next.Filtering = enabled
	if enabled {
		next.FilterID = rand.Uint64() | 1
	} else {
		next.FilterID = 0
	}
	if err := j.Save(&next, r.Phase); err != nil {
		return err
	}
	*r = next
	if enabled {
		return j.MarkLegacyHook(r)
	}
	return nil
}

// Retain only permissions backed by authenticated live WireGuard sources.
func verifiedClients(clients []firewall.Client, verified vpn.SourceOwners) ([]firewall.Client, bool) {
	var reduced bool
	var allowed []firewall.Client
	for _, c := range clients {
		owns := verified.ForPeer(c.PublicKey)
		if c.IPv4Address != "" && !owns(iputil.HostPrefix(c.IPv4Address, false)) {
			reduced = true
			c.IPv4Address = ""
		}
		if c.IPv6Address != "" && !owns(iputil.HostPrefix(c.IPv6Address, true)) {
			reduced = true
			c.IPv6Address = ""
		}
		sites := slices.DeleteFunc(slices.Clone(c.SitePrefixes), func(site netip.Prefix) bool {
			return !owns(site)
		})
		reduced = reduced || len(sites) != len(c.SitePrefixes)
		if c.IPv4Address != "" || c.IPv6Address != "" || len(sites) > 0 {
			c.SitePrefixes = sites
			allowed = append(allowed, c)
		}
	}
	return allowed, reduced
}
