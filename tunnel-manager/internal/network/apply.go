package network

import (
	"crypto/sha256"
	"errors"
	"net/netip"
	"slices"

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
	preUpDigest      [sha256.Size]byte
	preUpMark        uint32
	armedHooks       hooks.Commands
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
func (m *Manager) exportUpdate(name string, s tunnelConfig, down string) error {
	// Device, route and hook snapshot checks can outlive a peer. Explicit
	// removals were already attempted and still require their own proof.
	if err := m.checkServingGrants(name, s, nil); err != nil {
		return err
	}
	g := m.generation(name)
	r := g.runtime.record
	if r != nil && !r.HasDownHooks() {
		return m.owner.WriteConfig(name, s.publicConfig)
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
			return m.owner.WriteConfig(name, s.publicConfig)
		}
	}
	switch {
	case down == "":
		err = j.PreserveLegacyDownConfig(r)
	case g.runtime.preDownCompleted:
		err = j.RefreshPostDownConfig(name, down)
	default:
		err = j.WriteHookConfig(name, down)
	}
	if err != nil {
		return err
	}
	return m.owner.WriteConfig(name, s.publicConfig)
}

// A partial apply can change both peer ownership and a subset of the routes.
// Only publish prefixes that the running peer and routing table both confirm.
func (m *Manager) exportLiveUpdate(name string, s tunnelConfig, plan *routePlan, partial bool) error {
	g := m.generation(name)
	r := g.runtime.record
	if !r.HasDownHooks() {
		return m.exportUpdate(name, s, "")
	}
	if partial {
		// Check each prefix against the actual routes, including a
		// partially completed table move.
		if err := m.captureDownConfig(r, &s, plan); err != nil {
			return errors.Join(err, m.exportUpdate(name, s, ""))
		}
	} else if plan == nil || plan.table != g.base.table || plan.defaults != g.base.defaults {
		return m.exportUpdate(name, s, "")
	}
	return m.exportUpdate(name, s, s.renderDownConfig(g.base, r))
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
	s.detachPeers()
	for i := range s.peers {
		peer := &s.peers[i]
		owns := verified.ForPeer(peer.PublicKey)
		peer.AllowedIPs = slices.DeleteFunc(peer.AllowedIPs, func(p netip.Prefix) bool { return !owns(p) })
		key, _ := wgtypes.ParseKey(peer.PublicKey) // VerifiedSources validated each key.
		peer.Endpoint = endpoints[key]
	}
	// Read the device settings from the same observation as the retained peers.
	s.Device = new(live.Settings())
	return nil
}

// Keep the serving generation's listener and pools until an explicit restart.
func (m *Manager) applyServing(r reconciliation, input savedSettings, step work) (err error) {
	name := r.Name
	g := m.generation(name)
	if (step != update && step != withdraw) || !input.complete() || input.Kind == "" || input.Kind != g.base.kind || g.restore != nil {
		return ErrInvalidReconcile
	}
	a := m.beginUpdate(r, apply, input.Settings)
	defer a.finish(&err)
	if g.base.rebuild || g.runtime.record == nil {
		return ErrRebuildRequired
	}
	u, err := a.planSave(input)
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
// fallback grants and access updates during a rejected replacement.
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
		return m.reconcileLive(record, u, r.current)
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
		return errors.Join(u.pending, err, exportErr)
	}
	return u.pending
}

