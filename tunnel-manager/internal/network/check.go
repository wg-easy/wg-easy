package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"slices"
	"syscall"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

var ErrRoutedReply = errors.New("routed reply firewall check failed")

// Check verifies host requirements before SQLite commits a new routed reply
// family or an explicit restart tears down a working generation.
func (m *Manager) Check(name string, filter bool, families []string, s Startup) error {
	_, err := m.check(name, filter, families, s, false)
	return err
}

// CheckStart checks the proposed generation after journal recovery and before
// SQLite replaces saved client addresses. PreUp can establish DNS and routes.
func (m *Manager) CheckStart(name, kind string, families []string, input Startup) error {
	m.checkedStart = checkedStart{}
	s, err := input.startConfig(name)
	if err != nil {
		return err
	}
	routes, err := s.routePlan()
	if err != nil {
		return err
	}
	if err := vpn.ValidatePeers(s.peers); err != nil {
		return err
	}
	if err := m.checkNewLink(name, kind); err != nil {
		return err
	}
	if err := m.owner.CheckConfigTarget(name); err != nil {
		return err
	}
	driver, err := newLinkDriver(kind, s.Device.Amnezia)
	if err != nil {
		return err
	}
	if err := s.checkHookCommands(nil); err != nil {
		return err
	}
	ctx, cancel := m.operationContext(m.lifetime(name))
	defer cancel()
	owner, err := m.owner.Claim()
	if err != nil {
		return err
	}
	if driver.executable != nil {
		// Use the normal creation journal so a crash during the daemon probe
		// can be recovered even if the configured interface name later changes.
		if err := m.probeColdDriver(ctx, name, driver, s.Device.Amnezia); err != nil {
			return err
		}
	} else if err := m.checkSocketCleanup(name, owner); err != nil {
		// Kernel creation also recovers both drivers' generated sockets. A
		// recovered PostDown may have changed them since the old link stopped.
		return err
	}
	if err := s.checkStartFirewall(ctx, name, 0); err != nil {
		return err
	}
	if err := m.checkReplyFamilies(ctx, families); err != nil {
		return err
	}
	if err := s.checkFilterRules(ctx, name, nil); err != nil {
		return err
	}
	if err := s.checkNewLinkIPv6(); err != nil {
		return err
	}
	// Startup restores the journal before PreUp, even with no passive peers.
	namespace, err := networkNamespace()
	if err != nil {
		return err
	}
	if err := m.restoreStartupEndpoints(routes, name, namespace); err != nil {
		return err
	}
	var endpoints map[string]vpn.CheckedEndpoint
	if s.Hooks.PreUp == "" {
		// PreUp can free the listen port or create a peer's uplink.
		if err := CheckListenPort(name, s.Device.ListenPort); err != nil {
			return err
		}
		control := vpn.Control{Kind: driver.kind, Userspace: driver.executable != nil}
		checked, err := control.CheckStartEndpoints(ctx, s.peers, name, input.ResolveEndpoints)
		if err != nil {
			return err
		}
		if err := m.checkColdRoutes(ctx, name, s, routes, driver, checked); err != nil {
			return err
		}
		if input.ResolveEndpoints {
			endpoints = checked
		}
	}
	driver.name = name
	m.checkedStart = checkedStart{driver: driver, endpoints: endpoints}
	return nil
}

func (m *Manager) restoreStartupEndpoints(routes *routePlan, name, namespace string) error {
	journal, err := m.owner.OpenHookJournal()
	if err != nil {
		return err
	}
	defer journal.Release()
	return routes.restoreLearned(journal, name, namespace)
}

