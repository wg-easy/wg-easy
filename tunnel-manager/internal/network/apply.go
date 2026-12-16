package network

import (
	"cmp"
	"errors"
	"net/netip"
	"reflect"
	"strings"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

var (
	ErrPendingDefaultRoutes = errors.New("saved default routes are waiting for a tunnel restart")
	ErrPendingTransport     = errors.New("saved AmneziaWG parameters require a fresh interface")
)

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
	amnezia   *vpn.AmneziaSettings
	mtu       int
	autoMTU   *mtuInputs
	defaults  defaultRoutes
	rebuild   bool
}

var ErrAutomaticMTU = errors.New("automatic MTU")

// The saved export can advance while down hooks still need their generation's
// table, port and MTU. Publish their file before replacing the public export.
func (m *Manager) exportUpdate(name string, s tunnelConfig, routes *routePlan) error {
	r := m.generation(name).runtime.record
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
	// A site can move tables without rearming the shutdown hooks. Compare
	// route ownership against the live table before publishing their peers.
	base := m.generation(name).base
	if routes == nil || routes.table != base.table || routes.defaults != base.defaults {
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
	r := m.generation(name).runtime.record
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
	base := m.generation(r.Name).base
	if plan == nil {
		// Access reconciliation keeps this generation's interface and endpoint
		// settings. Inspect its existing routes without installing staged sites.
		endpointPlan = m.generation(r.Name).link.routePlan
		plan, err = s.desiredRoutes(base.table, &base.defaults, verified)
		if err != nil {
			return nil, err
		}
		s.addresses = base.addresses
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
	// Keep the table and MTU that the matching up hooks used for setup.
	s.cleanupSettings(base, r)
	s.downConfig = s.renderInterface() + peers.String()
	return plan, nil
}

// Keep the serving generation's listener and pools until an explicit restart.
func (m *Manager) applyServing(name string, input savedSettings, revoked []string, step work) (err error) {
	g := m.generation(name)
	if (step != update && step != withdraw) || !input.complete() || input.Kind == "" || input.Kind != g.base.kind ||
		g.replacement.phase == awaitingActivation || g.replacement.restore != nil {
		return ErrInvalidReconcile
	}
	// Recovery can resume a preflight interrupted before teardown. Its
	// grant set predates this save, even if the device update later fails.
	g.replacement.clear()
	a := m.beginUpdate(name, apply, input.desiredConfig, revoked)
	defer a.finish(&err)
	if g.base.rebuild || g.runtime.record == nil {
		return ErrRebuildRequired
	}
	if err := a.checkGrants(); err != nil {
		return err
	}
	u, err := m.planUpdate(name, input.desiredConfig)
	if err != nil {
		return err
	}
	if step == withdraw {
		return m.reconcileWithdrawal(g.runtime.record, u)
	}
	return m.reconcileLive(g.runtime.record, u, nil)
}

// A disable, deletion or expiry withdraws access on the serving network.
// Keep its table and endpoint policy even if a different save is pending.
func (m *Manager) reconcileWithdrawal(r *state.HookRecord, u liveUpdate) error {
	base := m.generation(r.Name).base
	s := u.config.servingGrants(base)
	verified, err := m.withdrawGrants(r.Name, s.accessPolicy())
	if err == nil {
		err = m.syncRemainingSites(r, s, verified)
	}
	// The private hook snapshot must describe the observed transport,
	// even on a successful withdrawal. The public file keeps saved settings.
	exportErr := m.exportLiveUpdate(r.Name, s, nil, true)
	var pending error
	if u.routes.defaults != base.defaults {
		pending = ErrPendingDefaultRoutes
	}
	if err != nil || exportErr != nil {
		return liveUpdateFailure{errors.Join(pending, err, exportErr)}
	}
	return pending
}

func (m *Manager) syncRemainingSites(r *state.HookRecord, s tunnelConfig, verified vpn.SourceOwners) error {
	g := m.generation(r.Name)
	plan, err := s.desiredRoutes(g.base.table, &g.base.defaults, verified)
	if err != nil {
		return err
	}
	// Withdrawing a grant cannot switch a retained peer between configured
	// and passive. Keep only the keys still present on the device.
	clear(plan.passive)
	clear(plan.configuredEndpoints)
	for _, key := range verified {
		if previous := g.link.routePlan; previous != nil && previous.configuredEndpoints[key] {
			plan.configuredEndpoints[key] = true
		} else {
			plan.passive[key] = true
		}
	}
	return errors.Join(m.syncRoutePlan(r.Name, plan, r.Gateway))
}

func (m *Manager) planUpdate(name string, input desiredConfig) (liveUpdate, error) {
	saved, err := input.configWithExport(nil)
	if err != nil {
		return liveUpdate{}, err
	}
	s, err := m.prepareUpdate(name, saved)
	if err != nil {
		return liveUpdate{}, err
	}
	routes, err := s.routePlan()
	if err != nil {
		return liveUpdate{}, m.rejectSettings(name, s, err)
	}
	return liveUpdate{config: s, routes: routes}, nil
}

// RecoverServing resumes a fail-closed stop with the current grants. The
// serving plan cannot carry a startup ticket or a replacement address plan.
func (m *Manager) RecoverServing(name string, input Startup) (err error) {
	a := m.beginApply(name, rebuild, input)
	defer func() { a.finish(&err) }()
	g := m.generation(name)
	if restore := g.replacement.restore; restore != nil && !m.controller(name).last.InspectionHold {
		g.replacement.clear()
		a.restoring = true
		// SQLite ran outside this worker. A free name alone cannot rule
		// out the original link under another name in the same namespace.
		a.before = m.controller(name).departed
		if a.before == nil || a.observe() != Absent {
			return ErrForeignLink
		}
		saved, err := input.parseConfig()
		if err != nil {
			return err
		}
		current, err := m.prepareUpdate(name, saved)
		if err != nil {
			return err
		}
		link, err := m.restoreAfterPostDown(name, restore, current)
		if err != nil {
			return err
		}
		return link.PendingRoutes
	}
	base := g.base
	if !base.rebuild || m.controller(name).last.InspectionHold {
		return errors.New("no automatic serving recovery is available")
	}
	u, err := m.planUpdate(name, input.desired())
	if err != nil {
		return err
	}
	s, routes := u.config, u.routes
	var pending error
	if routes.defaults != base.defaults {
		pending = ErrPendingDefaultRoutes
	}
	// A compatible transport or site table change still needs a live sync
	// after the previous configuration has been restored.
	a.retryLive = s.MTU != base.mtu || !reflect.DeepEqual(s.Device.Amnezia, base.amnezia) ||
		(pending == nil && routes.table != base.table)
	s, routes, err = s.forServingStart(name, base, hooks.Environment{})
	if err != nil {
		return err
	}
	s.replyFamilies = s.activeReplyFamilies()
	plan := servingPlan(s, routes)
	if err := m.stopForReplacement(name, &plan); err != nil {
		if m.generation(name).runtime.stoppingFilter != nil {
			err = errors.Join(err, m.suspendPendingAccess(name))
		}
		return err
	}
	link, err := m.executeStart(name, base.kind, plan)
	if err != nil {
		m.generation(name).base = base
		return err
	}
	if link.PendingRoutes != nil {
		return errors.Join(pending, link.PendingRoutes)
	}
	return pending
}

type liveUpdate struct {
	config tunnelConfig
	routes *routePlan
}

// A failed live apply inside restart admission needs a retry even when
// the outer operation reports a routing conflict.
type liveUpdateFailure struct{ error }

func (e liveUpdateFailure) Unwrap() error { return e.error }

// A routing conflict can reject a replacement while still allowing a live
// save. Both paths publish the same verified down-hook snapshot.
func (m *Manager) reconcileLive(r *state.HookRecord, u liveUpdate, conflict error) error {
	base := m.generation(r.Name).base
	serving, restart, routeErr, applyErr := m.applyLive(r, u.config, u.routes)
	pending := conflict
	if conflict != nil {
		if applyErr != nil {
			policy := u.config.servingGrants(m.generation(r.Name).base).accessPolicy()
			applyErr = m.reconcileRejectedUpdate(r.Name, policy, applyErr)
		}
	} else if u.routes.defaults != base.defaults {
		pending = ErrPendingDefaultRoutes
	} else if restart {
		pending = ErrPendingTransport
	}
	exportErr := m.exportLiveUpdate(r.Name, u.config, serving, restart || applyErr != nil || routeErr != nil)
	if applyErr != nil || routeErr != nil || exportErr != nil {
		return liveUpdateFailure{errors.Join(pending, applyErr, routeErr, exportErr)}
	}
	return pending
}

// A failed teardown can leave its original link up after clearing the live
// record. Recheck that generation before resuming the journaled deletion.
func (m *Manager) stopForReplacement(name string, plan *startPlan) error {
	if m.generation(name).link.index == 0 {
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
			if err := m.admitReplacement(r, plan); err != nil {
				if !r.Filtering {
					if accessErr := m.applyPeerAccess(name, plan.next.accessPolicy(), nil, true); accessErr != nil {
						return errors.Join(err, accessErr, m.suspendGeneration(name, r))
					}
				}
				return err
			}
			return m.teardown(name, resumeRecordedTeardown, name, &preparedRestart{running: plan.next, startPlan: *plan})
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
	base := m.generation(r.Name).base
	s = s.servingGrants(base)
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
		// A rebuild must always have the last compatible pair available.
		// Commit a changed transport with its MTU only after both succeed.
		if deviceApplied && !restart && !updateMTU {
			m.generation(r.Name).base.amnezia = s.Device.Amnezia
		}
		if applyErr == nil {
			if routes.defaults != m.generation(r.Name).base.defaults {
				serving, routeErr = m.syncLiveSites(r, s, liveTable, nil)
			} else {
				// A route conflict must still allow verified peers' permissions.
				serving = routes
				routeErr = errors.Join(m.syncRoutePlan(r.Name, routes, r.Gateway))
			}
			return nil
		}

		if beforePeers == nil {
			// An unfiltered link has no packet guards. A failed peer write can
			// leave the old key or source prefixes active, even with Table=off.
			accessErr := m.applyPeerAccess(r.Name, s.accessPolicy(), nil, true)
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
		if partial {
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
	if restart || !updateMTU || m.generation(r.Name).runtime.record != r {
		return serving, restart, routeErr, errors.Join(err, peerErr)
	}
	// Route reconciliation may have moved sites to a new serving table.
	base = m.generation(r.Name).base
	var mtuErr error
	if deviceApplied {
		base.autoMTU, mtuErr = m.configureMTU(r.Name, s.MTU, s.DisableIPv6, base.autoMTU)
		if mtuErr == nil {
			base.mtu, base.amnezia = s.MTU, s.Device.Amnezia
			m.generation(r.Name).base = base
			return serving, restart, routeErr, errors.Join(err, peerErr)
		}
	}
	// A rejected device write can leave the old padding in place. In
	// particular, raising a manual MTU could exceed that transport's limit.
	if previousPadding != nil {
		if inputs, rollbackErr := m.restoreServingMTU(r.Name, s, *previousPadding); rollbackErr != nil {
			// A forced stop runs the armed hooks before reconcileLive can
			// publish its snapshot. Include any verified peer and site edits.
			var exportErr error
			if r.HasDownHooks() {
				exportErr = m.exportLiveUpdate(r.Name, s, serving, true)
			}
			mtuErr = errors.Join(mtuErr, rollbackErr, exportErr, m.stopForRebuild(r.Name))
		} else {
			base.autoMTU = inputs
			if deviceApplied {
				base.amnezia = s.Device.Amnezia
			}
			if base.amnezia != nil {
				base.amnezia = new(base.amnezia.WithPadding(*previousPadding))
			}
			m.generation(r.Name).base = base
		}
	}
	return serving, restart, routeErr, errors.Join(err, peerErr, mtuErr)
}

// Reconcile sites under the running defaults. After a partial update only
// prefixes owned by their intended live peer may receive a route.
func (m *Manager) syncLiveSites(r *state.HookRecord, s tunnelConfig, table tableSetting, verified vpn.SourceOwners) (*routePlan, error) {
	defaults := m.generation(r.Name).base.defaults
	plan, err := s.desiredRoutes(table, &defaults, verified)
	if err != nil {
		return nil, err
	}
	return plan, errors.Join(m.syncRoutePlan(r.Name, plan, r.Gateway))
}
