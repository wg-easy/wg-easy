package network

import (
	"cmp"
	"errors"
	"net/netip"
	"strings"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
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

// A partial apply can change both peer ownership and a subset of the routes.
// Only publish prefixes that the running peer and routing table both confirm.
func (m *Manager) exportLiveUpdate(name string, s tunnelConfig, plan *routePlan, partial bool) error {
	r := m.tunnels[name].record
	if partial && r.HasDownHooks() {
		var err error
		plan, err = m.captureDownConfig(r, &s, plan)
		if err != nil {
			return errors.Join(err, m.exportUpdate(name, s, nil))
		}
	}
	return m.exportUpdate(name, s, plan)
}

func (m *Manager) captureDownConfig(r *state.HookRecord, s *tunnelConfig, plan *routePlan) (*routePlan, error) {
	live, err := vpn.OpenDevice(m.sessionContext, m, r.Name)
	if err != nil {
		return nil, err
	}
	live.Release()
	verified, err := live.VerifiedSources(s.peers)
	if err != nil {
		return nil, err
	}

	endpointPlan := plan
	if plan == nil {
		// Access reconciliation keeps this generation's interface and endpoint
		// settings. Inspect its existing routes without installing staged sites.
		base := m.configured[r.Name]
		endpointPlan = m.active[r.Name].routePlan
		table, err := parseRoutingTable(r.Env.Table)
		if err != nil {
			return nil, err
		}
		plan, err = s.desiredRoutes(table, &base.defaults, verified)
		if err != nil {
			return nil, err
		}
		s.addresses = base.addresses
		s.downHooks = hooks.Commands{PreUp: base.preUpFile.command, PostUp: base.postUp, PreDown: r.PreDown, PostDown: r.PostDown}
	}
	if err := m.filterServingRoutes(plan, r, verified); err != nil {
		return nil, err
	}
	endpoints := endpointPlan.observeConfiguredEndpoints(live.Peers)
	var peers strings.Builder
	for i, peer := range s.peers {
		owns := verified.ForPeer(peer.PublicKey)
		var allowed []string
		for _, prefix := range peer.AllowedIPs {
			if owns(prefix) {
				allowed = append(allowed, prefix.String())
			}
		}
		if len(allowed) > 0 {
			client := s.Clients[i]
			key, _ := wgtypes.ParseKey(peer.PublicKey) // VerifiedSources validated each key.
			client.ServerEndpoint = endpoints[key]
			writePeer(&peers, client, allowed)
		}
	}
	// Read the device settings from the same observation as the retained peers.
	s.Device = new(live.Settings())
	s.MTU, s.RoutingTable, s.Hooks = r.Env.MTU, r.Env.Table, s.downHooks
	s.downConfig = s.renderInterface() + peers.String()
	return plan, nil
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
	var deviceRestart bool
	if r := m.tunnels[name].record; r != nil && !base.rebuild {
		servingRoutes, deviceRestart, routeErr, err = m.applyLive(r, s, routes)
		if err != nil || (pendingDefaults == nil && !deviceRestart) {
			return errors.Join(pendingDefaults, err, routeErr, m.exportLiveUpdate(name, s, servingRoutes, err != nil || routeErr != nil))
		}
	}
	s.replyFamilies = s.activeReplyFamilies()
	link, err := m.restartTunnel(name, base.kind, s, routes)
	if err != nil {
		// A blocked preflight leaves the old generation serving its site routes.
		if m.tunnels[name].record != nil {
			err = errors.Join(err, routeErr)
		}
		// Publish the save even when the restart failed before writing it.
		return errors.Join(pendingDefaults, err, m.exportLiveUpdate(name, s, servingRoutes, deviceRestart || routeErr != nil))
	}
	return link.PendingRoutes
}

// Check the proposed gateway while the old tunnel is still serving traffic. Startup
// publishes the new configuration between the old down hooks and the new up hooks.
func (m *Manager) restartTunnel(name, kind string, s tunnelConfig, routes *routePlan) (*Status, error) {
	if m.configured[name].rebuild {
		// Deleting the link can succeed before its firewall or hook journal
		// is cleaned up. Finish that generation before creating the next one.
		if err := m.stopForReplacement(name, &s, routes); err != nil {
			if m.tunnels[name].stoppingFilter != nil {
				err = errors.Join(err, m.suspendPendingAccess(name))
			}
			return nil, err
		}
	} else if old := m.tunnels[name].record; old != nil {
		if err := m.checkRestart(old, &s, routes); err != nil {
			return nil, m.reconcileRejectedUpdate(name, s, err)
		}
		if err := m.rememberLearned(old, routes.learned); err != nil {
			return nil, m.reconcileRejectedUpdate(name, s, err)
		}
		err := m.teardown(name, automaticTeardown, name, true, &preparedRestart{running: s, next: s, learned: routes.learned})
		if !errors.Is(err, ErrRestartRejected) {
			delete(m.configured, name)
		}
		if err != nil {
			return nil, err
		}
	}
	return m.startTunnel(name, kind, s, routes, true)
}

// A failed teardown can leave its original link up after clearing the live
// record. Recheck that generation before resuming the journaled deletion.
func (m *Manager) stopForReplacement(name string, s *tunnelConfig, routes *routePlan) error {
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
					if accessErr := m.applyPeerAccess(name, *s, nil, true); accessErr != nil {
						return errors.Join(err, accessErr, m.suspendGeneration(name, r))
					}
				}
				return err
			}
			if err := m.rememberLearned(r, routes.learned); err != nil {
				return err
			}
			return m.teardown(name, resumeRecordedTeardown, name, true, &preparedRestart{running: *s, next: *s, learned: routes.learned})
		}
	}
	return m.stop(name, resumeRecordedTeardown)
}

