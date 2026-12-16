package network

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// These are the boundaries where a hook can invalidate an earlier check.
// The journal remains the authority on which hooks have already run.
type transitionPhase uint8

const (
	noRecheck transitionPhase = iota
	coldStart
	beforeDown
	afterPreDown
	afterPostDown
)

// A handoff is possible only when the journal or expanded proposal
// still contains the command and it runs before the consumer.
type hookSet uint8

const (
	preDownHook hookSet = 1 << iota
	postDownHook
	preUpHook
	postUpHook
	downHooks    = preDownHook | postDownHook
	throughPreUp = downHooks | preUpHook
)

func (a *admission) remainingHooks() hookSet {
	var hooks hookSet
	if a.old != nil {
		if a.old.PreDown != "" {
			hooks |= preDownHook
		}
		if a.old.PostDown != "" {
			hooks |= postDownHook
		}
	}
	if a.startPlan == nil {
		return hooks
	}
	if a.next.Hooks.PreUp != "" {
		hooks |= preUpHook
	}
	if a.next.Hooks.PostUp != "" {
		hooks |= postUpHook
	}
	return hooks
}

func (a *admission) due(handoff hookSet) bool { return a.pending&handoff == 0 }

// A handoff can defer acquisition while some facts are still needed now.
// A probe never reserves the resource. Check the effect at its first
// consumer and recheck any state that PostUp could have changed.
type prerequisite struct {
	backend     driverSelection
	handoff     hookSet
	check       func(*admission) error
	deferred    func(*admission) error
	atUse       func(*startup) error
	verify      func(*startup) error
	afterPostUp func(*startup, *vpn.DeviceStats) error
}

// Admission, journaled teardown and activation follow one order. A check
// predicts a consumer's needs. Verification observes its actual effect.
type lifecyclePlan []lifecycleStep

type lifecycleStep struct {
	name     string
	hook     hookSet
	requires []prerequisite
	recheck  transitionPhase
	down     func(*teardown) error
	up       func(*startup) error
}

func lifecycleSteps() lifecyclePlan {
	return lifecyclePlan{
		{name: "guard", down: (*teardown).guard, requires: []prerequisite{{check: (*admission).servingGuards}}},
		{name: "preDown", hook: preDownHook, down: (*teardown).preDown},
		{name: "snapshot", down: (*teardown).snapshot, recheck: afterPreDown},
		{name: "delete", down: (*teardown).delete, requires: []prerequisite{
			{check: (*admission).cleanup, handoff: preDownHook},
			{check: (*admission).withdraw, handoff: preDownHook},
		}},
		{name: "withdraw", down: (*teardown).withdraw},
		{name: "postDown", hook: postDownHook, down: (*teardown).postDown},
		{name: "release", down: (*teardown).release, recheck: afterPostDown},

		{name: "create", up: (*startup).create, requires: []prerequisite{
			{check: (*admission).selectDriver, atUse: func(x *startup) error { return vpn.ValidatePeers(x.next.peers) }},
			{check: (*admission).creationResources, handoff: downHooks},
		}},
		{name: "export", up: (*startup).export, requires: []prerequisite{{check: (*admission).export, handoff: downHooks}}},
		{name: "endpoints", up: (*startup).restoreEndpoints, requires: []prerequisite{{check: (*admission).endpoints}}},
		{name: "preUp", hook: preUpHook, up: (*startup).preUp, requires: []prerequisite{
			{check: (*admission).commands},
			{check: (*admission).guards, handoff: downHooks, atUse: (*startup).guards},
		}},
		{name: "configure", up: (*startup).configure, requires: []prerequisite{
			{check: (*admission).configuredEndpoints},
			listener(userspaceDriver),
		}},
		{name: "addresses", up: (*startup).addresses, requires: []prerequisite{
			{check: (*admission).ipv6, handoff: throughPreUp},
			{check: (*admission).initialPools},
		}},
		{name: "raise", up: (*startup).raise, requires: []prerequisite{listener(kernelDriver)}},
		{name: "routes", up: (*startup).installRoutes, requires: []prerequisite{
			gatewayResource(),
			{check: (*admission).transportRoutes},
			{check: (*admission).initialMTU},
		}},
		{name: "postUp", hook: postUpHook, up: (*startup).postUp, requires: []prerequisite{
			{check: (*admission).clientRules, handoff: throughPreUp, atUse: (*startup).clientRules},
		}},
		{name: "verify", up: (*startup).verify},
		{name: "publish", up: (*startup).publish},
	}
}