func (m *Manager) checkColdRoutes(ctx context.Context, name string, s tunnelConfig, routes *routePlan, driver *restartDriver, checked map[string]vpn.CheckedEndpoint) error {
	paths := routeEndpoints{replacementRoutes: routes, futureInterface: name, listenPort: int(s.Device.ListenPort), userspace: driver.executable != nil}
	mark, err := routes.checkGateway(ctx, name, s, 0, nil)
	if err != nil {
		return err
	}
	paths.firewallMark = int(mark)
	for _, endpoint := range checked {
		paths.endpoints = append(paths.endpoints, endpoint.Address)
	}
	devicePaths := paths
	for _, ep := range routes.learned {
		paths.endpoints = append(paths.endpoints, netip.AddrPortFrom(ep.Addr().Unmap(), ep.Port()))
	}
	initial := s
	if len(routes.learned) > 0 && s.Hooks.PostUp != "" {
		// Address assignment precedes gateway setup. A remembered peer
		// can leave a pool unassigned until PostUp supplies a host route.
		addressPaths := paths
		addressPaths.firewallMark, addressPaths.replacementRoutes = 0, nil
		initial.addresses, _, err = s.initialAddresses(0, addressPaths)
		if err != nil {
			return err
		}
	}
	// The initial MTU uses the gateway mark and configured device peers.
	// The journal's routing-only hints never supply a device endpoint.
	if err := initial.checkColdMTU(name, devicePaths, routes); err != nil {
		return err
	}
	if s.Hooks.PostUp != "" {
		return nil
	}
	// The cold manager has never observed this kernel install a lower
	// broadcast. Leave that uncertain local route to the final startup check.
	paths.noLowerBroadcast = true
	return checkPoolRoutes(0, s.addresses, paths, false, hookRouteChanges{})
}

func (m *Manager) probeColdDriver(ctx context.Context, name string, driver *restartDriver, settings *vpn.AmneziaSettings) (err error) {
	if err := m.createDown(name, driver.kind, driver); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, m.Stop(name)) }()
	if settings == nil {
		return nil
	}
	device, err := vpn.OpenDevice(ctx, m, name)
	if err != nil {
		return err
	}
	defer device.Release()
	return device.ProbeAmnezia(*settings)
}

// PrepareRestart returns the exact addresses that passed preflight on the
// running link. A cold start resolves its own endpoints.
func (m *Manager) PrepareRestart(name string, families []string, s Startup) (map[string]vpn.CheckedEndpoint, error) {
	if tunnel, ok := m.tunnels[name]; ok {
		tunnel.prepared = nil
		m.tunnels[name] = tunnel
	}
	return m.check(name, false, families, s, true)
}

func (m *Manager) check(name string, filter bool, families []string, s Startup, prepare bool) (map[string]vpn.CheckedEndpoint, error) {
	link, err := m.Status(name)
	if err != nil {
		return nil, err
	}
	if link != nil && !link.Owned {
		return nil, fmt.Errorf("%s: %w", name, ErrForeignLink)
	}
	ctx, cancel := m.operationContext(m.lifetime(name))
	defer cancel()
	r := m.tunnels[name].record
	if filter {
		var filterID uint64
		if r != nil {
			filterID = r.FilterID
		}
		if err := firewall.Check(ctx, name, !s.DisableIPv6, filterID); err != nil {
			return nil, err
		}
	}
	if r != nil && s.RoutingTable != "" {
		return m.checkSavedRestart(ctx, r, families, s, prepare)
	}
	if err := m.checkReplyFamilies(ctx, families); err != nil {
		return nil, err
	}
	if r == nil || s.Device == nil {
		return nil, nil
	}
	return nil, m.checkDeviceSave(r, s)
}

func (m *Manager) checkReplyFamilies(ctx context.Context, families []string) error {
	for _, family := range families {
		if err := firewall.CheckReply(ctx, m.cleanupContext, family); err != nil {
			return fmt.Errorf("%w: %w", ErrRoutedReply, err)
		}
	}
	return nil
}

// Down hooks and replacement PreUp can restore the match before the first
// filter installation. PostUp runs after that installation.
func (m *Manager) recheckReplyFamilies(ctx context.Context, s *tunnelConfig, downHookRemaining bool) error {
	if downHookRemaining || s.Hooks.PreUp != "" {
		return nil
	}
	return m.checkReplyFamilies(ctx, s.replyFamilies)
}