func (s tunnelConfig) automaticPadding() int {
	if s.MTU != 0 {
		return 0
	}
	return s.transportPadding()
}

func (s tunnelConfig) transportPadding() int {
	if awg := s.Device.Amnezia; awg != nil && awg.S4 != nil {
		return max(*awg.S4, 0)
	}
	return 0
}

func (m *Manager) applyLive(r *state.HookRecord, s tunnelConfig, routes *routePlan) (serving *routePlan, restart bool, routeErr, err error) {
	base := m.configured[r.Name]
	updateMTU := s.MTU == 0 || s.MTU != base.mtu
	liveTable := routes.table
	if routes.defaults != base.defaults {
		liveTable = base.table
	}
	var peerErr error
	var previousPadding *vpn.AmneziaSettings
	var deviceApplied bool
	err = m.UpdatePeers(r.Name, s.Firewall, func(beforePeers func(bool) error) error {
		var applyErr error
		ctx, cancel := m.operationContext(m.lifetime(r.Name))
		defer cancel()
		restart, applyErr = vpn.ApplySaved(ctx, m, r.Name, *s.Device, s.peers, beforePeers, func(device *vpn.Device) error {
			if err := m.checkLiveEndpoints(ctx, r.Name, s); err != nil {
				return err
			}
			if device.IsAmnezia && updateMTU && (s.MTU == 0 || device.S4 != s.transportPadding()) {
				previousPadding = new(device.PaddingSettings())
			}
			return nil
		})
		partial := errors.Is(applyErr, vpn.ErrPartialPeerUpdate)
		deviceApplied = applyErr == nil || partial
		if applyErr == nil {
			if routes.defaults != m.configured[r.Name].defaults {
				serving, routeErr = m.syncLiveSites(r, s, liveTable, nil)
			} else if !restart {
				// A route conflict must still allow verified peers' permissions.
				serving = routes
				routeErr = errors.Join(m.syncRoutePlan(r.Name, routes, r.Gateway))
			}
			return nil
		}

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
		verified, verifyErr := vpn.VerifiedSources(ctx, m, r.Name, s.peers)
		if verifyErr != nil {
			return errors.Join(applyErr, verifyErr)
		}
		if partial && !restart {
			serving, routeErr = m.syncLiveSites(r, s, liveTable, verified)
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
	// Only a live device write can change S4. Its matching MTU is still
	// required when a later peer verification or filter update failed.
	if restart || !updateMTU || m.tunnels[r.Name].record != r {
		return serving, restart, routeErr, errors.Join(err, peerErr)
	}
	// Route reconciliation may have moved sites to a new serving table.
	base = m.configured[r.Name]
	var mtuErr error
	if deviceApplied {
		base.autoMTU, mtuErr = m.configureMTU(r.Name, s.MTU, s.DisableIPv6, base.autoMTU)
		if mtuErr == nil {
			base.mtu = s.MTU
			m.configured[r.Name] = base
			return serving, restart, routeErr, errors.Join(err, peerErr)
		}
	}
	// A rejected device write can leave the old padding in place. In
	// particular, raising a manual MTU could exceed that transport's limit.
	if previousPadding != nil {
		if rollbackErr := m.restoreServingMTU(r.Name, s, *previousPadding); rollbackErr != nil {
			mtuErr = errors.Join(mtuErr, rollbackErr, m.stopForRebuild(r.Name))
		} else {
			base.autoMTU = nil
			m.configured[r.Name] = base
		}
	}
	return serving, restart, routeErr, errors.Join(err, peerErr, mtuErr)
}

// Reconcile sites under the running defaults. After a partial update only
// prefixes owned by their intended live peer may receive a route.
func (m *Manager) syncLiveSites(r *state.HookRecord, s tunnelConfig, table tableSetting, verified vpn.SourceOwners) (*routePlan, error) {
	defaults := m.configured[r.Name].defaults
	plan, err := s.desiredRoutes(table, &defaults, verified)
	if err != nil {
		return nil, err
	}
	return plan, errors.Join(m.syncRoutePlan(r.Name, plan, r.Gateway))
}
