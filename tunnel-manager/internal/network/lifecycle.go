package network

import (
	"errors"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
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
	return err == ErrPendingDefaultRoutes || err == ErrPendingTransport
}

// Outcome describes observed effects independently of the operation's error.
// In particular, a completed PreDown can leave an intact, unready tunnel.
type Outcome struct {
	Intent          Intent       `json:"intent,omitempty"`
	RestorePending  bool         `json:"restorePending,omitempty"`
	Operation       Operation    `json:"operation"`
	Generation      Generation   `json:"generation"`
	Ready           bool         `json:"ready"`
	AccessConfirmed bool         `json:"accessConfirmed"`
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
	serving bool  // A published generation, even while its teardown is interrupted.
	repair  bool  // Saved validation failed before cold preparation.
	hold    error // Preserve the original diagnostic until acknowledged.

	last        Outcome
	syncPending bool
	departed    *state.HookRecord // Identity for a fresh absence check after teardown.
}

func (m *Manager) controller(name string) *controller {
	c := m.controllers[name]
	if c == nil {
		c = &controller{}
		m.controllers[name] = c
	}
	return c
}

func (m *Manager) Outcome(name string) Outcome { return m.controller(name).last }

type attempt struct {
	m         *Manager
	name      string
	operation Operation
	before    *state.HookRecord
	staged    bool
	retryLive bool
	restoring bool
	clients   []ClientSettings
	revoked   map[wgtypes.Key]bool
	device    *vpn.DeviceStats
}

func (m *Manager) begin(name string, op Operation, clients []ClientSettings) attempt {
	a := attempt{m: m, name: name, operation: op, clients: clients}
	if r := m.generation(name).runtime.record; r != nil {
		before := *r
		a.before = &before
	} else if op == access {
		a.before = m.controller(name).departed
	}
	return a
}

func (m *Manager) beginApply(name string, op Operation, input Startup) attempt {
	return m.beginUpdate(name, op, input.desired(), input.RevokedKeys)
}

func (m *Manager) beginUpdate(name string, op Operation, input desiredConfig, revoked []string) attempt {
	a := m.begin(name, op, input.Clients)
	a.revoked = retiredKeys(revoked)
	base := m.generation(name).base
	if base.network != nil && input.Device != nil && input.Network != nil {
		a.staged = input.Device.ListenPort != base.port || input.Network.Uplink != base.network.Uplink ||
			input.Network.IPv4CIDR != base.network.IPv4CIDR || input.Network.IPv6CIDR != base.network.IPv6CIDR
	}
	return a
}

