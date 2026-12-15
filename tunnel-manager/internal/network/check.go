package network

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os/exec"
	"slices"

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
	if err := m.admitColdStart(name, kind, &plan, input.ResolveEndpoints); err != nil {
		return err
	}
	m.generation(name).replacement.stage(&preparedRestart{Ticket: rand.Text(), startPlan: plan})
	return nil
}

// Restoration needs the same first-consumer checks as a cold replacement.
// Only CheckStart may stage a proposal and issue its ticket.
func (m *Manager) admitColdStart(name, kind string, plan *startPlan, resolve bool) error {
	ctx, cancel := m.operationContext(m.lifetime(name))
	defer cancel()
	check := admission{m: m, ctx: ctx, name: name, kind: kind, phase: coldStart, startPlan: plan, resolve: resolve}
	return check.validate()
}

func (m *Manager) restoreStartupEndpoints(routes *routePlan, name, namespace string) error {
	journal, err := m.owner.OpenHookJournal()
	if err != nil {
		return err
	}
	defer journal.Release()
	return routes.restoreLearned(journal, name, namespace)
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
		return firewall.CheckPostUpGuard(ctx, name, !s.DisableIPv6, filterID)
	}
	return nil
}

// A pending hook may release a priority, a numeric default or a firewall
// extension. Warm path checks still need the proposed socket mark.
func (a *admission) gateway() error {
	s, r, routes := a.next, a.old, a.routes
	var old *policy.Gateway
	var removingIndex int
	if r != nil {
		old, removingIndex = r.Gateway, r.Index
		if base := a.m.generation(r.Name).base; base.preUpMark != 0 && r.Env.MTU == s.MTU && r.Env.Table == s.RoutingTable &&
			r.Env.DisableIPv6 == s.DisableIPv6 && base.preUpFile == s.preUpFile() {
			a.mark = base.preUpMark
		}
	}
	next := routes.defaults.automatic()
	if next == (policy.Families{}) {
		if (a.checkOnly || a.due(throughPreUp)) && !routes.table.automatic {
			return proposalBlocker(routes.checkNumericDefaults(removingIndex))
		}
		return nil
	}
	if !a.checkOnly && !a.due(throughPreUp) {
		if a.phase != beforeDown {
			return nil
		}
		// With no families to install, Prepare selects the socket mark
		// against host policy without claiming priorities or a sysctl.
		next = policy.Families{}
	}
	gateway, _, err := next.Prepare(a.mark, s.DisableIPv6, old, removingIndex)
	if err != nil {
		return proposalBlocker(err)
	}
	a.mark = gateway.Mark
	if !a.due(throughPreUp) {
		return nil
	}
	if err := firewall.CheckGatewayTables(a.ctx, next.IPv4, next.IPv6); err != nil {
		return proposalBlocker(err)
	}
	return proposalBlocker(gateway.CheckFirewall(a.ctx, a.name, s.Device.ListenPort, s.addresses))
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
