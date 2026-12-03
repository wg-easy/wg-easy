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

// A rejected restart still commits the saved access policy to the serving
// generation. Port, route and endpoint checks do not participate in this write.
func (m *Manager) reconcileRejectedUpdate(name string, s tunnelConfig, cause error) error {
	r := m.tunnels[name].record
	if r == nil {
		return cause
	}
	err := m.UpdatePeers(name, s.Firewall, func(beforePeers func(bool) error) error {
		device, err := vpn.OpenDevice(m, name)
		if err != nil {
			return err
		}
		defer device.Release()
		return device.ApplyPeerAccess(m.lifetime(name), s.peers, beforePeers)
	})
	if err != nil && !r.Filtering && m.tunnels[name].record != nil {
		// An unfiltered device has no packet guards if its control write fails.
		link, linkErr := m.activeLink(name)
		if linkErr == nil {
			linkErr = suspend(link.Index)
		}
		err = errors.Join(err, linkErr, m.stopForRebuild(name))
	}
	return errors.Join(cause, err)
}

// Fail closed while retaining the running settings for the next valid apply.
func (m *Manager) stopForRebuild(name string) error {
	base, ok := m.configured[name]
	err := m.Stop(name)
	if ok {
		base.rebuild = true
		m.configured[name] = base
	}
	return err
}

// ReconcileAccess enforces revocations when the application rejects saved
// settings. It never applies a device configuration or starts a new generation.
func (m *Manager) ReconcileAccess(name string, input Startup, rejected map[int]PeerExport) error {
	if m.tunnels[name].record == nil {
		// A previous recovery may have started teardown while the app still
		// remembers this generation. Its access is gone once the link is gone
		// or the remaining, verified link is suspended.
		link, err := m.Status(name)
		if err != nil || link == nil {
			return err
		}
		link, err = m.activeLink(name)
		if err != nil {
			return err
		}
		return suspend(link.Index)
	}
	saved, err := input.configWithExport(rejected)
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
	return errors.Join(m.reconcileRejectedUpdate(name, s, cause), m.exportUpdate(name, s, nil))
}

// UpdatePeers guards source-address reassignment and filtering as one IPC
// operation. When filtering is involved, apply must call beforePeers before
// its first write and whenever partial verification reduces the saved policy.
func (m *Manager) UpdatePeers(name string, cfg *firewall.Config, apply func(beforePeers func(ownershipMatches bool) error) error) error {
	r := m.tunnels[name].record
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
	link, err := m.activeLink(name)
	if err != nil {
		return err
	}
	stop := func(cause error) error {
		return errors.Join(cause, suspend(link.Index), m.stopForRebuild(name))
	}
	ctx := m.lifetime(name)
	ipv6 := !r.Env.DisableIPv6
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
	if applyErr != nil || guardErr != nil || !guarded {
		return errors.Join(applyErr, guardErr)
	}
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
		if c.IPv4Address == "" && c.IPv6Address == "" {
			continue
		}
		sites := slices.DeleteFunc(slices.Clone(c.SitePrefixes), func(site netip.Prefix) bool {
			return !owns(site)
		})
		reduced = reduced || len(sites) != len(c.SitePrefixes)
		c.SitePrefixes = sites
		allowed = append(allowed, c)
	}
	return allowed, reduced
}
