package network

import (
	"errors"
	"math/rand/v2"
	"net/netip"
	"slices"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

var ErrAccessPending = errors.New("tunnel peer access is pending reconciliation")

// Access reconciliation can change peer keys, source ownership and
// filtering. It never submits transport, endpoint or route changes.
type grantSettings struct {
	peers  []vpn.Peer
	filter *firewall.Config
}

func (s tunnelConfig) accessPolicy() grantSettings {
	peers := make([]vpn.Peer, len(s.peers))
	for i, p := range s.peers {
		peers[i] = vpn.Peer{ID: p.ID, PublicKey: p.PublicKey, PreSharedKey: p.PreSharedKey, AllowedIPs: p.AllowedIPs}
	}
	return grantSettings{peers: peers, filter: s.Firewall}
}

// Removing a host can reveal a different peer's site at the same prefix.
// Recompute all retained grants under the packet guards. A new peer still
// waiting for its endpoint must wait for a full sync before it can join.
func (m *Manager) withdrawGrants(name string, grants grantSettings) (vpn.SourceOwners, error) {
	var sources vpn.SourceOwners
	err := m.UpdatePeers(name, grants.filter, func(beforePeers func(bool) error) error {
		if err := m.applyPeerAccess(name, grants, beforePeers, true); err != nil {
			return err
		}
		verified, err := vpn.VerifiedSources(m.sessionContext, m, name, grants.peers)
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
	err := m.UpdatePeers(name, policy.filter, func(beforePeers func(bool) error) error {
		return m.applyPeerAccess(name, policy, beforePeers, false)
	})
	if err != nil {
		// The serving link can retain packet guards until a live apply succeeds.
		return errors.Join(cause, err, ErrAccessPending)
	}
	return cause
}

func (m *Manager) applyPeerAccess(name string, policy grantSettings, beforePeers func(bool) error, retainedOnly bool) error {
	device, err := vpn.OpenDevice(m.sessionContext, m, name)
	if err == nil {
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
	err := m.suspendGeneration(name, nil)
	if err != nil && r.Filtering && !errors.Is(err, ErrForeignLink) {
		// The firewall outlives a failed userspace daemon. Its private anchor
		// can still close traffic when the primary name is absent. A renamed
		// link and a replacement at its old primary name are separate devices.
		named, lookupErr := lookup(name)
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
func (m *Manager) applyAccess(name string, input grantSnapshot, revoked []string) (err error) {
	a := m.beginUpdate(name, access, input.desiredConfig, revoked)
	defer a.finish(&err)
	g := m.generation(name)
	// Discard any proposal that could still grant the old keys. A pending
	// restoration contains only the previous network and needs fresh grants.
	g.replacement = replacement{restore: g.replacement.restore}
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
	if err := a.checkGrants(); err != nil {
		return err
	}
	saved, err := input.configWithExport(input.ExportFields)
	if err != nil {
		return err
	}
	s, err := m.prepareUpdate(name, saved)
	if err != nil {
		return err
	}
	return m.rejectSettings(name, s, nil)
}

// Publish the saved configuration and enforce its peer revocations even when
// the proposed settings cannot run.
func (m *Manager) rejectSettings(name string, s tunnelConfig, cause error) error {
	s = s.servingGrants(m.generation(name).base)
	err := m.reconcileRejectedUpdate(name, s.accessPolicy(), cause)
	return errors.Join(err, m.exportLiveUpdate(name, s, nil, true))
}

// UpdatePeers guards source-address reassignment and filtering as one IPC
// operation. When filtering is involved, apply must call beforePeers before
// its first write and whenever partial verification reduces the saved policy.
func (m *Manager) UpdatePeers(name string, cfg *firewall.Config, apply func(beforePeers func(ownershipMatches bool) error) error) error {
	r := m.generation(name).runtime.record
	enabled, err := cfg.Filtering()
	if err != nil {
		return err
	}
	if r == nil {
		return errors.New("use tunnel.start before enabling per-client filtering")
	}
	if !enabled && !r.Filtering {
		return apply(nil)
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
		if err := firewall.Guard(ctx, name, ipv6); err != nil {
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
		if enabled {
			err = firewall.Apply(ctx, name, ipv6, r.FilterID, cfg)
		} else {
			err = firewall.Remove(ctx, name, ipv6, r.FilterID)
		}
		if err != nil {
			// A failure releasing the last guards must also fail closed.
			if guardErr := firewall.Guard(ctx, name, ipv6); guardErr != nil {
				return stop(errors.Join(err, guardErr))
			}
			return err
		}
		if err := m.recordFiltering(r, enabled); err != nil {
			return stop(err)
		}
	}
	m.setReady(name, !m.generation(name).runtime.preDownCompleted)
	return nil
}

func (m *Manager) recordFiltering(r *state.HookRecord, enabled bool) error {
	if r.Filtering == enabled {
		return nil
	}
	j, err := m.owner.OpenHookJournal()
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
