package network

import (
	"context"
	"errors"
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

// Admission walks the same operations as activation. A probe predicts what
// can be checked at this point. It never substitutes for the actual write.
// The final operations use facts that only exist on the new generation.
type startStep struct {
	name  string
	check func(*admission) error
	run   func(*startup) error
}

func startSteps() []startStep {
	return []startStep{
		{"create", (*admission).driver, (*startup).create},
		{"export", (*admission).environment, (*startup).export},
		{"endpoints", (*admission).endpoints, (*startup).restoreEndpoints},
		{"preUp", (*admission).guards, (*startup).preUp},
		{"configure", (*admission).port, (*startup).configure},
		{"routes", (*admission).paths, (*startup).installRoutes},
		{"postUp", nil, (*startup).postUp},
		{"verify", nil, (*startup).verify},
		{"publish", nil, (*startup).publish},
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
	resolve      bool
	previousPort int
	peers        []vpn.PeerStat
	// PostDown has released the old link and its port.
	departed      *state.HookRecord
	journal       *state.HookJournal
	hints         map[string]netip.AddrPort
	postDownPaths routeEndpoints
	restore       bool
}

func (m *Manager) checkRestart(old *state.HookRecord, plan *startPlan) error {
	ctx, cancel := m.operationContext(m.lifetime(old.Name))
	defer cancel()
	a := admission{m: m, ctx: ctx, phase: beforeDown, name: old.Name, old: old, startPlan: plan}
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
	err := a.validate()
	if err != nil && a.restore {
		return m.restoreAfterPostDown(r, p, err)
	}
	return err
}

// A proposal-specific failure retains a verified serving link, or allows a
// restoration after removal. A shared resource failure can prevent both.
func (a *admission) reject(err error) error {
	if err == nil {
		return nil
	}
	switch a.phase {
	case afterPreDown:
		return errors.Join(ErrRestartRejected, err)
	case afterPostDown:
		a.restore = true
	}
	return err
}

func (a *admission) validate() error {
	a.needs = requiredNow(a.old, a.next)
	if a.needs.cleanup {
		if err := a.m.checkSocketCleanup(a.old.Name, a.old.Owner); err != nil {
			return a.reject(err)
		}
	}
	for _, step := range startSteps() {
		if step.check != nil {
			if err := step.check(a); err != nil {
				return err
			}
		}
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
			if err := s.driver.checkAfterDown(s.Device.Amnezia); err != nil {
				return a.reject(err)
			}
		}
	}
	if a.old != nil && a.needs.create {
		return a.reject(m.checkSocketPublication(a.old, s.driver, true))
	}
	return nil
}

func (a *admission) probeColdDriver() error {
	s, driver := a.next, a.next.driver
	owner, err := a.m.owner.Claim()
	if err != nil {
		return err
	}
	if driver.executable != nil && (s.Hooks.PreUp != "" || s.Device.Amnezia != nil) {
		// An AmneziaWG daemon defines its own packet grammar. Also probe
		// before a PreUp command can leave external effects.
		// Use the normal creation journal so a crash during the daemon probe
		// can be recovered even if the configured interface name later changes.
		if err := a.m.probeColdDriver(a.ctx, a.name, driver, s.Device.Amnezia); err != nil {
			return err
		}
	} else if err := a.m.checkSocketCleanup(a.name, owner); err != nil {
		// Kernel creation also recovers both drivers' generated sockets. A
		// recovered PostDown may have changed them since the old link stopped.
		return err
	}
	return nil
}

func (a *admission) environment() error {
	if !a.needs.create {
		return nil
	}
	err := a.m.checkStartupEnvironment(a.name, a.next)
	if a.old != nil {
		return a.reject(err)
	}
	return err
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
		if !r.HasDownHooks() {
			if err := m.restoreStartupEndpoints(a.routes, name, r.Namespace); err != nil {
				return err
			}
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
		hints, err := a.journal.RestoreLearned(name, a.departed.Namespace)
		if err != nil {
			return err
		}
		a.hints = a.startupHints(hints)
	}
	return nil
}

func (a *admission) guards() error {
	s, old := a.next, a.old
	if err := s.checkHookCommands(old); err != nil {
		return a.reject(err)
	}
	if a.needs.configure || a.phase == coldStart {
		if err := a.m.checkReplyFamilies(a.ctx, s.replyFamilies); err != nil {
			return a.reject(err)
		}
	}
	if a.phase == beforeDown || a.needs.create {
		if err := s.checkFilterTransition(a.ctx, a.name, old); err != nil {
			return a.reject(err)
		}
	} else if old.Filtering {
		if err := firewall.Check(a.ctx, a.name, !old.Env.DisableIPv6, old.FilterID); err != nil {
			return a.reject(err)
		}
	}
	return a.reject(s.checkFilterRules(a.ctx, a.name, old))
}

func (a *admission) port() error {
	port := a.next.Device.ListenPort
	changed := int(port) != a.previousPort
	if !a.phase.needsPortProbe(changed, a.next.Hooks.PreUp != "") {
		return nil
	}
	err := CheckListenPort(a.name, port)
	if !changed {
		return err
	}
	return a.reject(err)
}

func (a *admission) paths() error {
	switch a.phase {
	case coldStart:
		return a.coldPaths()
	case afterPostDown:
		return a.releasedPaths()
	}
	m, r, s := a.m, a.old, a.next
	paths, err := m.restartPaths(a.ctx, r, s, a.routes, a.phase == beforeDown || a.needs.configure)
	if err != nil {
		return a.reject(err)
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
	return a.reject(m.checkRestartMTU(r, s, paths))
}

func (a *admission) coldPaths() error {
	if !a.needs.configure {
		return nil
	}
	driver := a.next.driver
	control := vpn.Control{Kind: driver.kind, Userspace: driver.executable != nil}
	checked, err := control.CheckStartEndpoints(a.ctx, a.next.peers, a.name, a.resolve)
	if err != nil {
		return err
	}
	if err := a.m.checkColdRoutes(a.ctx, a.name, a.next, a.routes, driver, checked); err != nil {
		return err
	}
	if a.resolve {
		return a.next.useEndpoints(checked)
	}
	return nil
}

func (a *admission) releasedPaths() error {
	s, paths := a.next, a.postDownPaths
	if s.Hooks.PreUp == "" {
		plan := a.routes
		mark, err := plan.checkGateway(a.ctx, a.name, s, 0, nil)
		if err != nil {
			return a.reject(err)
		}
		paths.replacementRoutes = plan
		paths.listenPort = int(s.Device.ListenPort)
		paths.firewallMark = int(mark)
		paths.endpoints = s.checkedPoolEndpoints(nil)
		if err := s.checkColdMTU(a.name, paths, plan); err != nil {
			if errors.Is(err, ErrAutomaticMTU) {
				return a.reject(err)
			}
			return err
		}
	}
	upHooks := s.Hooks.PreUp != "" || s.Hooks.PostUp != ""
	paths.endpoints = s.checkedPoolEndpoints(a.hints)
	if upHooks {
		// An up hook can change policy before the final pool check.
		paths.replacementRoutes = nil
		paths.listenPort, paths.firewallMark = 0, 0
	}
	// The old index can already have been reused. No link is departing now.
	if err := checkPoolRoutes(0, s.addresses, paths, upHooks, hookRouteChanges{}); err != nil {
		if errors.Is(err, ErrRouteConflict) {
			return a.reject(err)
		}
		return err
	}
	return nil
}