// An automatic restart installs the current filter. An explicit restart can
// also check masked sites and future client addresses supplied by the caller.
func (s tunnelConfig) activeReplyFamilies() []string {
	if !*s.Firewall.Enabled {
		return nil
	}
	var families []string
	for _, client := range s.Firewall.Clients {
		for _, site := range client.SitePrefixes {
			family, source := "IPv4", client.IPv4Address
			if site.Addr().Is6() {
				family, source = "IPv6", client.IPv6Address
			}
			if site != iputil.HostPrefix(source, site.Addr().Is6()) && !slices.Contains(families, family) {
				families = append(families, family)
			}
		}
	}
	return families
}

func (m *Manager) checkDeviceSave(r *state.HookRecord, input Startup) error {
	s := tunnelConfig{Startup: input}
	if err := m.checkAmnezia(m.sessionContext, r.Name, s.Device.Amnezia); err != nil {
		return err
	}
	// A save keeps the running port and address families until restart.
	s.Device = &vpn.DeviceSettings{Amnezia: s.Device.Amnezia, ListenPort: m.configured[r.Name].port}
	s.DisableIPv6 = r.Env.DisableIPv6
	s.addresses = m.configured[r.Name].addresses
	if s.Clients != nil {
		s.peers = make([]vpn.Peer, len(s.Clients))
		for i, client := range s.Clients {
			s.peers[i] = vpn.Peer{PublicKey: client.PublicKey, Endpoint: client.ServerEndpoint}
		}
	}
	ctx, cancel := m.operationContext(m.lifetime(r.Name))
	defer cancel()
	return m.checkLiveEndpoints(ctx, r.Name, s)
}

func (m *Manager) checkSavedRestart(ctx context.Context, r *state.HookRecord, families []string, input Startup, prepare bool) (map[string]vpn.CheckedEndpoint, error) {
	name := r.Name
	saved, err := input.parseConfig()
	if err != nil {
		return nil, err
	}
	running, err := m.prepareUpdate(name, saved)
	if err != nil {
		return nil, err
	}
	if err := m.checkReplyFamilies(ctx, families); err != nil {
		return nil, m.rejectSettings(name, running, err)
	}
	plan, err := running.routePlan()
	if err != nil {
		return nil, m.rejectSettings(name, running, err)
	}
	// Explicit restart uses the saved port, addresses and hook expansion.
	if input.ReplacementClients != nil {
		input.Clients = input.ReplacementClients
		saved, err = input.parseConfig()
		if err != nil {
			return nil, m.rejectSettings(name, running, err)
		}
	}
	next, err := saved.forGeneration(name, configuredTunnel{}, nil)
	if err != nil {
		return nil, m.rejectSettings(name, running, err)
	}
	if err := vpn.ValidatePeers(next.peers); err != nil {
		return nil, m.rejectSettings(name, running, err)
	}
	nextPlan, err := next.routePlan()
	if err != nil {
		return nil, m.rejectSettings(name, running, err)
	}
	if err := m.checkRestart(r, &next, nextPlan); err != nil {
		if _, conflict := errors.AsType[policy.AllocationError](err); !conflict && !errors.Is(err, ErrRouteConflict) {
			return nil, m.rejectSettings(name, running, err)
		}
		// A routing conflict still permits live updates on the serving link.
		serving, deviceRestart, routeErr, applyErr := m.applyLive(r, running, plan)
		if applyErr != nil {
			applyErr = m.reconcileRejectedUpdate(name, running, applyErr)
		}
		return nil, errors.Join(err, applyErr, routeErr, m.exportLiveUpdate(name, running, serving, deviceRestart || applyErr != nil || routeErr != nil))
	}
	if !prepare {
		return nil, nil
	}
	if err := m.rememberLearned(r, nextPlan.learned); err != nil {
		return nil, m.rejectSettings(name, running, err)
	}
	checked := make(map[string]vpn.CheckedEndpoint)
	for _, peer := range next.peers {
		key, err := wgtypes.ParseKey(peer.PublicKey)
		if err != nil {
			return nil, err
		}
		if endpoint, ok := peer.CheckedEndpoint(); ok {
			checked[key.String()] = endpoint
		} else if addr, ok := nextPlan.learned[key]; ok {
			checked[key.String()] = vpn.CheckedEndpoint{Address: addr}
		}
	}
	tunnel := m.tunnels[name]
	next.replyFamilies = slices.Clone(families)
	tunnel.prepared = &preparedRestart{running: running, next: next, learned: nextPlan.learned}
	m.tunnels[name] = tunnel
	return checked, nil
}

