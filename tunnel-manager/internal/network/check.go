package network

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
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

// CheckStart checks a cold renumber or routed replies after recovery. PreUp can
// establish DNS and routes, but startup needs a link and export before PreUp.
func (m *Manager) CheckStart(name, kind string, families []string, input Startup) error {
	m.generation(name).replacement.clear()
	s, err := input.startConfig(name)
	if err != nil {
		return err
	}
	routes, err := s.routePlan()
	if err != nil {
		return err
	}
	s.replyFamilies = slices.Clone(families)
	plan := startPlan{next: s, routes: routes, addressPlan: input.AddressPlan}
	ctx, cancel := m.operationContext(m.lifetime(name))
	defer cancel()
	check := admission{m: m, ctx: ctx, name: name, kind: kind, phase: coldStart, startPlan: &plan, resolve: input.ResolveEndpoints}
	if err := check.validate(); err != nil {
		return err
	}
	m.generation(name).replacement.stage(&preparedRestart{Ticket: rand.Text(), startPlan: plan})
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

func (a *admission) checkColdRoutes(checked map[string]vpn.CheckedEndpoint, mark uint32) error {
	name, s, routes := a.name, a.next, a.routes
	paths := routeEndpoints{
		replacementRoutes: routes, futureInterface: name, userspace: s.driver.executable != nil,
		listenPort: int(s.Device.ListenPort), firewallMark: int(mark),
	}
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
		var err error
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

// PrepareRestart pins a proposal on the current generation. Its ticket
// becomes valid only after Recover finishes teardown and all hook checks.
func (m *Manager) PrepareRestart(name string, families []string, s Startup) (*preparedRestart, error) {
	m.generation(name).replacement.clear()
	return m.check(name, false, families, s, true)
}

func (m *Manager) check(name string, filter bool, families []string, s Startup, prepare bool) (*preparedRestart, error) {
	link, err := m.Status(name)
	if err != nil {
		return nil, err
	}
	if link != nil && !link.Owned {
		return nil, fmt.Errorf("%s: %w", name, ErrForeignLink)
	}
	ctx, cancel := m.operationContext(m.lifetime(name))
	defer cancel()
	r := m.generation(name).runtime.record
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

// A fail-closed rebuild installs the current filter. An explicit restart can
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
	s := tunnelConfig{desiredConfig: input.desired()}
	if err := m.checkAmnezia(m.sessionContext, r.Name, s.Device.Amnezia); err != nil {
		return err
	}
	// A save keeps the running port and address families until restart.
	s.Device = &vpn.DeviceSettings{Amnezia: s.Device.Amnezia, ListenPort: m.generation(r.Name).base.port}
	s.DisableIPv6 = r.Env.DisableIPv6
	s.addresses = m.generation(r.Name).base.addresses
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

func (m *Manager) checkSavedRestart(ctx context.Context, r *state.HookRecord, families []string, input Startup, prepare bool) (*preparedRestart, error) {
	name := r.Name
	saved, err := input.parseConfig()
	if err != nil {
		return nil, err
	}
	running, err := m.prepareUpdate(name, saved)
	if err != nil {
		return nil, err
	}
	// A standalone check asks whether the host supports a save now.
	// Only a prepared replacement can run hooks before installing policy.
	if !prepare {
		if err := m.checkReplyFamilies(ctx, families); err != nil {
			return nil, m.rejectSettings(name, running, err)
		}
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
	// Masked sites can become active after expiry. Use the families the
	// caller computed against the proposed addresses throughout admission.
	if prepare {
		next.replyFamilies = slices.Clone(families)
	}
	candidate := startPlan{next: next, routes: nextPlan, addressPlan: input.AddressPlan}
	if err := m.checkRestart(r, &candidate, prepare); err != nil {
		if _, conflict := errors.AsType[policy.AllocationError](err); !conflict && !errors.Is(err, ErrRouteConflict) {
			return nil, m.rejectSettings(name, running, err)
		}
		return nil, m.reconcileLive(r, liveUpdate{config: running, routes: plan}, err)
	}
	if !prepare {
		return nil, nil
	}
	if err := m.rememberLearned(r, nextPlan.learned); err != nil {
		return nil, m.rejectSettings(name, running, err)
	}
	proposal := &preparedRestart{Ticket: rand.Text(), running: running, startPlan: candidate}
	m.generation(name).replacement.prepare(proposal)
	return proposal, nil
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

// A pending hook may release a priority, a numeric default or a firewall
// extension. Warm path checks still need the proposed socket mark.
func (a *admission) gatewayMark() (uint32, error) {
	s, r, routes := a.next, a.old, a.routes
	var old *policy.Gateway
	var removingIndex int
	var mark uint32
	if r != nil {
		old, removingIndex = r.Gateway, r.Index
		if base := a.m.generation(r.Name).base; base.preUpMark != 0 && r.Env.MTU == s.MTU && r.Env.Table == s.RoutingTable &&
			r.Env.DisableIPv6 == s.DisableIPv6 && base.preUpFile == s.preUpFile() {
			mark = base.preUpMark
		}
	}
	next := routes.defaults.automatic()
	if next == (policy.Families{}) {
		if (a.checkOnly || a.needs.configure) && !routes.table.automatic {
			return mark, routes.checkNumericDefaults(removingIndex)
		}
		return mark, nil
	}
	if !a.checkOnly && !a.needs.configure {
		if a.phase != beforeDown {
			return mark, nil
		}
		// With no families to install, Prepare selects the socket mark
		// against host policy without claiming priorities or a sysctl.
		next = policy.Families{}
	}
	gateway, _, err := next.Prepare(mark, s.DisableIPv6, old, removingIndex)
	if err != nil {
		return 0, err
	}
	if a.needs.configure {
		if err := firewall.CheckGatewayTables(a.ctx, next.IPv4, next.IPv6); err != nil {
			return 0, err
		}
		if err := gateway.CheckFirewall(a.ctx, a.name, s.Device.ListenPort, s.addresses); err != nil {
			return 0, err
		}
	}
	return gateway.Mark, nil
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
	m.generation(record.Name).link.savedLearned = maps.Clone(peers)
	return nil
}

func saveLearned(j *state.HookJournal, record *state.HookRecord, peers map[wgtypes.Key]netip.AddrPort) error {
	learned := state.LearnedEndpoints{Namespace: record.Namespace, Peers: make(map[string]netip.AddrPort, len(peers))}
	for key, addr := range peers {
		learned.Peers[key.String()] = addr
	}
	return j.SaveLearned(record.Name, learned)
}
