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
	coldStart transitionPhase = iota
	beforeDown
	afterPreDown
	afterPostDown
)

type requirements struct {
	cleanup   bool // removing the old sockets and filter
	create    bool // creating and exporting the new link, before PreUp
	configure bool // programming peers, policy and the device after PreUp
}

func requiredNow(old *state.HookRecord, next tunnelConfig) requirements {
	return requirements{
		cleanup:   old != nil && old.PreDown == "",
		create:    !old.HasDownHooks(),
		configure: !old.HasDownHooks() && next.Hooks.PreUp == "",
	}
}

// The old listener owns its port until deletion. A changed port must be
// available at admission and after either hook. PreUp may arrange an
// unchanged-port handoff or free a port on cold start.
func (phase transitionPhase) needsPortProbe(changed, preUp bool) bool {
	switch phase {
	case coldStart:
		return !preUp
	case afterPostDown:
		return changed || !preUp
	default:
		return changed
	}
}

// The same order drives checks, journaled teardown and activation. The
// caller rereads the saved snapshot between release and create. Each probe
// predicts a consumer's needs, never replacing its fallible operation.
// A nil check means the evidence only exists during execution.
type lifecycleStep struct {
	name string
	// A handoff permits an earlier pending hook to supply the resource.
	// Each fresh admission walks the remaining commands in consumer order.
	hook    state.HookPhase
	handoff bool
	check   func(*admission) error
	down    func(*teardown) error
	up      func(*startup) error
}

func lifecycleSteps() []lifecycleStep {
	return []lifecycleStep{
		{name: "guard", check: (*admission).servingGuards, down: (*teardown).guard},
		{name: "preDown", hook: state.HookPreDown, down: (*teardown).preDown},
		{name: "snapshot", down: (*teardown).snapshot},
		{name: "delete", handoff: true, check: (*admission).cleanup, down: (*teardown).delete},
		{name: "withdraw", handoff: true, check: (*admission).withdraw, down: (*teardown).withdraw},
		{name: "postDown", hook: state.HookPostDown, down: (*teardown).postDown},
		{name: "release", down: (*teardown).release},

		{name: "create", check: (*admission).driver, up: (*startup).create},
		{name: "export", handoff: true, check: (*admission).export, up: (*startup).export},
		{name: "endpoints", check: (*admission).endpoints, up: (*startup).restoreEndpoints},
		{name: "preUp", hook: state.HookPreUp, check: (*admission).guards, up: (*startup).preUp},
		{name: "configure", check: (*admission).port, up: (*startup).configure},
		{name: "addresses", handoff: true, check: (*admission).ipv6, up: (*startup).addresses},
		{name: "routes", check: (*admission).paths, up: (*startup).installRoutes},
		{name: "postUp", hook: state.HookPostUp, handoff: true, check: (*admission).clientRules, up: (*startup).postUp},
		{name: "verify", up: (*startup).verify},
		{name: "publish", up: (*startup).publish},
	}
}