func (a *attempt) observe() Generation {
	m, name := a.m, a.name
	if !validName(name) || !m.owner.Held() {
		return Unknown
	}
	g := m.generation(name)
	r := g.runtime.record
	if r == nil {
		if a.before != nil {
			// Check the index too. An absent name can hide a renamed link.
			link, same, err := m.linkForTeardown(a.before)
			if err == nil && same && link == nil {
				return Absent
			}
		} else if m.untrackedTunnelGone(name, false) {
			return Absent
		}
		return Unknown
	}
	link, same, err := m.linkForTeardown(r)
	if err == nil && same && link == nil {
		return Absent
	}
	if err != nil || !same || link == nil || !link.Up || r.LinkGroup == 0 || !g.tracked() {
		return Unknown
	}
	// Check the supervisor's private control identity as well as the raw link
	// on both sides of a fresh device read. A name match alone is insufficient.
	stats, err := m.readDeviceStats(m.sessionContext, name)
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

// Compare key bytes. Historical rows can spell the same key with different
// base64 padding bits. Invalid text cannot be a device key.
func retiredKeys(public []string) map[wgtypes.Key]bool {
	if len(public) == 0 {
		return nil
	}
	retired := make(map[wgtypes.Key]bool, len(public))
	for _, text := range public {
		if key, err := wgtypes.ParseKey(text); err == nil {
			retired[key] = true
		}
	}
	return retired
}

var errRetiredGrant = errors.New("a saved client still requests a key pending removal")

// A partial rotation may have left another client claiming an earlier key.
// Reject before installing that grant, even briefly, on a serving generation.
func (a attempt) checkGrants() error {
	if a.revoked != nil {
		for _, client := range a.clients {
			if key, err := wgtypes.ParseKey(client.PublicKey); err == nil && a.revoked[key] {
				return errRetiredGrant
			}
		}
	}
	return nil
}

// A rejected restart can still reconcile access. Check the actual keys,
// independently of readiness, routing and the replacement's return code.
func (a attempt) confirmAccess(generation Generation, err error) bool {
	if generation == Absent {
		if a.revoked != nil {
			if errors.Is(err, ErrHookHold) {
				return a.m.HeldTunnelGone(a.name)
			}
			if a.operation == recoverOperation {
				// Recovery checks all journaled names, including a previous
				// interface left behind under a different name.
				return err == nil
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

func (a attempt) finish(err *error) {
	c := a.m.controller(a.name)
	o := c.last
	o.Operation, o.Generation = a.operation, a.observe()
	o.AccessConfirmed = a.confirmAccess(o.Generation, *err)
	g := a.m.generation(a.name)
	if g.runtime.record != nil {
		c.departed = nil
	} else if o.Generation == Absent && a.before != nil {
		r := a.before
		c.departed = &state.HookRecord{Name: r.Name, Namespace: r.Namespace, LinkGroup: r.LinkGroup, Index: r.Index}
		c.departed.Env.Amnezia = r.Env.Amnezia
	}
	if a.revoked != nil && !o.AccessConfirmed {
		*err = errors.Join(*err, ErrAccessPending)
		// A guard or a down link can contain access, but neither proves
		// peer removal. Keep the journal for a retry on the serving network.
		if g.link.index != 0 {
			a.m.setReady(a.name, false)
			suspendErr := a.m.suspendPendingAccess(a.name)
			*err = errors.Join(*err, suspendErr)
			if suspendErr == nil && g.base.kind != "" {
				g.base.rebuild = true
			}
			o.Generation = Unknown
		}
	}
	survived := o.Generation == Retained || o.Generation == Restored || o.Generation == Started
	o.Ready = survived && a.m.Ready(a.m.sessionContext, a.name)
	o.RestartCause = RestartCauseFor(*err)
	o.RestorePending = g.replacement.restore != nil
	switch {
	case a.operation == start || a.operation == activate:
		o.StagedOnly = false
		o.RestartRequired = o.Generation != Started
		if o.Generation == Started && *err == nil {
			c.syncPending = g.runtime.pendingRoutes
		}
	case a.operation == prepare || a.operation == recoverOperation || a.restoring:
		o.StagedOnly = a.staged && (survived || o.RestorePending) && !g.runtime.preDownCompleted && (!o.RestartRequired || o.StagedOnly)
		o.RestartRequired = true
		if o.Generation == Restored && g.runtime.pendingRoutes {
			c.syncPending = true
		}
	case a.operation == apply || a.operation == rebuild:
		pending := o.RestartCause != ""
		o.RestartRequired = a.staged || pending || g.runtime.preDownCompleted
		o.StagedOnly = a.staged && !pending && !g.runtime.preDownCompleted
		c.syncPending = a.retryLive || !survived || (*err != nil && !OnlyPendingRestart(*err))
	case a.operation == access:
		c.syncPending = c.syncPending || *err != nil
	}
	o.SyncPending = c.syncPending || errors.Is(*err, ErrAccessPending) || errors.Is(*err, ErrRebuildRequired)
	c.syncPending = o.SyncPending
	if *err == nil && (a.operation == recoverOperation || a.operation == prepare) {
		o.InspectionHold = false
	}
	o.InspectionHold = o.InspectionHold || errors.Is(*err, ErrHookHold) || errors.Is(*err, hooks.ErrUnconfirmedGroup)
	switch {
	case o.InspectionHold:
		o.Next = Hold
	case o.RestorePending || g.base.rebuild:
		o.Next = Rebuild
	case !survived:
		o.Next = Recover
	case o.SyncPending:
		o.Next = Sync
	default:
		o.Next = Maintain
	}
	c.last = o
}
