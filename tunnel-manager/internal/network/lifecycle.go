package network

import (
	"errors"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

type Generation string

const (
	Retained Generation = "retained"
	Restored Generation = "restored"
	Started  Generation = "started"
	Absent   Generation = "absent"
	Unknown  Generation = "unknown"
)

type Action string

const (
	Maintain Action = "routes"
	Sync     Action = "sync"
	Rebuild  Action = "rebuild"
	Recover  Action = "recover"
	Hold     Action = "hold"
)

type Operation string

const (
	prepare          Operation = "prepare"
	start            Operation = "start"
	activate         Operation = "activate"
	apply            Operation = "apply"
	rebuild          Operation = "rebuild"
	access           Operation = "access"
	recoverOperation Operation = "recover"
)

// RestartCause distinguishes admin diagnostics from the work to run next.
type RestartCause string

const (
	Routing   RestartCause = "routing"
	Transport RestartCause = "transport"
)

func RestartCauseFor(err error) RestartCause {
	if _, conflict := errors.AsType[policy.AllocationError](err); conflict || errors.Is(err, ErrPendingDefaultRoutes) {
		return Routing
	}
	if errors.Is(err, ErrPendingTransport) {
		return Transport
	}
	return ""
}

// OnlyPendingRestart is a successful live save. A joined failure also
// needs an error response and another attempt at the live work.
func OnlyPendingRestart(err error) bool {
	return err == ErrPendingDefaultRoutes || err == ErrPendingTransport || err == errPendingBoth
}

// Outcome describes observed effects independently of the operation's error.
// In particular, a completed PreDown can leave an intact, unready tunnel.
type Outcome struct {
	Terminal        *Report      `json:"terminal,omitempty"`
	Intent          Intent       `json:"intent,omitempty"`
	RestorePending  bool         `json:"restorePending,omitempty"`
	Operation       Operation    `json:"operation"`
	Generation      Generation   `json:"generation"`
	Ready           bool         `json:"ready"`
	AccessConfirmed bool         `json:"accessConfirmed"`
	AccessProof     *AccessProof `json:"accessProof,omitempty"`
	SyncPending     bool         `json:"syncPending"`
	RestartRequired bool         `json:"restartRequired"`
	RestartCause    RestartCause `json:"restartCause,omitempty"`
	StagedOnly      bool         `json:"stagedOnly,omitempty"` // The saved network can be withdrawn without a live call.
	InspectionHold  bool         `json:"inspectionHold"`
	Next            Action       `json:"next"`
}

// Only the lifecycle worker accesses controllers. Pending work belongs to the
// interface across stopLink, creation and restoration of a different generation.
type controller struct {
	restartFailed    bool  // A restart on the serving network failed before teardown.
	transportPending bool  // Only a live transport check or publication can clear a driver reset.
	defaultsPending  bool  // A reported gateway change remains staged until a fresh update clears it.
	serving          bool  // A published generation, even while its teardown is interrupted.
	repair           bool  // Saved validation failed before cold preparation.
	hold             error // Preserve the original diagnostic until acknowledged.

	// A subsequent observation can change the generation and grants without
	// resolving the original intent. Reset these only on the next intent.
	report   Report
	failure  error
	last     Outcome
	departed *state.HookRecord // Identity for a fresh absence check after teardown.
}

func (m *Manager) controller(name string) *controller {
	c := m.controllers[name]
	if c == nil {
		c = &controller{}
		m.controllers[name] = c
	}
	return c
}

func (m *Manager) Outcome(name string) Outcome {
	c := m.controller(name)
	o := c.last
	if m.pending != nil && m.pending.Name == name {
		// A continuation may still reject or withdraw the observed grants.
		// Keep the proof private until the controller settles the intent.
		o.AccessProof = nil
	}
	return o
}

type attempt struct {
	reconciliation
	m         *Manager
	operation Operation
	before    *state.HookRecord
	staged    bool
	retryLive bool
	restoring bool
	clients   []ClientSettings
	device    *vpn.DeviceStats
}

func (m *Manager) begin(r reconciliation, op Operation, clients []ClientSettings) *attempt {
	name := r.Name
	a := &attempt{m: m, reconciliation: r, operation: op, clients: clients}
	if record := m.generation(name).runtime.record; record != nil {
		before := *record
		a.before = &before
	} else if op == access {
		a.before = m.controller(name).departed
	}
	return a
}

func (m *Manager) beginUpdate(r reconciliation, op Operation, input Settings) *attempt {
	a := m.begin(r, op, input.Clients)
	a.staged = input.stagesNetwork(m.generation(r.Name).base)
	return a
}

func (m *Manager) observeDefaults(r *state.HookRecord, allowDown bool) (*vpn.DeviceStats, error) {
	base := &m.generation(r.Name).base
	base.operatorDefaults = nil
	device, final, err := m.recordedDevice(m.sessionContext, r)
	if err != nil {
		return nil, err
	}
	if !final.Up && !allowDown {
		return nil, ErrRebuildRequired
	}
	owners := make(vpn.SourceOwners)
	for _, peer := range device.Peers {
		for _, ip := range peer.AllowedIPs {
			prefix := iputil.PrefixFromIPNet(ip).Masked()
			if prefix.Bits() == 0 {
				owners[prefix] = peer.PublicKey
			}
		}
	}
	base.operatorDefaults = owners
	return device.Stats(), nil
}

func (a *attempt) observe() Generation {
	m, name := a.m, a.Name
	if !validName(name) || !m.owner.Held() {
		return Unknown
	}
	g := m.generation(name)
	r := g.runtime.record
	if r == nil {
		if a.before != nil {
			// A failed start may still own a different, unpublished link.
			// The previous generation's absence says nothing about that link.
			if g.tracked() && (g.link.group != a.before.LinkGroup || g.link.index != a.before.Index) {
				return Unknown
			}
			// Check the index too. An absent name can hide a renamed link.
			link, same, err := m.linkForTeardown(m.cleanupContext, a.before)
			if err == nil && same && link == nil {
				return Absent
			}
		} else if m.untrackedTunnelGone(name, false) {
			return Absent
		}
		return Unknown
	}
	link, same, err := m.linkForTeardown(m.cleanupContext, r)
	if err == nil && same && link == nil {
		return Absent
	}
	if err != nil || !same || link == nil || !link.Up || r.LinkGroup == 0 || !g.tracked() {
		return Unknown
	}
	// Check the supervisor's private control identity as well as the raw link
	// on both sides of a fresh device read. A name match alone is insufficient.
	var stats *vpn.DeviceStats
	if g.base.table.id == 0 {
		// With Table=off the kernel route table cannot identify the current
		// default peer. Capture ownership alongside the grant observation.
		stats, err = m.observeDefaults(r, false)
	} else {
		stats, err = m.readDeviceStats(m.sessionContext, name)
	}
	if err != nil || stats.ListenPort != int(g.base.port) {
		return Unknown
	}
	a.device = stats
	if old := a.before; old != nil {
		if old.Namespace != r.Namespace || recordedKind(old) != recordedKind(r) {
			return Unknown
		}
		if old.LinkGroup == r.LinkGroup {
			if old.Index != r.Index {
				return Unknown
			}
			return Retained
		}
	}
	if a.operation == start || a.operation == activate {
		return Started
	}
	return Restored
}

// nil means ordinary reconciliation. A non-nil empty set still requires
// a removal proof when all supplied keys were invalid legacy text.
type removalTargets map[wgtypes.Key]bool

// Compare key bytes. Historical rows can spell the same key with different
// base64 padding bits. Invalid text cannot be a device key.
func retiredKeys(public []string) removalTargets {
	if len(public) == 0 {
		return nil
	}
	retired := make(removalTargets, len(public))
	for _, text := range public {
		if key, err := wgtypes.ParseKey(text); err == nil {
			retired[key] = true
		}
	}
	return retired
}

// A rejected restart can still reconcile access. Check the actual keys,
// independently of readiness, routing and the replacement's return code.
func (a attempt) confirmAccess(generation Generation, err error) bool {
	if generation == Absent {
		if a.revoked != nil {
			if errors.Is(err, ErrHookHold) {
				return a.m.HeldTunnelGone(a.Name)
			}
			if a.operation == recoverOperation {
				// Recovery checks all journaled names, including a previous
				// interface left behind under a different name.
				return err == nil
			}
			// A failed firewall cleanup can leave PostDown armed after
			// deletion. Recovery must filter its input before the app can
			// forget these keys, even if this worker now loses its lease.
			if pending := a.m.generation(a.Name).cleanup; pending != nil && pending.PostDown != "" && len(a.revoked) != 0 {
				return false
			}
			return a.before != nil
		}
		return a.before != nil && !errors.Is(err, ErrAccessPending)
	}
	if generation == Unknown || a.device == nil {
		return false
	}
	if a.revoked != nil {
		if errors.Is(err, errRetiredGrant) {
			return false
		}
		for _, peer := range a.device.Peers {
			if a.revoked[peer.PublicKey] {
				return false
			}
		}
		return true
	}
	if a.clients == nil || errors.Is(err, ErrAccessPending) {
		return false
	}
	expected := make(map[wgtypes.Key]bool, len(a.clients))
	for _, client := range a.clients {
		key, err := wgtypes.ParseKey(client.PublicKey)
		if err != nil {
			return false
		}
		expected[key] = true
	}
	for _, peer := range a.device.Peers {
		if !expected[peer.PublicKey] {
			return false
		}
		delete(expected, peer.PublicKey)
	}
	return len(expected) == 0
}

// Read the final attempt, including observations made after deferring finish.
func (a *attempt) finish(err *error) {
	c := a.m.controller(a.Name)
	generation := a.observe()
	confirmed, proof := a.accessProof(generation, *err)
	g := a.m.generation(a.Name)
	if g.runtime.record != nil {
		c.departed = nil
	} else if a.before != nil && (generation == Absent || g.restore != nil) {
		// PostDown verified departure before scheduling restoration. Keep
		// the identity for a fresh check even if this lookup failed.
		r := a.before
		c.departed = &state.HookRecord{Name: r.Name, Namespace: r.Namespace, LinkGroup: r.LinkGroup, Index: r.Index}
		c.departed.Env.Amnezia = r.Env.Amnezia
	}
	if a.revoked != nil && !confirmed {
		*err = errors.Join(*err, ErrAccessPending)
		// A guard or a down link can contain access, but neither proves
		// peer removal. Keep the journal for a retry on the serving network.
		if g.link.index != 0 {
			a.m.setReady(a.Name, false)
			suspendErr := a.m.suspendPendingAccess(a.Name)
			*err = errors.Join(*err, suspendErr)
			if suspendErr == nil && g.base.kind != "" {
				g.base.rebuild = true
			}
			generation = Unknown
		}
	}
	f := observation{
		operation: a.operation, generation: generation, confirmed: confirmed, proof: proof,
		ready:          generation.survived() && a.m.Ready(a.m.sessionContext, a.Name),
		restorePending: g.restore != nil,
		err:            *err, staged: a.staged, retryLive: a.retryLive, restoring: a.restoring,
		preDownCompleted: g.runtime.preDownCompleted, pendingRoutes: g.runtime.pendingRoutes,
		rebuild: g.base.rebuild,
	}
	if e := a.current; e != nil {
		// Journal recovery may itself withdraw grants. Report both attempts,
		// including partial effects, before the next command is chosen.
		e.observations = append(e.observations, f)
		return
	}
	// Direct host operations have no enclosing reconciliation command.
	c.last = c.last.observed(f)
}

type observation struct {
	operation                                Operation
	generation                               Generation
	ready, confirmed, restorePending         bool
	proof                                    *AccessProof
	err                                      error
	staged, retryLive, restoring             bool
	preDownCompleted, pendingRoutes, rebuild bool
}

func (g Generation) survived() bool {
	return g == Retained || g == Restored || g == Started
}