// A running device exposes the backend capabilities for a save or restart.
func (m *Manager) checkAmnezia(ctx context.Context, name string, s *vpn.AmneziaSettings) error {
	if s == nil {
		return nil
	}
	d, err := vpn.OpenDevice(ctx, m, name)
	if err != nil {
		return err
	}
	defer d.Release()
	return d.CheckSavedAmnezia(*s)
}

func (s tunnelConfig) hasRestartHooks(r *state.HookRecord) bool {
	return r.HasDownHooks() || s.Hooks.PreUp != "" || s.Hooks.PostUp != ""
}

// checkNewLinkIPv6 verifies that a fresh interface can accept its IPv6
// gateway. PreUp runs on that interface before address assignment and can
// enable IPv6 even when the namespace disables it by default.
func (s tunnelConfig) checkNewLinkIPv6() error {
	if s.DisableIPv6 || s.Hooks.PreUp != "" {
		return nil
	}
	return checkIPv6Default()
}

func (s tunnelConfig) checkHookCommands(r *state.HookRecord) error {
	for _, command := range []string{s.Hooks.PreUp, s.Hooks.PostUp, s.Hooks.PreDown, s.Hooks.PostDown} {
		if err := hooks.ValidateCommand(command); err != nil {
			return err
		}
	}
	if s.hasRestartHooks(r) {
		if _, err := exec.LookPath("bash"); err != nil {
			return fmt.Errorf("check hook interpreter: %w", err)
		}
	}
	return nil
}

func (s tunnelConfig) checkStartFirewall(ctx context.Context, name string, filterID uint64) error {
	if !*s.Firewall.Enabled {
		return nil
	}
	if err := firewall.Check(ctx, name, !s.DisableIPv6, filterID); err != nil {
		return err
	}
	if s.Hooks.PostUp != "" {
		return firewall.CheckPostUpGuard(ctx, !s.DisableIPv6)
	}
	return nil
}

// A remaining PostDown can repair replacement-only requirements. It must still
// be possible to withdraw the serving filter and run that hook after deletion.
func (m *Manager) checkAfterDown(ctx context.Context, name string, s tunnelConfig, r *state.HookRecord) error {
	if err := s.checkHookCommands(r); err != nil {
		return err
	}
	if r != nil && r.PostDown != "" {
		if r.Filtering {
			if err := firewall.Check(ctx, name, !r.Env.DisableIPv6, r.FilterID); err != nil {
				return err
			}
		}
	} else {
		if err := s.driver.checkAfterDown(s.Device.Amnezia); err != nil {
			return err
		}
		if err := s.checkFilterTransition(ctx, name, r); err != nil {
			return err
		}
		if err := m.recheckReplyFamilies(ctx, &s, false); err != nil {
			return err
		}
	}
	return s.checkFilterRules(ctx, name, r)
}