// recoverServing resumes a fail-closed stop with the current grants. The
// serving plan cannot carry a replacement address plan.
func (m *Manager) recoverServing(r reconciliation, input savedSettings) (err error) {
	name := r.Name
	a := m.beginUpdate(r, rebuild, input.Settings)
	defer a.finish(&err)
	g := m.generation(name)
	if restore := g.restore; restore != nil && !m.controller(name).last.InspectionHold {
		a.restoring = true
		a.before = m.controller(name).departed
		// A failed restoration may leave a link or just a creation
		// journal. Resume its cleanup before checking the original link.
		if err := m.stop(name, resumeRecordedTeardown); err != nil {
			return err
		}
		// SQLite ran outside this worker. A free name alone cannot rule
		// out the original link under another name in the same namespace.
		if a.before == nil || a.observe() != Absent {
			return ErrForeignLink
		}
		u, err := a.planSave(input)
		if err != nil {
			return err
		}
		link, err := m.restoreAfterPostDown(name, restore, u.live)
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
	s, routes, err := u.live.forServingStart(name, base, hooks.Environment{})
	if err != nil {
		return err
	}
	plan := servingPlan(s, routes)
	if err := a.stopForReplacement(&plan); err != nil {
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

func (m *Manager) reconcileLive(r *state.HookRecord, u savePlan, e *event) error {
	serving, routeErr, applyErr := m.applyLive(r, &u, e)
	exportErr := m.exportLiveUpdate(r.Name, u.live, serving, errors.Is(u.pending, ErrPendingTransport) || applyErr != nil || routeErr != nil)
	if applyErr != nil || routeErr != nil || exportErr != nil {
		return errors.Join(u.pending, applyErr, routeErr, exportErr)
	}
	return u.pending
}

// A failed teardown can leave its original link up after clearing the live
// record. Recheck that generation before resuming the journaled deletion.
func (m *Manager) interruptedServingRecord(name string) (*state.HookRecord, error) {
	if m.generation(name).link.index == 0 {
		return nil, nil
	}
	j, err := m.owner.OpenHookJournal(m.sessionContext)
	if err != nil {
		return nil, err
	}
	defer j.Release()
	r, err := j.Read(name)
	if err != nil || r == nil {
		return nil, err
	}
	link, _, err := m.linkForTeardown(m.cleanupContext, r)
	if err != nil || link == nil || !link.Up {
		return nil, err
	}
	return r, nil
}

func (a *attempt) stopForReplacement(plan *startPlan) error {
	m, name := a.m, a.Name
	r, err := m.interruptedServingRecord(name)
	if err != nil {
		return err
	}
	if r == nil {
		return m.stop(name, resumeRecordedTeardown)
	}
	if err := m.admitReplacement(r, plan); err != nil {
		if !r.Filtering {
			if accessErr := m.applyPeerAccess(name, m.generation(name).accessPolicy(plan.next), nil, true); accessErr != nil {
				return errors.Join(err, accessErr, m.suspendGeneration(name, r))
			}
		}
		return err
	}
	a.before = r
	return m.teardown(name, resumeRecordedTeardown, name, plan)
}

func (m *Manager) applyLive(r *state.HookRecord, u *savePlan, e *event) (serving *routePlan, routeErr, err error) {
	s := u.live
	// A partial peer update can reduce this apply's filter. Preserve the
	// complete grant set for any independent withdrawal after a rejection.
	s.Firewall = new(*s.Firewall)
	var peerErr error
	var deviceApplied bool
	grants := grantSettings{filter: s.Firewall, peers: s.peers, deadline: s.grantDeadline()}
	err = m.updatePeers(r.Name, &grants, func(beforePeers func(bool) error) error {
		op, cancel := m.operationContext(m.lifetime(r.Name))
		defer cancel()
		ctx, expire := grantContext(op, grants.deadline)
		defer expire()
		checkLive := func(staged bool) error {
			// A later failure cannot undo the driver's compatibility check.
			if e != nil {
				e.transportPending = &staged
			}
			return m.checkLiveEndpoints(ctx, r.Name, s, staged)
		}
		reset, applyErr := vpn.ApplySaved(ctx, m, r.Name, *s.Device, s.peers, &vpn.LiveUpdate{
			BeforePeers: beforePeers, CheckEndpoints: checkLive,
		})
		if reset {
			u.pending = withTransportReset(u.pending)
		}
		partial := errors.Is(applyErr, vpn.ErrPartialPeerUpdate)
		deviceApplied = !reset && (applyErr == nil || partial)
		if deviceApplied {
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
	// Only a compatible transport can take an independent MTU edit.
	// Peer changes can also require a new automatic value.
	g := m.generation(r.Name)
	if !deviceApplied || g.runtime.record != r || s.MTU != 0 && s.MTU == g.base.mtu {
		return serving, routeErr, errors.Join(err, peerErr)
	}
	inputs, mtuErr := m.configureMTU(m.sessionContext, r.Name, s.MTU, s.DisableIPv6, g.base.autoMTU)
	if mtuErr == nil {
		g.base.mtu, g.base.autoMTU = s.MTU, inputs
	} else if restored, rollbackErr := m.restoreServingMTU(r.Name, s.DisableIPv6); rollbackErr == nil {
		g.base.autoMTU = restored
	} else {
		// A forced stop runs the armed hooks before reconcileLive can
		// publish its snapshot. Include any verified peer and site edits.
		var exportErr error
		if r.HasDownHooks() {
			exportErr = m.exportLiveUpdate(r.Name, s, serving, true)
		}
		mtuErr = errors.Join(mtuErr, rollbackErr, exportErr, m.stopForRebuild(r.Name))
	}
	return serving, routeErr, errors.Join(err, peerErr, mtuErr)
}
