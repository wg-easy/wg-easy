package network

import (
	"errors"
	"net/netip"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func (routes *routePlan) restoreLearned(journal *state.HookJournal, name, namespace string) error {
	remembered, err := journal.RestoreLearned(name, namespace)
	if err != nil {
		return err
	}
	for key := range routes.passive {
		if addr, ok := remembered[key.String()]; ok {
			routes.rememberEndpoint(key, addr)
		}
	}
	return nil
}

// Learned addresses are routing hints only for peers without a saved endpoint.
func (routes *routePlan) rememberEndpoint(key wgtypes.Key, addr netip.AddrPort) {
	if !routes.passive[key] {
		return
	}
	if routes.learned == nil {
		routes.learned = make(map[wgtypes.Key]netip.AddrPort)
	}
	// An IPv4-mapped address uses the IPv4 socket and routing policy.
	routes.learned[key] = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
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
		if err := m.restoreStartupEndpoints(a.routes, name, r.Namespace); err != nil {
			if !r.HasDownHooks() {
				return err
			}
			// Leave the unreadable file for the down hooks. The proposal
			// carries fresh observations until the mandatory release check.
			a.deferredSnapshot = true
		}
		live, err := m.recoveredStats(m.sessionContext, r)
		if err != nil {
			return err
		}
		// A live observation wins over the journal, then the cached hint.
		// Admission can reject the replacement and reconcile the serving
		// routes. That write must include fresher hints for silent peers.
		link := &m.generation(name).link
		inheritEndpoints(live, a.routes.learned)
		inheritEndpoints(live, link.learned)
		if !link.hintsSaved(a.routes.learned) {
			link.hintsUncertain = true
		}
		link.retainPassiveHints(live.Peers)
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

// A cold preflight only resolves configured peers. Learned addresses stay
// in the routing journal and never become configured device endpoints.
func (s tunnelConfig) useEndpoints(endpoints map[string]vpn.CheckedEndpoint) error {
	if endpoints == nil {
		return nil
	}
	for i := range s.peers {
		peer := &s.peers[i]
		if peer.Endpoint == nil {
			continue
		}
		key, err := wgtypes.ParseKey(peer.PublicKey)
		if err != nil {
			return err
		}
		if err := peer.UseCheckedEndpoint(endpoints[key.String()]); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) restoreStartupEndpoints(routes *routePlan, name, namespace string) error {
	journal, err := m.owner.OpenHookJournal(m.sessionContext)
	if err != nil {
		return err
	}
	defer journal.Release()
	return routes.restoreLearned(journal, name, namespace)
}

// Warm restarts resolve while the serving device is still available. Keep
// each answer on its peer through the up hooks and the device write. A cold
// PreUp can instead establish DNS before the first configuration.
func (a *admission) configuredEndpoints() error {
	s := a.next
	control := vpn.Control{Kind: s.driver.kind, Userspace: s.driver.executable != nil}
	switch a.phase {
	case coldStart:
		if !a.due(throughPreUp) {
			return nil
		}
		checked, err := control.CheckStartEndpoints(a.ctx, s.peers, a.name, a.resolve)
		if err != nil {
			return err
		}
		for _, endpoint := range checked {
			a.configured = append(a.configured, endpoint.Address)
		}
		if a.resolve {
			return s.useEndpoints(checked)
		}
		return nil
	case beforeDown:
		var err error
		a.configured, err = control.ProposedEndpoints(a.ctx, s.peers, nil, nil)
		if err != nil {
			return err
		}
	default:
		// The DNS answer is pinned, but a down hook may have removed
		// its zone even when the endpoint lies outside every pool.
		for _, peer := range s.peers {
			if checked, ok := peer.CheckedEndpoint(); ok {
				a.configured = append(a.configured, checked.Address)
			}
		}
	}
	return a.routeFailure(a.devicePaths().checkZones(a.ctx))
}

func (a *admission) departingIndex() int {
	if a.old != nil {
		return a.old.Index
	}
	// The old index can already have been reused after deletion.
	return 0
}

func (a *admission) routeFailure(err error) error {
	if a.phase == afterPostDown && errors.Is(err, ErrRouteConflict) {
		return proposalBlocker(err)
	}
	return err
}

// Start each prediction with the selected device and configured endpoints.
// Only a currently serving generation can contribute disappearing policy.
func (a *admission) devicePaths() routeEndpoints {
	paths := routeEndpoints{
		replacementRoutes: a.routes, userspace: a.next.driver.executable != nil,
		listenPort: int(a.next.Device.ListenPort), firewallMark: int(a.mark),
		endpoints: a.configured, noLowerBroadcast: a.noLowerBroadcast,
	}
	if a.old != nil {
		paths.departingGateway = a.old.Gateway
		paths.departingIndex = a.old.Index
		paths.noLowerBroadcast = a.m.generation(a.old.Name).link.noLowerBroadcast
	} else if a.phase == coldStart {
		paths.futureInterface = a.name
	}
	return paths
}

func (a *admission) poolPaths() routeEndpoints {
	paths := a.devicePaths()
	for _, ep := range a.routes.learned {
		paths.endpoints = append(paths.endpoints, ep)
	}
	return paths
}

// Address assignment precedes gateway setup. A remembered peer can
// leave an entire pool unassigned until PostUp supplies a host route.
func (a *admission) initialPools() error {
	s := a.next
	if a.phase == coldStart {
		if !a.due(throughPreUp) || len(a.routes.learned) == 0 || s.Hooks.PostUp == "" {
			return nil
		}
		paths := a.poolPaths()
		paths.replacementRoutes = nil
		var err error
		a.initialAddresses, _, err = s.initialAddresses(a.ctx, 0, paths)
		return err
	}
	if !s.hasRestartHooks(a.old) {
		// With stable policy the gateway's planned mark can protect a peer.
		return nil
	}
	// Hooks can remove policy or change the socket mark. Only a
	// surviving uplink route can protect a warm restart through teardown.
	return a.checkPools(true)
}

func (a *admission) checkPools(hooks bool) error {
	paths := a.poolPaths()
	var history hookRouteChanges
	if a.old != nil && hooks {
		history = a.m.generation(a.old.Name).link.hookRoutes
	}
	if hooks {
		paths.listenPort, paths.firewallMark = 0, 0
		paths.replacementRoutes = nil
	}
	return a.routeFailure(checkPoolRoutes(a.ctx, a.departingIndex(), a.next.addresses, paths, hooks, history))
}

func (a *admission) transportRoutes() error {
	hooks := a.next.hasRestartHooks(a.old)
	if !hooks {
		if err := a.checkPools(false); err != nil {
			return err
		}
	}
	if a.old == nil || len(a.routes.learned) == 0 {
		return nil
	}
	paths := a.devicePaths()
	paths.endpoints = nil
	for _, ep := range a.routes.learned {
		paths.endpoints = append(paths.endpoints, ep)
	}
	var history hookRouteChanges
	if hooks {
		paths.listenPort, paths.firewallMark = 0, 0
		history = a.m.generation(a.old.Name).link.hookRoutes
	}
	return a.routes.checkLearnedSites(a.ctx, a.old.Index, paths, history)
}

// The initial MTU is selected before PostUp. Passive hints never become
// device endpoints, so those peers still need the roaming fallback.
func (a *admission) initialMTU() error {
	s, paths := a.next, a.devicePaths()
	if a.old != nil {
		return proposalBlocker(a.m.checkRestartMTU(a.ctx, a.old, s, paths))
	}
	if !a.due(throughPreUp) {
		return nil
	}
	if a.initialAddresses != nil {
		s.addresses = a.initialAddresses
	}
	err := s.checkColdMTU(a.ctx, a.name, paths, a.routes)
	if a.phase == afterPostDown && errors.Is(err, ErrAutomaticMTU) {
		return proposalBlocker(err)
	}
	return err
}