// One observation of the host. A fresh admission is built after each down
// hook. Only the selected driver, checked peer addresses and route plan
// survive in the proposal. The old link ceases to be a selector on deletion.
type admission struct {
	*startPlan
	m            *Manager
	ctx          context.Context
	name, kind   string
	phase        transitionPhase
	old          *state.HookRecord
	needs        requirements
	checkOnly    bool // A standalone Check cannot run hooks to free host resources.
	resolve      bool
	previousPort int
	peers        []vpn.PeerStat
	// PostDown has released the old link and its port.
	departed      *state.HookRecord
	journal       *state.HookJournal
	postDownPaths routeEndpoints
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

func (m *Manager) checkAfterPostDown(j *state.HookJournal, r *state.HookRecord, p *preparedRestart, paths routeEndpoints) error {
	a := admission{m: m, ctx: m.sessionContext, phase: afterPostDown, name: r.Name, kind: p.next.driver.kind,
		startPlan: &p.startPlan, departed: r, journal: j, previousPort: int(p.running.Device.ListenPort), postDownPaths: paths}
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
	a.needs = requiredNow(a.old, a.next)
	canCheck := true
	for _, step := range lifecycleSteps() {
		if step.down != nil && a.old == nil {
			continue
		}
		if step.check != nil && (canCheck || !step.handoff) {
			if err := step.check(a); err != nil {
				return fmt.Errorf("%s: %w", step.name, err)
			}
		}
		// The journal clears completed down commands. The next generation
		// already contains the commands after template expansion.
		switch step.hook {
		case state.HookPreDown:
			canCheck = a.needs.cleanup
		case state.HookPostDown:
			canCheck = a.needs.create
		case state.HookPreUp:
			canCheck = a.needs.configure
		case state.HookPostUp:
			canCheck = canCheck && a.next.Hooks.PostUp == ""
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
		if err := r.Gateway.GatewayFilter.CheckRemoval(ctx, r.Name); err != nil {
			return err
		}
	}
	// The guard already checked these tools unless PreDown has run.
	if r.Filtering && r.Phase != state.HookReady {
		return firewall.Check(ctx, r.Name, !r.Env.DisableIPv6, r.FilterID)
	}
	return nil
}

func (a *admission) driver() error {
	m, ctx, name, s := a.m, a.ctx, a.name, &a.next
	if a.old == nil {
		if err := vpn.ValidatePeers(s.peers); err != nil {
			return err
		}
		if err := m.checkNewLink(name, a.kind); err != nil {
			return err
		}
	}
	switch a.phase {
	case coldStart:
		driver, err := newLinkDriver(a.kind, s.Device.Amnezia)
		if err != nil {
			return err
		}
		s.driver = driver
		return a.probeColdDriver()
	case beforeDown:
		// Resuming preparation refreshes host dependencies without selecting
		// a different backend for an already checked proposal.
		if s.driver != nil {
			if err := s.driver.recheck(s.Device.Amnezia); err != nil {
				return err
			}
			break
		}
		driver, err := m.checkReplacementDriver(ctx, a.old, s.Device.Amnezia)
		if err != nil {
			return err
		}
		s.driver = driver
	case afterPostDown:
		if err := m.checkSocketPublication(a.departed, s.driver, false); err != nil {
			return err
		}
		fallthrough
	case afterPreDown:
		if a.needs.create {
			if err := s.driver.recheck(s.Device.Amnezia); err != nil {
				return proposalBlocker(err)
			}
		}
	}
	if a.old != nil && a.needs.create {
		return proposalBlocker(m.checkSocketPublication(a.old, s.driver, true))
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
		if err := checkIPv6Default(); err != nil {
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
	return nil
}

func (a *admission) guards() error {
	s, old := a.next, a.old
	if err := s.checkHookCommands(old); err != nil {
		return proposalBlocker(err)
	}
	if !a.needs.create || !*s.Firewall.Enabled {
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

func (a *admission) port() error {
	port := a.next.Device.ListenPort
	changed := int(port) != a.previousPort
	if !a.phase.needsPortProbe(changed, a.next.Hooks.PreUp != "") {
		return nil
	}
	if err := CheckListenPort(a.name, port); err != nil {
		// After deletion an occupied unchanged port blocks restoration too.
		return prerequisiteFailure{cause: err, shared: !changed}
	}
	return nil
}

func (a *admission) paths() error {
	mark, err := a.gatewayMark()
	if err != nil {
		return proposalBlocker(err)
	}
	switch a.phase {
	case coldStart:
		return a.coldPaths(mark)
	case afterPostDown:
		return a.releasedPaths(mark)
	}
	m, r, s := a.m, a.old, a.next
	paths := routeEndpoints{
		replacementRoutes: a.routes, departingGateway: r.Gateway, noLowerBroadcast: m.generation(r.Name).link.noLowerBroadcast,
		listenPort: int(s.Device.ListenPort), firewallMark: int(mark), userspace: s.driver.executable != nil,
	}
	history := m.generation(r.Name).link.hookRoutes
	if err := a.routes.checkLearnedRoutes(r, s, paths, a.peers, history); err != nil {
		return err
	}
	if a.phase == beforeDown {
		return m.checkRestartEndpoints(r, s, paths)
	}
	paths.endpoints = s.checkedPoolEndpoints(nil)
	if err := s.checkReplacementPools(r, paths, history); err != nil {
		return err
	}
	return proposalBlocker(m.checkRestartMTU(r, s, paths))
}

func (a *admission) coldPaths(mark uint32) error {
	if !a.needs.configure {
		return nil
	}
	driver := a.next.driver
	control := vpn.Control{Kind: driver.kind, Userspace: driver.executable != nil}
	checked, err := control.CheckStartEndpoints(a.ctx, a.next.peers, a.name, a.resolve)
	if err != nil {
		return err
	}
	if err := a.checkColdRoutes(checked, mark); err != nil {
		return err
	}
	if a.resolve {
		return a.next.useEndpoints(checked)
	}
	return nil
}

func (a *admission) releasedPaths(mark uint32) error {
	s, paths := a.next, a.postDownPaths
	if a.needs.configure {
		plan := a.routes
		paths.replacementRoutes = plan
		paths.listenPort = int(s.Device.ListenPort)
		paths.firewallMark = int(mark)
		paths.endpoints = s.checkedPoolEndpoints(nil)
		if err := s.checkColdMTU(a.name, paths, plan); err != nil {
			if errors.Is(err, ErrAutomaticMTU) {
				return proposalBlocker(err)
			}
			return err
		}
	}
	upHooks := s.Hooks.PreUp != "" || s.Hooks.PostUp != ""
	paths.endpoints = s.checkedPoolEndpoints(a.routes.learned)
	if upHooks {
		// An up hook can change policy before the final pool check.
		paths.replacementRoutes = nil
		paths.listenPort, paths.firewallMark = 0, 0
	}
	// The old index can already have been reused. No link is departing now.
	if err := checkPoolRoutes(0, s.addresses, paths, upHooks, hookRouteChanges{}); err != nil {
		if errors.Is(err, ErrRouteConflict) {
			return proposalBlocker(err)
		}
		return err
	}
	return nil
}