// One observation of the host. A fresh admission is built after each down
// hook. Only the selected driver, checked peer addresses and route plan
// survive in the proposal. The old link ceases to be a selector on deletion.
type admission struct {
	*startPlan
	m                *Manager
	ctx              context.Context
	name, kind       string
	phase            transitionPhase
	old              *state.HookRecord
	inherited        vpn.Control
	pending          hookSet // remaining commands before the current consumer
	checkOnly        bool    // A standalone Check cannot run hooks to free host resources.
	resolve          bool
	previousPort     int
	mark             uint32 // Predicted socket selector for this admission only.
	peers            []vpn.PeerStat
	configured       []netip.AddrPort
	initialAddresses []netip.Prefix
	// PostDown has released the old link and its port.
	departed         *state.HookRecord
	journal          *state.HookJournal
	noLowerBroadcast bool
}

func (m *Manager) checkRestart(old *state.HookRecord, plan *startPlan, prepare bool) error {
	ctx, cancel := m.operationContext(m.lifetime(old.Name))
	defer cancel()
	a := admission{m: m, ctx: ctx, phase: beforeDown, name: old.Name, old: old, startPlan: plan, checkOnly: !prepare}
	return a.validate()
}

// Recheck only the consumers still ahead. A hook checkpoint is authoritative
// even when a previous manager wrote it. After release the old interface is
// no longer a valid selector, even when no PostDown command was armed.
func (remaining lifecyclePlan) recheck(x *teardown, phase transitionPhase) error {
	if !x.sameNamespace {
		return nil
	}
	if x.proposal == nil {
		// A surviving inherited link needs the same removal checks. A
		// shutdown or fail-closed stop must still retire the device.
		if phase == afterPreDown && x.link != nil && x.replacement != "" && x.mode != shutdownTeardown && x.record.Failed == "" {
			a := admission{m: x.m, ctx: x.m.cleanupContext, phase: phase, name: x.name, old: x.record, inherited: x.inherited}
			if err := remaining.admit(&a); err != nil {
				return errors.Join(err, x.m.suspendGeneration(x.name, x.record))
			}
		}
		return nil
	}
	a := admission{m: x.m, ctx: x.m.sessionContext, phase: phase, name: x.replacement, startPlan: &x.proposal.startPlan}
	switch phase {
	case afterPreDown:
		if !x.hadPreDown || x.link == nil || x.record.Phase != state.HookDeleting {
			return nil
		}
		ctx, cancel := x.m.operationContext(x.m.lifetime(x.name))
		defer cancel()
		a.ctx, a.old, a.previousPort = ctx, x.record, x.servingPort
		for public, addr := range x.hints {
			key, err := wgtypes.ParseKey(public)
			if err != nil {
				return x.rejected(phase, err)
			}
			a.peers = append(a.peers, vpn.PeerStat{PublicKey: key, Endpoint: &addr})
		}
	case afterPostDown:
		a.name, a.kind = x.record.Name, x.proposal.next.driver.kind
		a.departed, a.journal = x.record, x.journal
		a.previousPort = int(x.proposal.running.Device.ListenPort)
		a.noLowerBroadcast = x.noLowerBroadcast
	}
	if err := remaining.admit(&a); err != nil {
		return x.rejected(phase, err)
	}
	return nil
}

// A replacement prerequisite can be specific to the proposal or shared
// with any attempt to recreate the previous network. A probe identifies
// this dependency without deciding which generation can safely serve.
type prerequisiteFailure struct {
	cause  error
	shared bool
}

func (e prerequisiteFailure) Error() string { return e.cause.Error() }
func (e prerequisiteFailure) Unwrap() error { return e.cause }

func proposalBlocker(err error) error {
	if err == nil {
		return nil
	}
	return prerequisiteFailure{cause: err}
}

func (a *admission) validate() error {
	return lifecycleSteps().admit(a)
}

// Exactly one pass is active. Only probes can look ahead, including
// when a down hook has invalidated an earlier admission.
type lifecycleRun struct {
	probe *admission
	down  *teardown
	up    *startup
}

func (plan lifecyclePlan) admit(a *admission) error {
	a.pending = 0
	return plan.run(lifecycleRun{probe: a})
}

