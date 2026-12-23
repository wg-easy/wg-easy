package network

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"github.com/Jipok/wgctrl-go/wgtypes"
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
	backend  driverSelection
	handoff  hookSet
	check    func(*admission) error
	deferred func(*admission) error
	atUse    func(*startup) error
	verify   func(*startup) error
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
			{check: (*admission).socketRemoval, handoff: preDownHook},
			{check: (*admission).filterRemoval, handoff: preDownHook},
			{check: (*admission).gatewayRemoval, handoff: preDownHook},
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
	previousPort     int
	mark             uint32 // Predicted socket selector for this admission only.
	peers            []vpn.PeerStat
	journal          *state.HookJournal
	selection        *state.LearnedSelection
	configured       []netip.AddrPort
	initialAddresses []netip.Prefix
	// PostDown has released the old link and its port.
	departed         *state.HookRecord
	noLowerBroadcast bool
}

// Manual restarts, live rebuilds and interrupted teardowns all recheck the
// serving generation here before starting (or resuming) its down hooks.
func (m *Manager) admitReplacement(old *state.HookRecord, plan *startPlan) error {
	if err := vpn.ValidatePeers(plan.next.peers); err != nil {
		return err
	}
	ctx, cancel := m.operationContext(m.lifetime(old.Name))
	defer cancel()
	j, err := m.owner.OpenHookJournal(m.sessionContext)
	if err != nil {
		return err
	}
	defer j.Release()
	a := admission{m: m, ctx: ctx, phase: beforeDown, name: old.Name, old: old, startPlan: plan, journal: j}
	if err := a.validate(); err != nil {
		return err
	}
	// No hook runs between endpoint admission and saving the proposal.
	return m.generation(old.Name).link.publishLearned(a.selection, plan.routes.learned)
}

// Recheck only the consumers still ahead. A hook checkpoint is authoritative
// even when a previous manager wrote it. After release the old interface is
// no longer a valid selector, even when no PostDown command was armed.
func (remaining lifecyclePlan) recheck(x *teardown, phase transitionPhase) error {
	if !x.sameNamespace || x.record.Failed != "" {
		return nil
	}
	if x.proposal == nil {
		// A surviving inherited link needs the same removal checks. A
		// shutdown or fail-closed stop must still retire the device.
		if phase == afterPreDown && x.link != nil && x.replacement != "" && x.mode != shutdownTeardown {
			a := admission{m: x.m, ctx: x.m.cleanupContext, phase: phase, name: x.name, old: x.record, inherited: x.inherited}
			if err := remaining.admit(&a); err != nil {
				return errors.Join(err, x.m.suspendGeneration(x.name, x.record))
			}
		}
		return nil
	}
	a := admission{m: x.m, ctx: x.m.sessionContext, phase: phase, name: x.replacement, startPlan: x.proposal}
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
		a.previousPort = int(x.m.generation(x.name).base.port)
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
	cause     error
	shared    bool
	rejection Rejection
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

// Each pass walks the same plan. Admission may look ahead, including
// over the remaining steps after a down hook. Execution never looks ahead.
func (plan lifecyclePlan) admit(a *admission) error {
	a.pending = 0
	remaining := a.remainingHooks()
	for _, step := range plan {
		if step.down != nil && a.old == nil || step.up != nil && a.startPlan == nil {
			continue
		}
		if err := step.probe(a); err != nil {
			return err
		}
		a.pending |= step.hook & remaining
	}
	return nil
}

func (plan lifecyclePlan) teardown(x *teardown) error {
	for i, step := range plan {
		if step.down == nil {
			continue
		}
		if err := step.down(x); err != nil {
			return err
		}
		if step.recheck != noRecheck {
			if err := plan[i+1:].recheck(x, step.recheck); err != nil {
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
		if req.verify != nil && req.backend.matches(&x.startPlan, x.m, x.name) {
			if err := req.verify(x); err != nil {
				return fmt.Errorf("%s: %w", step.name, err)
			}
		}
	}
	return nil
}
