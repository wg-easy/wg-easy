package network

import (
	"context"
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
	coldStart transitionPhase = iota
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
	if a.next.Hooks.PreUp != "" {
		hooks |= preUpHook
	}
	if a.next.Hooks.PostUp != "" {
		hooks |= postUpHook
	}
	return hooks
}

func (a *admission) due(handoff hookSet) bool { return a.pending&handoff == 0 }

type prerequisite struct {
	handoff hookSet
	check   func(*admission) error
	verify  func(*startup) error
}

// Admission, journaled teardown and activation follow one order. A check
// predicts a consumer's needs. Verification observes its actual effect.
type lifecycleStep struct {
	name     string
	hook     hookSet
	requires []prerequisite
	down     func(*teardown) error
	up       func(*startup) error
}

func lifecycleSteps() []lifecycleStep {
	return []lifecycleStep{
		{name: "guard", down: (*teardown).guard, requires: []prerequisite{{check: (*admission).servingGuards}}},
		{name: "preDown", hook: preDownHook, down: (*teardown).preDown},
		{name: "snapshot", down: (*teardown).snapshot},
		{name: "delete", down: (*teardown).delete, requires: []prerequisite{
			{check: (*admission).cleanup, handoff: preDownHook},
			{check: (*admission).withdraw, handoff: preDownHook},
		}},
		{name: "withdraw", down: (*teardown).withdraw},
		{name: "postDown", hook: postDownHook, down: (*teardown).postDown},
		{name: "release", down: (*teardown).release},

		{name: "create", up: (*startup).create, requires: []prerequisite{
			{check: (*admission).selectDriver},
			{check: (*admission).creationResources, handoff: downHooks},
		}},
		{name: "export", up: (*startup).export, requires: []prerequisite{{check: (*admission).export, handoff: downHooks}}},
		{name: "endpoints", up: (*startup).restoreEndpoints, requires: []prerequisite{{check: (*admission).endpoints}}},
		{name: "preUp", hook: preUpHook, up: (*startup).preUp, requires: []prerequisite{
			{check: (*admission).commands},
			{check: (*admission).guards, handoff: downHooks},
		}},
		{name: "configure", up: (*startup).configure, requires: []prerequisite{
			{check: (*admission).configuredEndpoints},
			userspaceBind,
		}},
		{name: "addresses", up: (*startup).addresses, requires: []prerequisite{
			{check: (*admission).ipv6, handoff: throughPreUp},
			{check: (*admission).initialPools},
		}},
		{name: "raise", up: (*startup).raise, requires: []prerequisite{kernelBind}},
		{name: "routes", up: (*startup).installRoutes, requires: []prerequisite{
			{check: (*admission).gateway},
			{check: (*admission).transportRoutes},
			{check: (*admission).initialMTU},
		}},
		{name: "postUp", hook: postUpHook, up: (*startup).postUp, requires: []prerequisite{{check: (*admission).clientRules, handoff: throughPreUp}}},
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

func (m *Manager) checkAfterPreDown(r *state.HookRecord, p *preparedRestart, name string, hints map[string]netip.AddrPort, port int) error {
	ctx, cancel := m.operationContext(m.lifetime(r.Name))
	defer cancel()
	a := admission{m: m, ctx: ctx, phase: afterPreDown, name: name, old: r, startPlan: &p.startPlan, previousPort: port}
	for public, addr := range hints {
		key, err := wgtypes.ParseKey(public)
		if err != nil {
			return err
		}
		a.peers = append(a.peers, vpn.PeerStat{PublicKey: key, Endpoint: &addr})
	}
	return a.validate()
}

func (m *Manager) checkAfterPostDown(j *state.HookJournal, r *state.HookRecord, p *preparedRestart, noLowerBroadcast bool) error {
	a := admission{m: m, ctx: m.sessionContext, phase: afterPostDown, name: r.Name, kind: p.next.driver.kind,
		startPlan: &p.startPlan, departed: r, journal: j, previousPort: int(p.running.Device.ListenPort), noLowerBroadcast: noLowerBroadcast}
	return a.validate()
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
	return a.checkSteps(lifecycleSteps())
}

func (a *admission) checkSteps(steps []lifecycleStep) error {
	remaining := a.remainingHooks()
	a.pending = 0
	for _, step := range steps {
		if step.down != nil && a.old == nil {
			continue
		}
		for _, req := range step.requires {
			if req.check != nil && a.due(req.handoff) {
				if err := req.check(a); err != nil {
					return fmt.Errorf("%s: %w", step.name, err)
				}
			}
		}
		a.pending |= step.hook & remaining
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
	return proposalBlocker(a.m.checkRemoval(a.ctx, a.old, vpn.Control{}))
}

func (m *Manager) checkRemoval(ctx context.Context, r *state.HookRecord, serving vpn.Control) error {
	if daemon := m.generation(r.Name).runtime.daemon; daemon != nil {
		serving = daemon.Control()
	}
	if err := checkSocketSlots(r.Name, r.Owner, serving); err != nil {
		return err
	}
	if r.Filtering {
		// PreDown can release operator references. PostDown runs too late.
		return firewall.CheckRemoval(ctx, r.Name, !r.Env.DisableIPv6, r.FilterID)
	}
	return nil
}

func (a *admission) withdraw() error {
	return proposalBlocker(checkWithdrawal(a.ctx, a.old))
}

func checkWithdrawal(ctx context.Context, r *state.HookRecord) error {
	if r.Gateway != nil {
		if err := r.Gateway.CheckRemoval(ctx, r.Name); err != nil {
			return err
		}
	}
	// The guard already checked these tools unless PreDown has run.
	if r.Filtering && r.Phase != state.HookReady {
		return firewall.Check(ctx, r.Name, !r.Env.DisableIPv6, r.FilterID)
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

// A userspace device can bind during the configuration write. A kernel
// link first consumes its configured port when brought up.
var (
	userspaceBind = listener(true)
	kernelBind    = listener(false)
)

func listener(userspace bool) prerequisite {
	return prerequisite{
		check: func(a *admission) error {
			if userspace != (a.next.driver.executable != nil) {
				return nil
			}
			return a.port()
		},
		verify: func(x *startup) error {
			selected := x.m.generation(x.name).runtime.daemon != nil
			if x.next.driver != nil {
				selected = x.next.driver.executable != nil
			}
			if userspace != selected {
				return nil
			}
			return x.verifyListener()
		},
	}
}

func (a *admission) port() error {
	port := a.next.Device.ListenPort
	changed := int(port) != a.previousPort
	// The serving listener owns an unchanged port until deletion. Only
	// cold starts and the released original port allow a PreUp handoff.
	if !changed && a.old != nil {
		return nil
	}
	if !a.due(preUpHook) && (a.phase == coldStart || !changed) {
		return nil
	}
	if err := CheckListenPort(a.name, port); err != nil {
		// After deletion an occupied unchanged port blocks restoration too.
		return prerequisiteFailure{cause: err, shared: !changed}
	}
	return nil
}

// A successful write is not evidence that the requested port took effect.
// Check the owned device before continuing. Activation checks it again
// after any remaining hooks and before committing the address plan.
func (x *startup) verifyListener() error {
	device, err := x.m.readDeviceStats(x.ctx, x.name)
	if err != nil {
		return err
	}
	if port := x.next.Device.ListenPort; device.ListenPort != int(port) {
		return fmt.Errorf("expected UDP listen port %d for %s, observed %d", port, x.name, device.ListenPort)
	}
	return nil
}