func (plan lifecyclePlan) run(run lifecycleRun) error {
	for i, step := range plan {
		switch {
		case run.probe != nil:
			a := run.probe
			if step.down != nil && a.old == nil || step.up != nil && a.startPlan == nil {
				continue
			}
			if err := step.probe(a); err != nil {
				return err
			}
			if step.hook != 0 {
				a.pending |= step.hook & a.remainingHooks()
			}
		case run.down != nil && step.down != nil:
			if err := step.down(run.down); err != nil {
				return err
			}
			if step.recheck != noRecheck {
				if err := plan[i+1:].recheck(run.down, step.recheck); err != nil {
					return err
				}
			}
		case run.up != nil && step.up != nil:
			if err := step.start(run.up); err != nil {
				return err
			}
		}
	}
	return nil
}

func (step lifecycleStep) probe(a *admission) error {
	for _, req := range step.requires {
		if !req.backend.matches(a.startPlan, a.m, a.name) {
			continue
		}
		check := req.check
		if !a.due(req.handoff) {
			check = req.deferred
		}
		if check != nil {
			if err := check(a); err != nil {
				return fmt.Errorf("%s: %w", step.name, err)
			}
		}
	}
	return nil
}

// Some resources have a different live check. Others can only be checked
// by the operation itself (for example binding the listener). Never repeat
// a speculative probe in place of inspecting the result.
func (step lifecycleStep) start(x *startup) error {
	for _, req := range step.requires {
		if req.atUse != nil && req.backend.matches(&x.startPlan, x.m, x.name) {
			if err := req.atUse(x); err != nil {
				return fmt.Errorf("%s: %w", step.name, err)
			}
		}
	}
	if err := step.up(x); err != nil {
		return err
	}
	for _, req := range step.requires {
		if !req.backend.matches(&x.startPlan, x.m, x.name) {
			continue
		}
		if req.verify != nil {
			if err := req.verify(x); err != nil {
				return fmt.Errorf("%s: %w", step.name, err)
			}
		}
		if req.afterPostUp != nil && x.next.Hooks.PostUp != "" {
			x.afterPostUp = append(x.afterPostUp, req.afterPostUp)
		}
	}
	return nil
}

func (a *admission) servingGuards() error {
	r := a.old
	if r.Phase != state.HookReady || !r.Filtering {
		return nil
	}
	// The serving filter must be guarded before PreDown can run.
	if err := firewall.Check(a.ctx, r.Name, !r.Env.DisableIPv6, r.FilterID); err != nil {
		return proposalBlocker(err)
	}
	return proposalBlocker(firewall.CheckRules(a.ctx, r.Name, !r.Env.DisableIPv6, nil))
}

func (a *admission) cleanup() error {
	r, serving := a.old, a.inherited
	if daemon := a.m.generation(r.Name).runtime.daemon; daemon != nil {
		serving = daemon.Control()
	}
	if err := checkSocketSlots(r.Name, r.Owner, serving); err != nil {
		return proposalBlocker(err)
	}
	if r.Filtering {
		// PreDown can release operator references. PostDown runs too late.
		return proposalBlocker(firewall.CheckRemoval(a.ctx, r.Name, !r.Env.DisableIPv6, r.FilterID))
	}
	return nil
}

func (a *admission) withdraw() error {
	r := a.old
	if r.Gateway != nil {
		if err := r.Gateway.CheckRemoval(a.ctx, r.Name); err != nil {
			return proposalBlocker(err)
		}
	}
	// The guard already checked these tools unless PreDown has run.
	if r.Filtering && r.Phase != state.HookReady {
		return proposalBlocker(firewall.Check(a.ctx, r.Name, !r.Env.DisableIPv6, r.FilterID))
	}
	return nil
}

// Driver capabilities influence the rest of admission, including endpoint
// scope. Select once, even when a down hook may supply a publication slot.
func (a *admission) selectDriver() error {
	s := &a.next
	if a.old == nil {
		if err := vpn.ValidatePeers(s.peers); err != nil {
			return err
		}
		if err := a.m.checkNewLink(a.name, a.kind); err != nil {
			return err
		}
	}
	if a.phase != beforeDown && a.phase != coldStart {
		return nil
	}
	// Resumed preparation and restoration already have a selected driver.
	if s.driver != nil {
		return s.driver.recheck(s.Device.Amnezia)
	}
	var err error
	if a.old != nil {
		s.driver, err = a.m.checkReplacementDriver(a.ctx, a.old, s.Device.Amnezia)
	} else {
		s.driver, err = newLinkDriver(a.kind, s.Device.Amnezia)
	}
	return err
}

