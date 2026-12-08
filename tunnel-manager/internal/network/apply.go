package network

import (
	"cmp"
	"errors"
	"net/netip"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

var ErrPendingDefaultRoutes = errors.New("saved default routes are waiting for a tunnel restart")

// Crash recovery gets a new baseline from SQLite after teardown.
type configuredTunnel struct {
	kind      string
	preUpFile hookConfigFile
	preUpMark uint32
	postUp    string
	addresses []netip.Prefix
	table     tableSetting
	network   *NetworkSettings
	port      uint16
	mtu       int
	autoMTU   *mtuInputs
	defaults  defaultRoutes
	rebuild   bool
	// Kept across partial saves until the matching MTU has been installed.
	previousPadding *vpn.AmneziaSettings
}

var ErrAutomaticMTU = errors.New("automatic MTU")

// The saved export can advance while down hooks still need their generation's
// table, port and MTU. Publish their file before replacing the public export.
func (m *Manager) exportUpdate(name string, s tunnelConfig, routes *routePlan) error {
	r := m.tunnels[name].record
	if r != nil && !r.HasDownHooks() {
		return m.owner.WriteConfig(name, s.config)
	}
	j, err := m.owner.OpenHookJournal()
	if err != nil {
		return err
	}
	defer j.Release()
	if r == nil {
		// The link can be gone while PostDown still waits for firewall cleanup.
		r, err = j.Read(name)
		if err != nil {
			return err
		}
		if !r.HasDownHooks() {
			return m.owner.WriteConfig(name, s.config)
		}
		routes = nil
	}
	runningTable, err := parseRoutingTable(r.Env.Table)
	if err != nil {
		return err
	}
	if routes == nil || routes.table != runningTable || routes.defaults != m.configured[name].defaults {
		if err := j.PreserveDownConfig(name); err != nil {
			return err
		}
	} else if private := cmp.Or(s.downConfig, s.hookConfig); private != "" {
		if err := j.WriteDownConfig(name, private); err != nil {
			return err
		}
	} else {
		// Recovery prefers the private file until its removal is durable.
		dir, err := j.DownConfigDir(name)
		if err != nil {
			return err
		}
		if dir != m.owner.Dir {
			if err := j.WriteDownConfig(name, s.config); err != nil {
				return err
			}
		}
		if err := m.owner.WriteConfig(name, s.config); err != nil {
			return err
		}
		return j.ClearDownConfig(name)
	}
	return m.owner.WriteConfig(name, s.config)
}

// ApplySettings accepts the application's complete snapshot. The running addresses
// and port stay with this generation until an explicit restart.
func (m *Manager) ApplySettings(name string, input Startup) (err error) {
	base, ok := m.configured[name]
	if !ok {
		return errors.New("use tunnel.start before applying tunnel updates")
	}
	if tunnel := m.tunnels[name]; tunnel.prepared != nil {
		tunnel.prepared = nil
		m.tunnels[name] = tunnel
	}
	saved, err := input.parseConfig()
	if err != nil {
		return err
	}
	s, err := m.prepareUpdate(name, saved)
	if err != nil {
		return err
	}
	// Stop clears the baseline. If an apply takes the link down and cannot
	// finish startup, the next apply can rebuild with the latest peers.
	defer func() {
		if _, kept := m.configured[name]; err != nil && !kept {
			base.rebuild = true
			m.configured[name] = base
		}
	}()
	routes, err := s.routePlan()
	if err != nil {
		return m.rejectSettings(name, s, err)
	}
	var pendingDefaults, routeErr error
	if routes.defaults != base.defaults {
		pendingDefaults = ErrPendingDefaultRoutes
	}
	var servingRoutes *routePlan
	if r := m.tunnels[name].record; r != nil && !base.rebuild {
		previousRoutes := m.active[name].routePlan
		var deviceRestart bool
		deviceRestart, routeErr, err = m.applyLive(r, s, routes, s.MTU == 0 || s.MTU != base.mtu)
		if !deviceRestart && err == nil && m.active[name].routePlan != previousRoutes {
			servingRoutes = m.active[name].routePlan
		}
		if err != nil || (pendingDefaults == nil && !deviceRestart) {
			if deviceRestart {
				routes = nil // Preserve the current generation's down-hook settings.
			}
			return errors.Join(pendingDefaults, err, routeErr, m.exportUpdate(name, s, routes))
		}
	}
	link, err := m.restartTunnel(name, base.kind, s, routes)
	if err != nil {
		// A blocked preflight leaves the old generation serving its site routes.
		if m.tunnels[name].record != nil {
			err = errors.Join(err, routeErr)
		}
		// Publish the save even when the restart failed before writing it.
		return errors.Join(pendingDefaults, err, m.exportUpdate(name, s, servingRoutes))
	}
	return link.PendingRoutes
}

// Check the proposed gateway while the old tunnel is still serving traffic. Startup
// publishes the new configuration between the old down hooks and the new up hooks.
func (m *Manager) restartTunnel(name, kind string, s tunnelConfig, routes *routePlan) (*Status, error) {
	if m.configured[name].rebuild {
		// Deleting the link can succeed before its firewall or hook journal
		// is cleaned up. Finish that generation before creating the next one.
		if err := m.stopForReplacement(name, s, routes); err != nil {
			if m.tunnels[name].stoppingFilter != nil {
				err = errors.Join(err, m.suspendPendingAccess(name))
			}
			return nil, err
		}
	} else if old := m.tunnels[name].record; old != nil {
		if err := m.checkRestart(old, s, routes); err != nil {
			return nil, m.reconcileRejectedUpdate(name, s, err)
		}
		if err := m.rememberLearned(old, routes.learned); err != nil {
			return nil, m.reconcileRejectedUpdate(name, s, err)
		}
		delete(m.configured, name)
		if err := m.teardown(name, automaticTeardown, name, true); err != nil {
			return nil, err
		}
	}
	return m.startTunnel(name, kind, s, routes, true)
}

// A failed teardown can leave its original link up after clearing the live
// record. Recheck that generation before resuming the journaled deletion.
func (m *Manager) stopForReplacement(name string, s tunnelConfig, routes *routePlan) error {
	if m.active[name].index == 0 {
		return m.stop(name, resumeRecordedTeardown)
	}
	j, err := m.owner.OpenHookJournal()
	if err != nil {
		return err
	}
	defer j.Release()
	r, err := j.Read(name)
	if err != nil {
		return err
	}
	if r != nil {
		link, _, err := m.linkForTeardown(r)
		if err != nil {
			return err
		}
		if link != nil && link.Up {
			if err := m.checkRestart(r, s, routes); err != nil {
				if !r.Filtering {
					if accessErr := m.applyPeerAccess(name, s, nil, true); accessErr != nil {
						return errors.Join(err, accessErr, m.suspendGeneration(name, r))
					}
				}
				return err
			}
			if err := m.rememberLearned(r, routes.learned); err != nil {
				return err
			}
			return m.teardown(name, resumeRecordedTeardown, name, true)
		}
	}
	return m.stop(name, resumeRecordedTeardown)
}

func (s tunnelConfig) automaticPadding() int {
	if awg := s.Device.Amnezia; s.MTU == 0 && awg != nil && awg.S4 != nil {
		return max(*awg.S4, 0)
	}
	return 0
}

func (m *Manager) applyLive(r *state.HookRecord, s tunnelConfig, routes *routePlan, updateMTU bool) (restart bool, routeErr, err error) {
	base := m.configured[r.Name]
	liveTable := routes.table
	if routes.defaults != base.defaults {
		liveTable = base.table
	}
	var peerErr error
	err = m.UpdatePeers(r.Name, s.Firewall, func(beforePeers func(bool) error) error {
		var applyErr error
		ctx, cancel := m.operationContext(m.lifetime(r.Name))
		defer cancel()
		restart, applyErr = vpn.ApplySaved(ctx, m, r.Name, *s.Device, s.peers, beforePeers, func(device *vpn.Device) error {
			if err := m.checkLiveEndpoints(ctx, r.Name, s); err != nil {
				return err
			}
			if device.IsAmnezia && s.MTU == 0 && base.previousPadding == nil {
				base.previousPadding = new(device.PaddingSettings())
				m.configured[r.Name] = base
			}
			return nil
		})
		if applyErr == nil {
			if routes.defaults != m.configured[r.Name].defaults {
				routeErr = m.syncLiveSites(r, s, liveTable, nil)
			} else if !restart {
				// A route conflict must still allow verified peers' permissions.
				routeErr = errors.Join(m.syncRoutePlan(r.Name, routes, r.Gateway))
			}
			return nil
		}

		partial := errors.Is(applyErr, vpn.ErrPartialPeerUpdate)
		if beforePeers == nil {
			// An unfiltered link has no packet guards. A failed peer write can
			// leave the old key or source prefixes active, even with Table=off.
			accessErr := m.applyPeerAccess(r.Name, s, nil, true)
			if accessErr != nil || !partial {
				return errors.Join(applyErr, accessErr)
			}
		}
		filtering := r.Filtering && *s.Firewall.Enabled
		_, invalid := errors.AsType[vpn.PeerConfigError](applyErr)
		if invalid || (!partial && !filtering) {
			return applyErr
		}
		verified, verifyErr := vpn.VerifiedSources(m, r.Name, s.peers)
		if verifyErr != nil {
			return errors.Join(applyErr, verifyErr)
		}
		if partial && !restart {
			routeErr = m.syncLiveSites(r, s, liveTable, verified)
		}
		if filtering {
			allowed, reduced := verifiedClients(s.Firewall.Clients, verified)
			if len(allowed) == 0 {
				return applyErr
			}
			if reduced {
				if err := beforePeers(false); err != nil {
					return errors.Join(applyErr, err)
				}
			}
			s.Firewall.Clients = allowed
		} else if r.Filtering {
			// Keep the existing guards while disabling an incomplete filter.
			return applyErr
		}
		peerErr = applyErr
		return nil
	})
	var mtuErr error
	if err == nil && !restart && updateMTU {
		base := m.configured[r.Name]
		base.autoMTU, mtuErr = m.configureMTU(r.Name, s.MTU, s.DisableIPv6, base.autoMTU)
		if mtuErr == nil {
			base.mtu = s.MTU
			base.previousPadding = nil
			m.configured[r.Name] = base
		} else if s.MTU == 0 && base.previousPadding != nil {
			if rollbackErr := m.restoreServingMTU(r.Name, s, *base.previousPadding); rollbackErr != nil {
				mtuErr = errors.Join(mtuErr, rollbackErr, m.stopForRebuild(r.Name))
			} else {
				base.autoMTU, base.previousPadding = nil, nil
				m.configured[r.Name] = base
			}
		}
	} else if err == nil && !restart && s.MTU != 0 && base.previousPadding != nil {
		current := m.configured[r.Name]
		current.previousPadding = nil
		m.configured[r.Name] = current
	}
	return restart, routeErr, errors.Join(err, peerErr, mtuErr)
}

// Reconcile sites under the running defaults. After a partial update only
// prefixes owned by their intended live peer may receive a route.
func (m *Manager) syncLiveSites(r *state.HookRecord, s tunnelConfig, table tableSetting, verified vpn.SourceOwners) error {
	defaults := m.configured[r.Name].defaults
	plan, err := s.desiredRoutes(table, &defaults, verified)
	if err != nil {
		return err
	}
	return errors.Join(m.syncRoutePlan(r.Name, plan, r.Gateway))
}