func (s tunnelConfig) checkFilterTransition(ctx context.Context, name string, r *state.HookRecord) error {
	var filterID uint64
	if r != nil {
		filterID = r.FilterID
		if r.Filtering && (!*s.Firewall.Enabled || !r.Env.DisableIPv6 && s.DisableIPv6) {
			// Withdrawing the old filter can require more families than startup.
			if err := firewall.Check(ctx, name, !r.Env.DisableIPv6, filterID); err != nil {
				return err
			}
		}
	}
	return s.checkStartFirewall(ctx, name, filterID)
}

func (s tunnelConfig) checkFilterRules(ctx context.Context, name string, r *state.HookRecord) error {
	if r != nil && r.Filtering && r.PreDown == "" {
		// PostDown runs after the old chains have been deleted. Only PreDown
		// can still detach an operator rule that references one of them.
		if err := firewall.CheckRemoval(ctx, name, !r.Env.DisableIPv6, r.FilterID); err != nil {
			return err
		}
	}
	replacement := !r.HasDownHooks() && *s.Firewall.Enabled
	// A filtered serving generation needs its own guards before PreDown.
	// The replacement probe covers them too when it checks the same families.
	if r != nil && r.Phase == state.HookReady && r.Filtering && (!replacement || !r.Env.DisableIPv6 && s.DisableIPv6) {
		if err := firewall.CheckRules(ctx, name, !r.Env.DisableIPv6, nil); err != nil {
			return err
		}
	}
	if !replacement {
		return nil
	}
	policy := s.Firewall
	if s.Hooks.PreUp != "" {
		// Startup installs guards before PreUp. The hook can supply the
		// extensions required by its client rules afterwards.
		policy = nil
	}
	return firewall.CheckRules(ctx, name, !s.DisableIPv6, policy)
}

func (m *Manager) checkRestart(r *state.HookRecord, s *tunnelConfig, routes *routePlan) error {
	if r.PreDown == "" {
		if err := m.checkSocketCleanup(r.Name, r.Owner); err != nil {
			return err
		}
	}
	// A down hook may release a mount or restore the public export path.
	// Startup must replace that entry before it can run either up hook.
	if !r.HasDownHooks() {
		if err := m.owner.CheckConfigTarget(r.Name); err != nil {
			return err
		}
		if err := s.checkNewLinkIPv6(); err != nil {
			return err
		}
		if err := m.restoreStartupEndpoints(routes, r.Name, r.Namespace); err != nil {
			return err
		}
	}
	if err := s.checkHookCommands(r); err != nil {
		return err
	}
	ctx, cancel := m.operationContext(m.lifetime(r.Name))
	defer cancel()
	if err := m.recheckReplyFamilies(ctx, s, r.HasDownHooks()); err != nil {
		return err
	}
	if err := s.checkFilterTransition(ctx, r.Name, r); err != nil {
		return err
	}
	if err := s.checkFilterRules(ctx, r.Name, r); err != nil {
		return err
	}
	driver, err := m.checkReplacementDriver(ctx, r, s.Device.Amnezia)
	if err != nil {
		return err
	}
	s.driver = driver
	if !r.HasDownHooks() {
		if err := m.checkSocketPublication(r, driver, true); err != nil {
			return err
		}
	}
	live, err := m.recoveredStats(m.sessionContext, r)
	if err != nil {
		return err
	}
	// Prefer a device observation, then the selected journal snapshot, then
	// the last observation retained by the running manager.
	inheritEndpoints(live, routes.learned)
	inheritEndpoints(live, m.active[r.Name].learned)
	if err := checkReplacementPort(r.Name, s.Device.ListenPort, live.ListenPort); err != nil {
		return err
	}
	paths, err := m.restartPaths(ctx, r, *s, routes, true)
	if err != nil {
		return err
	}
	if err := routes.checkLearnedRoutes(r, *s, paths, live.Peers, m.active[r.Name].hookRoutes); err != nil {
		return err
	}
	return m.checkRestartEndpoints(r, *s, paths)
}