// Unlike the generated slots needed at deletion, the replacement's public
// socket can be released by PostDown. PreUp runs after creation.
func (a *admission) creationResources() error {
	if a.phase == coldStart {
		return a.probeColdDriver()
	}
	driver := a.next.driver
	if a.departed != nil {
		if err := a.m.checkSocketPublication(a.departed, driver, false); err != nil {
			return err
		}
	}
	if a.phase != beforeDown {
		if err := driver.recheck(a.next.Device.Amnezia); err != nil {
			return proposalBlocker(err)
		}
	}
	if a.old != nil {
		return proposalBlocker(a.m.checkSocketPublication(a.old, driver, true))
	}
	return nil
}

func (a *admission) probeColdDriver() error {
	s, driver := a.next, a.next.driver
	if driver.executable != nil {
		// Startup must publish a socket and launch the selected daemon even
		// without PreUp or transport options. Use the normal creation journal
		// so a crash during the probe can be recovered after a name change.
		return a.m.probeColdDriver(a.ctx, a.name, driver, s.Device.Amnezia)
	}
	// Kernel creation also recovers both drivers' generated sockets. A
	// recovered PostDown may have changed them since the old link stopped.
	owner, err := a.m.owner.Claim()
	if err != nil {
		return err
	}
	return checkSocketSlots(a.name, owner, vpn.Control{})
}

// A down hook may change the directory entry. The real atomic rename
// precedes PreUp and can still fail after a successful target check.
func (a *admission) export() error {
	if err := a.m.owner.CheckConfigTarget(a.name); err != nil {
		return prerequisiteFailure{cause: err, shared: true}
	}
	return nil
}

// A down hook may change the namespace default and PreUp may override
// it on the new interface. PostUp runs too late for gateway assignment.
func (a *admission) ipv6() error {
	if !a.next.DisableIPv6 {
		if err := checkIPv6("default"); err != nil {
			return prerequisiteFailure{cause: err, shared: true}
		}
	}
	return nil
}

func (a *admission) endpoints() error {
	m, name, r := a.m, a.name, a.old
	switch a.phase {
	case coldStart:
		ns, err := networkNamespace()
		if err != nil {
			return err
		}
		return m.restoreStartupEndpoints(a.routes, name, ns)
	case beforeDown:
		// Read eligible snapshots before persisting the admission result.
		// Otherwise rewriting a cached hint makes it newer than a snapshot
		// under a former name. A down hook may still repair a failed read.
		if err := m.restoreStartupEndpoints(a.routes, name, r.Namespace); err != nil && !r.HasDownHooks() {
			return err
		}
		live, err := m.recoveredStats(m.sessionContext, r)
		if err != nil {
			return err
		}
		// A live observation wins over the journal, then the cached hint.
		inheritEndpoints(live, a.routes.learned)
		inheritEndpoints(live, m.generation(name).link.learned)
		a.peers, a.previousPort = live.Peers, live.ListenPort
	case afterPostDown:
		// Carry the observation checked at release across the snapshot
		// reread. A missing journal at activation cannot erase it.
		return a.routes.restoreLearned(a.journal, name, a.departed.Namespace)
	}
	for _, peer := range a.peers {
		if peer.Endpoint != nil {
			a.routes.rememberEndpoint(peer.PublicKey, *peer.Endpoint)
		}
	}
	return nil
}

func (a *admission) commands() error {
	return proposalBlocker(a.next.checkHookCommands(a.old))
}

func (a *admission) guards() error {
	s, old := a.next, a.old
	if !*s.Firewall.Enabled {
		return nil
	}
	var id uint64
	if old != nil {
		id = old.FilterID
	}
	if err := s.checkStartFirewall(a.ctx, a.name, id); err != nil {
		return proposalBlocker(err)
	}
	return proposalBlocker(firewall.CheckRules(a.ctx, a.name, !s.DisableIPv6, nil))
}

func (x *startup) guards() error {
	return x.next.checkStartFirewall(x.ctx, x.name, x.record.FilterID)
}

// The first client policy is installed after PreUp and before PostUp.
func (a *admission) clientRules() error {
	if err := a.m.checkReplyFamilies(a.ctx, a.next.replyFamilies); err != nil {
		return proposalBlocker(err)
	}
	if !*a.next.Firewall.Enabled {
		return nil
	}
	return proposalBlocker(firewall.CheckRules(a.ctx, a.name, !a.next.DisableIPv6, a.next.Firewall))
}

// PreUp can change the available extensions. The generated policy alone
// cannot verify sites masked until another peer expires.
func (x *startup) clientRules() error {
	if x.record.Filtering {
		return x.m.checkReplyFamilies(x.ctx, x.next.replyFamilies)
	}
	return nil
}
