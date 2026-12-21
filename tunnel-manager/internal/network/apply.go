package network

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"net/netip"
	"strings"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

var (
	ErrPendingDefaultRoutes = errors.New("saved default routes are waiting for a tunnel restart")
	ErrPendingTransport     = errors.New("saved AmneziaWG parameters require a fresh interface")
	errPendingBoth          = errors.Join(ErrPendingDefaultRoutes, ErrPendingTransport)
)

// Crash recovery gets a new baseline from SQLite after teardown.
type configuredTunnel struct {
	kind             string
	preUpFile        hookConfigFile
	preUpMark        uint32
	postUp           string
	addresses        []netip.Prefix
	table            tableSetting
	network          *NetworkSettings
	port             uint16
	keyDigest        [sha256.Size]byte
	amnezia          *vpn.AmneziaSettings
	mtu              int
	autoMTU          *mtuInputs
	defaults         defaultRoutes
	operatorDefaults vpn.SourceOwners // Table=off has grants without installed routes.
	rebuild          bool
}

var ErrAutomaticMTU = errors.New("automatic MTU")

// The saved export can advance while down hooks still need their generation's
// table, port and MTU. Publish their file before replacing the public export.
func (m *Manager) exportUpdate(name string, s tunnelConfig, verified bool) error {
	// Device, route and hook snapshot checks can outlive a peer. Explicit
	// removals were already attempted and still require their own proof.
	if err := m.checkServingGrants(name, s, nil); err != nil {
		return err
	}
	r := m.generation(name).runtime.record
	if r != nil && !r.HasDownHooks() {
		return m.owner.WriteConfig(name, s.config)
	}
	j, err := m.owner.OpenHookJournal(m.sessionContext)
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
		verified = false
	}
	if !verified {
		if err := j.PreserveDownConfig(name); err != nil {
			return err
		}
	} else if private := cmp.Or(s.downConfig, s.hookConfig); private != "" {
		if err := j.WriteDownConfig(name, private); err != nil {
			return err
		}
	} else {
		// Recovery prefers the private file until its removal is durable.
		if err := j.WriteDownConfig(name, s.config); err != nil {
			return err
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
	// A verified snapshot already checked each prefix against the actual
	// routes, including a partially completed table move.
	if partial && r.HasDownHooks() {
		if err := m.captureDownConfig(r, &s, plan); err != nil {
			return errors.Join(err, m.exportUpdate(name, s, false))
		}
		return m.exportUpdate(name, s, true)
	}
	base := m.generation(name).base
	return m.exportUpdate(name, s, plan != nil && plan.table == base.table && plan.defaults == base.defaults)
}

func (m *Manager) captureDownConfig(r *state.HookRecord, s *tunnelConfig, plan *routePlan) error {
	live, err := vpn.OpenDevice(m.sessionContext, m, r.Name)
	if err != nil {
		return err
	}
	live.Release()
	verified, err := live.VerifiedSources(s.peers)
	if err != nil {
		return err
	}

	endpointPlan := plan
	base := m.generation(r.Name).base
	if plan == nil {
		// Access reconciliation keeps this generation's interface and endpoint
		// settings. Inspect its existing routes without installing staged sites.
		endpointPlan = m.generation(r.Name).link.routePlan
		plan, err = s.desiredRoutes(base.table, &base.defaults, verified)
		if err != nil {
			return err
		}
		s.addresses = base.addresses
	}
	if err := m.filterServingRoutes(plan, r, verified); err != nil {
		return err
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
	return nil
}

// Keep the serving generation's listener and pools until an explicit restart.
func (m *Manager) applyServing(r reconciliation, input savedSettings, step work) (err error) {
	name := r.Name
	g := m.generation(name)
	if (step != update && step != withdraw) || !input.complete() || input.Kind == "" || input.Kind != g.base.kind ||
		g.replacement.phase == awaitingActivation || g.restore != nil {
		return ErrInvalidReconcile
	}
	// Recovery can resume a preflight interrupted before teardown. Its
	// grant set predates this save, even if the device update later fails.
	g.replacement.clear()
	a := m.beginUpdate(r, apply, input.desiredConfig)
	defer a.finish(&err)
	if g.base.rebuild || g.runtime.record == nil {
		return ErrRebuildRequired
	}
	u, err := a.planSave(input.grants())
	if err != nil {
		return err
	}
	err = m.reconcileServing(r, u, step, nil)
	if step == withdraw && u.routeErr == nil {
		a.retryLive = u.needsDeviceUpdate(g)
	}
	return err
}

// All writes to the serving generation use the same deadline, including
// fallback grants and a live save during a rejected replacement.
func (m *Manager) reconcileServing(r reconciliation, u savePlan, step work, cause error) error {
	if u.routeErr != nil && step != restrict {
		step, cause = restrict, u.routeErr
	}
	if err := m.checkServingGrants(r.Name, u.live, r.revoked); err != nil {
		return errors.Join(cause, err)
	}
	record := m.generation(r.Name).runtime.record
	switch step {
	case restrict:
		return m.restrictAccess(r, u.live, cause)
	case withdraw:
		return m.reconcileWithdrawal(record, u)
	case update:
		return m.reconcileLive(record, u, cause)
	default:
		return ErrInvalidReconcile
	}
}

// A disable, deletion or expiry withdraws access on the serving network.
// Keep its table and endpoint policy even if a different save is pending.
func (m *Manager) reconcileWithdrawal(r *state.HookRecord, u savePlan) error {
	s := u.live
	verified, err := m.withdrawGrants(r.Name, m.generation(r.Name).accessPolicy(s))
	if err == nil {
		var routes *routePlan
		routes, err = m.generation(r.Name).remainingSites(s, verified)
		if err == nil {
			err = errors.Join(m.syncRoutePlan(r.Name, routes, r.Gateway))
		}
	}
	// The private hook snapshot must describe the observed transport,
	// even on a successful withdrawal. The public file keeps saved settings.
	exportErr := m.exportLiveUpdate(r.Name, s, nil, true)
	if err != nil || exportErr != nil {
		return liveUpdateFailure{errors.Join(u.pending, err, exportErr)}
	}
	return u.pending
}

// recoverServing resumes a fail-closed stop with the current grants. The
// serving plan cannot carry a startup ticket or a replacement address plan.
func (m *Manager) recoverServing(r reconciliation, input grantSnapshot) (err error) {
	name := r.Name
	a := m.beginUpdate(r, rebuild, input.desiredConfig)
	defer a.finish(&err)
	g := m.generation(name)
	if restore := g.restore; restore != nil && !m.controller(name).last.InspectionHold {
		a.restoring = true
		// SQLite ran outside this worker. A free name alone cannot rule
		// out the original link under another name in the same namespace.
		a.before = m.controller(name).departed
		if a.before == nil || a.observe() != Absent {
			return ErrForeignLink
		}
		u, err := a.planSave(input)
		if err != nil {
			return err
		}
		link, err := m.restoreAfterPostDown(name, restore, u.live, r.current != nil)
		if err != nil {
			return err
		}
		return link.PendingRoutes
	}
	if !g.base.rebuild || m.controller(name).last.InspectionHold {
		return errors.New("no automatic serving recovery is available")
	}
	u, err := a.planSave(input)
	if err != nil {
		return err
	}
	if u.routeErr != nil {
		return m.reconcileServing(r, u, restrict, u.routeErr)
	}
	// Planning can refresh default owners on a suspended device.
	base := g.base
	a.retryLive = u.retryAfterRebuild(base)
	s, routes, err := u.live.forServingStart(name, base, hooks.Environment{})
	if err != nil {
		return err
	}
	s.replyFamilies = s.activeReplyFamilies()
	plan := servingPlan(s, routes)
	plan.awaitRefresh = r.current != nil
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
		return errors.Join(u.pending, link.PendingRoutes)
	}
	return u.pending
}

// A failed live apply inside restart admission needs a retry even when
// the outer operation reports a routing conflict.
type liveUpdateFailure struct{ error }

func (e liveUpdateFailure) Unwrap() error { return e.error }

// A routing conflict can reject a replacement while still allowing a live
// save. Both paths publish the same verified down-hook snapshot.
func (m *Manager) reconcileLive(r *state.HookRecord, u savePlan, conflict error) error {
	serving, routeErr, applyErr := m.applyLive(r, &u)
	if conflict != nil && applyErr != nil {
		applyErr = m.reconcileRejectedUpdate(r.Name, m.generation(r.Name).accessPolicy(u.live), applyErr)
	}
	pending := cmp.Or(conflict, u.pending)
	exportErr := m.exportLiveUpdate(r.Name, u.live, serving, u.transport == stageTransport || applyErr != nil || routeErr != nil)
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
	j, err := m.owner.OpenHookJournal(m.sessionContext)
	if err != nil {
		return err
	}
	defer j.Release()
	r, err := j.Read(name)
	if err != nil {
		return err
	}
	if r != nil {
		link, _, err := m.linkForTeardown(m.cleanupContext, r)
		if err != nil {
			return err
		}
		if link != nil && link.Up {
			if err := m.admitReplacement(r, plan); err != nil {
				if !r.Filtering {
					if accessErr := m.applyPeerAccess(name, m.generation(name).accessPolicy(plan.next), nil, true); accessErr != nil {
						return errors.Join(err, accessErr, m.suspendGeneration(name, r))
					}
				}
				return err
			}
			return m.teardown(name, resumeRecordedTeardown, name, &preparedRestart{running: savePlan{live: plan.next, routes: plan.routes}, startPlan: *plan})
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

func (m *Manager) applyLive(r *state.HookRecord, u *savePlan) (serving *routePlan, routeErr, err error) {
	s := u.live
	// A partial peer update can reduce this apply's filter. Preserve the
	// complete grant set for any independent withdrawal after a rejection.
	s.Firewall = new(*s.Firewall)
	var peerErr error
	var rollback *vpn.AmneziaSettings
	var deviceApplied bool
	grants := grantSettings{filter: s.Firewall, peers: s.peers, deadline: s.grantDeadline()}
	err = m.updatePeers(r.Name, &grants, func(beforePeers func(bool) error) error {
		op, cancel := m.operationContext(m.lifetime(r.Name))
		defer cancel()
		ctx, expire := grantContext(op, grants.deadline)
		defer expire()
		checks := &vpn.LiveDeviceChecks{
			BeforeDevice: func(device *vpn.Device, restart bool) error {
				target, err := m.checkLiveEndpoints(ctx, r.Name, s, restart)
				if err != nil || restart || !device.IsAmnezia || u.transport != applyTransportAndMTU {
					return err
				}
				rollback = new(device.TransportSettings())
				if device.S4 < s.transportPadding() {
					return m.lowerMTU(r.Name, target)
				}
				return nil
			},
			BeforePaddingIncrease: func() error { return m.preparePaddingIncrease(ctx, r.Name, s) },
		}
		reset, applyErr := vpn.ApplySaved(ctx, m, r.Name, *s.Device, s.peers, beforePeers, checks)
		if reset {
			u.stageTransportReset()
		}
		partial := errors.Is(applyErr, vpn.ErrPartialPeerUpdate)
		deviceApplied = applyErr == nil || partial
		// A rebuild must always have the last compatible pair available.
		// Commit a changed transport with its MTU only after both succeed.
		if deviceApplied && u.transport == applyTransport {
			m.generation(r.Name).base.amnezia = s.Device.Amnezia
		}
		if applyErr == nil {
			m.generation(r.Name).base.keyDigest = s.keyDigest()
			// A route conflict must still allow verified peers' permissions.
			serving = u.routes
			routeErr = errors.Join(m.syncRoutePlan(r.Name, serving, r.Gateway))
			return nil
		}

		if beforePeers == nil {
			// An unfiltered link has no packet guards. A failed peer write can
			// leave the old key or source prefixes active, even with Table=off.
			accessErr := m.applyPeerAccess(r.Name, m.generation(r.Name).accessPolicy(s), nil, true)
			if accessErr != nil || !partial {
				return errors.Join(applyErr, accessErr)
			}
		}
		filtering := r.Filtering && *s.Firewall.Enabled
		_, invalid := errors.AsType[vpn.PeerConfigError](applyErr)
		if invalid || (!partial && !filtering) {
			return applyErr
		}
		verified, verifyErr := grants.observeAccess(ctx, m, r.Name)
		if verifyErr != nil {
			return errors.Join(applyErr, verifyErr)
		}
		if partial {
			serving, routeErr = s.desiredRoutes(u.routes.table, &u.routes.defaults, verified)
			if routeErr == nil {
				routeErr = errors.Join(m.syncRoutePlan(r.Name, serving, r.Gateway))
			}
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
	if u.transport != applyTransportAndMTU || m.generation(r.Name).runtime.record != r {
		return serving, routeErr, errors.Join(err, peerErr)
	}
	// Route reconciliation may have moved sites to a new serving table.
	base := m.generation(r.Name).base
	var mtuErr error
	if deviceApplied {
		base.autoMTU, mtuErr = m.configureMTU(m.sessionContext, r.Name, s.MTU, s.DisableIPv6, base.autoMTU)
		if mtuErr == nil {
			base.mtu, base.amnezia = s.MTU, s.Device.Amnezia
			m.generation(r.Name).base = base
			return serving, routeErr, errors.Join(err, peerErr)
		}
		if rollback != nil {
			// Only a confirmed device write can keep the new non-padding settings.
			var confirmed vpn.AmneziaSettings
			if s.Device.Amnezia != nil {
				confirmed = *s.Device.Amnezia
			}
			rollback = new(confirmed.WithPadding(*rollback))
		}
	}
	// A rejected device write can leave the old padding in place. In
	// particular, raising a manual MTU could exceed that transport's limit.
	if rollback != nil || mtuErr != nil {
		if inputs, rollbackErr := m.restoreServingMTU(r.Name, s, rollback); rollbackErr != nil {
			// A forced stop runs the armed hooks before reconcileLive can
			// publish its snapshot. Include any verified peer and site edits.
			var exportErr error
			if r.HasDownHooks() {
				exportErr = m.exportLiveUpdate(r.Name, s, serving, true)
			}
			mtuErr = errors.Join(mtuErr, rollbackErr, exportErr, m.stopForRebuild(r.Name))
		} else {
			base.autoMTU, base.amnezia = inputs, rollback
			m.generation(r.Name).base = base
		}
	}
	return serving, routeErr, errors.Join(err, peerErr, mtuErr)
}