func (m *Manager) restartPaths(ctx context.Context, r *state.HookRecord, s tunnelConfig, routes *routePlan, checkNextGateway bool) (routeEndpoints, error) {
	var mark uint32
	if base := m.configured[r.Name]; base.preUpMark != 0 && r.Env.MTU == s.MTU && r.Env.Table == s.RoutingTable &&
		r.Env.DisableIPv6 == s.DisableIPv6 && base.preUpFile == s.preUpFile() {
		mark = base.preUpMark
	}
	next := routes
	if !checkNextGateway {
		next = nil
	}
	mark, err := next.checkGateway(ctx, r.Name, s, mark, r)
	return routeEndpoints{
		replacementRoutes: routes, departingGateway: r.Gateway, noLowerBroadcast: m.active[r.Name].noLowerBroadcast,
		listenPort: int(s.Device.ListenPort), firewallMark: int(mark), userspace: s.driver.executable != nil,
	}, err
}

// A remaining PostDown or PreUp can establish the replacement gateway's
// prerequisites. Even then, cleanup needs the old gateway's recorded rules.
func (p *routePlan) checkGateway(ctx context.Context, name string, s tunnelConfig, mark uint32, r *state.HookRecord) (uint32, error) {
	var next policy.Families
	if p != nil {
		next = p.defaults.automatic()
	}
	var old *policy.Gateway
	var removingIndex int
	if r != nil {
		old, removingIndex = r.Gateway, r.Index
	}
	// PreDown can restore a cleanup prerequisite. PostDown runs after removal.
	if old != nil && r.PreDown == "" {
		if err := old.GatewayFilter.CheckRemoval(ctx, name); err != nil {
			return 0, err
		}
	}
	if next != (policy.Families{}) {
		gateway, _, err := next.Prepare(mark, s.DisableIPv6, old, removingIndex)
		if err != nil {
			return 0, err
		}
		if !r.HasDownHooks() && s.Hooks.PreUp == "" {
			if err := firewall.CheckGatewayTables(ctx, next.IPv4, next.IPv6); err != nil {
				return 0, err
			}
			if err := gateway.CheckFirewall(ctx, name, s.Device.ListenPort, s.addresses); err != nil {
				return 0, err
			}
		}
		return gateway.Mark, nil
	}
	if p != nil && !p.table.automatic {
		return mark, p.checkNumericDefaults(removingIndex)
	}
	return mark, nil
}

func checkReplacementPort(name string, port uint16, servingPort int) error {
	if int(port) == servingPort {
		return nil
	}
	return CheckListenPort(name, port)
}

// CheckListenPort probes a port that no serving generation needs to retain.
func CheckListenPort(name string, port uint16) error {
	// WireGuard binds both available outer families even on IPv4-only tunnels.
	// Startup binds again after the old generation releases its sockets.
	for _, family := range []string{"udp4", "udp6"} {
		conn, err := net.ListenUDP(family, &net.UDPAddr{Port: int(port)})
		if errors.Is(err, syscall.EAFNOSUPPORT) {
			continue
		}
		if err != nil {
			return fmt.Errorf("check listen port for %s: %w", name, err)
		}
		if err := conn.Close(); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) rememberLearned(record *state.HookRecord, peers map[wgtypes.Key]netip.AddrPort) error {
	j, err := m.owner.OpenHookJournal()
	if err != nil {
		return err
	}
	defer j.Release()
	if err := saveLearned(j, record, peers); err != nil {
		return err
	}
	// A prepared replacement can be abandoned before the serving link stops.
	// Its next live save must compare against what preflight actually wrote.
	link := m.active[record.Name]
	link.savedLearned = peers
	m.active[record.Name] = link
	return nil
}

func saveLearned(j *state.HookJournal, record *state.HookRecord, peers map[wgtypes.Key]netip.AddrPort) error {
	learned := state.LearnedEndpoints{Namespace: record.Namespace, Peers: make(map[string]netip.AddrPort, len(peers))}
	for key, addr := range peers {
		learned.Peers[key.String()] = addr
	}
	return j.SaveLearned(record.Name, learned)
}
