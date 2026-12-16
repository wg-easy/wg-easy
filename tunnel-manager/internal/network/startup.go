package network

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"syscall"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func (m *Manager) lifetime(name string) context.Context {
	if p := m.generation(name).runtime.daemon; p != nil {
		return p.Lifetime()
	}
	return context.Background()
}

func (s tunnelConfig) routePlan() (*routePlan, error) {
	table, err := parseRoutingTable(s.RoutingTable)
	var routes *routePlan
	if err == nil {
		routes, err = s.desiredRoutes(table, nil, nil)
	}
	if err != nil {
		return nil, err
	}
	if s.DisableIPv6 && routes.defaults.automatic().IPv6 {
		return nil, errors.New("IPv6 automatic default requested with IPv6 disabled")
	}
	return routes, nil
}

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

func (m *Manager) StartTunnel(name, kind string, input Startup) (link *Status, err error) {
	defer m.begin(name, start, input.Clients).finish(&err)
	m.generation(name).replacement.clear()
	if input.AddressPlan != "" {
		return nil, errors.New("an address plan requires a prepared startup ticket")
	}
	s, err := input.startConfig(name)
	if err != nil {
		return nil, err
	}
	routes, err := s.routePlan()
	if err != nil {
		return nil, err
	}
	return m.executeStart(name, kind, startPlan{next: s, routes: routes})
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

// A startup owns all transient resources between create and publication.
// The journal owns recovery across process death. It is released before
// cleanup reopens it, including on an error after a hook has run.
type startup struct {
	startPlan
	m               *Manager
	name, kind      string
	ctx             context.Context
	cancel          context.CancelFunc
	journal         *state.HookJournal
	record          *state.HookRecord
	configDir       string
	preUpMark       uint32
	deferred        []netip.Prefix
	finishBroadcast func()
	pendingRoutes   error
	autoMTU         *mtuInputs
	mtuBeforeHook   int
	afterPostUp     []func(*startup, *vpn.DeviceStats) error
	link            *Status
}

func (m *Manager) executeStart(name, kind string, plan startPlan) (*Status, error) {
	x := startup{m: m, name: name, kind: kind, startPlan: plan}
	return x.execute(lifecycleSteps())
}

func (x *startup) execute(steps []lifecycleStep) (_ *Status, err error) {
	defer func() {
		if x.finishBroadcast != nil {
			x.finishBroadcast()
		}
		if x.journal != nil {
			x.journal.Release()
		}
		if x.cancel != nil {
			x.cancel()
			if err != nil {
				err = errors.Join(err, x.m.Stop(x.name))
			}
		}
	}()
	for _, step := range steps {
		if step.up == nil {
			continue
		}
		if err := step.up(x); err != nil {
			return nil, err
		}
		for _, req := range step.requires {
			if !req.backend.matches(x.next.driver, x.m, x.name) {
				continue
			}
			if req.afterPostUp != nil && x.next.Hooks.PostUp != "" {
				x.afterPostUp = append(x.afterPostUp, req.afterPostUp)
			}
			if req.verify != nil {
				if err := req.verify(x); err != nil {
					return nil, fmt.Errorf("%s: %w", step.name, err)
				}
			}
		}
	}
	return x.link, nil
}

func (x *startup) create() error {
	if err := vpn.ValidatePeers(x.next.peers); err != nil {
		return err
	}
	if err := x.m.createDown(x.name, x.kind, x.next.driver); err != nil {
		return err
	}
	x.ctx, x.cancel = x.m.operationContext(x.m.lifetime(x.name))
	var err error
	x.journal, err = x.m.owner.OpenHookJournal()
	return err
}

func (x *startup) export() error {
	var err error
	x.configDir, err = x.m.writeStartupConfig(x.journal, x.name, x.next)
	return err
}

func (x *startup) restoreEndpoints() error {
	m, name, s := x.m, x.name, x.next
	namespace, err := networkNamespace()
	if err != nil {
		return err
	}
	if err := x.routes.restoreLearned(x.journal, name, namespace); err != nil {
		return err
	}
	m.generation(name).link.learned = x.routes.learned
	record := &state.HookRecord{
		Name:      name,
		Index:     m.generation(name).link.index,
		LinkGroup: m.generation(name).link.group,
		Namespace: namespace,
		Env: hooks.Environment{
			Table:       s.RoutingTable,
			MTU:         s.MTU,
			Amnezia:     x.kind == vpn.AmneziaWG,
			DisableIPv6: s.DisableIPv6,
		},
		Filtering: *s.Firewall.Enabled,
		PreDown:   s.Hooks.PreDown,
		PostDown:  s.Hooks.PostDown,
	}

	if record.Filtering {
		record.FilterID = rand.Uint64() | 1
	}

	x.record = record
	return nil
}

func (x *startup) preUp() error {
	s := x.next
	if err := s.checkStartFirewall(x.ctx, x.name, x.record.FilterID); err != nil {
		return err
	}
	if err := x.journal.Save(x.record, state.HookStarting); err != nil {
		return err
	}
	if x.record.Filtering || x.routes.defaults.automatic() != (policy.Families{}) || s.Hooks != (hooks.Commands{}) {
		// The previous manager cannot recover host rules if this link disappears.
		if err := x.journal.MarkLegacyHook(x.record); err != nil {
			return err
		}
	}

	var err error
	x.preUpMark, err = x.m.runPreUp(x.ctx, x.journal, x.record, s.Hooks.PreUp, x.configDir)
	return err
}

func (x *startup) configure() error {
	restart, err := vpn.ApplySaved(x.ctx, x.m, x.name, *x.next.Device, x.next.peers, nil, nil)
	if err != nil {
		return x.bindError(err)
	}
	if restart {
		return errors.New("PreUp set AmneziaWG parameters that require a fresh interface to reset")
	}
	return nil
}

// A probe reserves no socket. Userspace can bind when the device is
// configured, while the kernel binds when the link is brought up.
func (x *startup) bindError(err error) error {
	if errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("bind UDP listen port %d for %s: %w", x.next.Device.ListenPort, x.name, err)
	}
	return err
}

// Only the new link, after PreUp, tells us which addresses Linux accepts.
// A learned peer may also defer a pool until PostUp supplies a host route.
func (x *startup) addresses() error {
	m, name, s := x.m, x.name, x.next
	addresses := s.addresses
	link := m.generation(name).link
	if len(link.learned) > 0 {
		device, err := m.routingStats(x.ctx, name)
		if err != nil {
			return err
		}
		addresses, x.deferred, err = s.initialAddresses(link.index, m.deviceEndpoints(name, device))
		if err != nil {
			return err
		}
	}
	// Linux may install the broadcast route only when the link comes up.
	// Keep observing across raise, closing on either operation's failure.
	x.finishBroadcast = m.observePoolBroadcast(name, addresses)
	return m.EnsureAddresses(name, addresses)
}

func (x *startup) raise() error {
	err := x.m.raise(x.name)
	x.finishBroadcast()
	x.finishBroadcast = nil
	return x.bindError(err)
}

func (x *startup) installRoutes() error {
	routes, s := x.routes, x.next
	beforePostUp := *routes
	if s.Hooks.PostUp != "" {
		// An existing tunnel route can carry traffic while PostUp installs a
		// more specific route. Reconcile all explicit sites after the hook.
		beforePostUp.explicitSites = nil
	}
	var err error
	x.pendingRoutes, err = x.m.startRoutes(x.ctx, &beforePostUp, x.record, x.journal, x.deferred)
	if err != nil {
		return err
	}
	// Endpoint MTU detection uses the routes and socket mark installed above.
	x.autoMTU, err = x.m.configureMTU(x.name, s.MTU, s.DisableIPv6, nil)
	return err
}

func (x *startup) postUp() error {
	s := x.next
	if x.record.Filtering {
		// PreUp can change the available extensions. The generated policy
		// alone cannot verify sites masked until another peer expires.
		if err := x.m.checkReplyFamilies(x.ctx, s.replyFamilies); err != nil {
			return err
		}
		apply := firewall.Apply
		if s.Hooks.PostUp != "" {
			// A hook can prepend ACCEPT rules ahead of INPUT and FORWARD.
			// Keep an earlier drop until its changes have been reconciled.
			err := firewall.InstallPostUpGuard(x.ctx, x.name, !s.DisableIPv6, x.record.FilterID, func() error {
				x.record.PostUpGuard = true
				return x.journal.Save(x.record, x.record.Phase)
			})
			if err != nil {
				return err
			}
			apply = firewall.ApplyGuarded
		}
		if err := apply(x.ctx, x.name, !s.DisableIPv6, x.record.FilterID, s.Firewall); err != nil {
			return err
		}
	}

	var err error
	x.mtuBeforeHook, err = x.m.runPostUp(x.journal, x.record, s.Hooks.PostUp, x.configDir)
	return err
}

func (x *startup) verify() error {
	s := x.next
	var err error
	if s.Hooks.PostUp != "" {
		if err := x.m.checkPostUpSources(x.ctx, x.record, s); err != nil {
			return err
		}
	}
	if len(s.peers) > 0 || s.Hooks.PostUp != "" {
		device, err := x.m.routingStats(x.m.sessionContext, x.name)
		if err != nil {
			return err
		}
		// Verify the same observation that will drive pool and route writes.
		for _, check := range x.afterPostUp {
			if err := check(x, device); err != nil {
				return err
			}
		}
		paths := x.m.deviceEndpoints(x.name, device)
		hints := x.routes.durableHints(device.Peers)
		// Record this observation even when a pool conflict rolls back startup.
		if len(hints) > 0 {
			if err := saveLearned(x.journal, x.record, hints); err != nil {
				return err
			}
		}
		if len(x.deferred) > 0 {
			if err := checkPoolRoutes(x.record.Index, x.deferred, paths, false, hookRouteChanges{}); err != nil {
				return err
			}
			if err := x.m.EnsureAddresses(x.name, x.deferred); err != nil {
				return err
			}
		}
		siteErr, err := x.m.syncRoutePlanWithStats(x.name, x.routes, x.record.Gateway, device)
		if err != nil {
			return err
		}
		x.pendingRoutes = siteErr
		if err := paths.checkStartedPools(x.record.Index, s.addresses); err != nil {
			return err
		}
	}
	if s.Hooks.PostUp != "" {
		if x.mtuBeforeHook != 0 {
			x.autoMTU, err = x.m.refreshPostUpMTU(x.name, s.DisableIPv6, x.mtuBeforeHook)
			// A route conflict can be retried on a serving link. An unusable
			// transport path must fail activation before address publication.
			if err != nil {
				return err
			}
		}
		if x.record.Filtering {
			if err := firewall.Apply(x.ctx, x.name, !s.DisableIPv6, x.record.FilterID, s.Firewall); err != nil {
				return err
			}
		}
	}

	return nil
}

func (x *startup) publish() error {
	s := x.next
	g := x.m.generation(x.name)
	g.runtime.record = x.record
	link, err := x.m.activeLink(x.name)
	if err != nil {
		return err
	}
	link.PendingRoutes = x.pendingRoutes
	base := configuredTunnel{
		kind:      x.kind,
		network:   s.Network,
		addresses: s.addresses,
		table:     x.routes.table,
		port:      s.Device.ListenPort,
		amnezia:   s.Device.Amnezia,
		mtu:       s.MTU,
		autoMTU:   x.autoMTU,
		defaults:  x.routes.defaults,
		preUpMark: x.preUpMark,
		postUp:    s.Hooks.PostUp,
	}
	if s.Hooks.PreUp != "" {
		base.preUpFile = s.preUpFile()
	}
	if err := saveLearned(x.journal, x.record, g.link.savedLearned); err != nil {
		return err
	}
	if err := releasePostUpGuard(x.ctx, x.journal, x.record); err != nil {
		return err
	}
	// Verify every start, including restoration. Only a renumber needs
	// a durable checkpoint for publication after a lost reply.
	if err := x.confirmActivation(); err != nil {
		return err
	}
	link.AddressPlan = x.record.AddressPlan
	g.base = base
	g.runtime.pendingRoutes = x.pendingRoutes != nil
	x.m.setReady(x.name, true)
	x.link = link
	return nil
}

// A peer may have roamed during PreDown. Let PostUp establish an uplink
// exception before bringing up a conflicting pool.
func (s tunnelConfig) initialAddresses(index int, paths routeEndpoints) (addresses, deferred []netip.Prefix, err error) {
	// All pools may have to wait for PostUp. An empty address batch still
	// verifies the link before it is raised.
	addresses = make([]netip.Prefix, 0, len(s.addresses))
	for _, address := range s.addresses {
		err := checkPoolRoutes(index, []netip.Prefix{address}, paths, false, hookRouteChanges{})
		switch {
		case errors.Is(err, ErrRouteConflict):
			deferred = append(deferred, address)
		case err != nil:
			return nil, nil, err
		default:
			addresses = append(addresses, address)
		}
	}
	return addresses, deferred, nil
}

func (m *Manager) guardStartingLink(ctx context.Context, record *state.HookRecord) error {
	if _, err := m.activeLink(record.Name); err != nil {
		return err
	}
	return firewall.Guard(ctx, record.Name, !record.Env.DisableIPv6)
}

func (m *Manager) runPreUp(ctx context.Context, journal *state.HookJournal, record *state.HookRecord, command, configDir string) (uint32, error) {
	if record.Filtering {
		if err := m.guardStartingLink(ctx, record); err != nil {
			return 0, err
		}
	}
	if command == "" {
		return 0, nil
	}
	if err := m.journalHook(ctx, journal, record, state.HookPreUp, command, configDir); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if record.Filtering {
		if err := m.guardStartingLink(ctx, record); err != nil {
			return 0, err
		}
	}
	// Restart preflight can reuse the mark supplied by an identical PreUp.
	stats, err := m.deviceStats(record.Name)
	if err != nil {
		return 0, err
	}
	return uint32(stats.FirewallMark), nil
}

// Capture the automatic MTU before the hook so a deliberate override survives.
// A successful PostUp arms the down hooks before the route and firewall checks.
func (m *Manager) runPostUp(journal *state.HookJournal, record *state.HookRecord, command, configDir string) (int, error) {
	if command == "" {
		return 0, m.generation(record.Name).checkpointOutcome(record, state.HookReady, journal.Save)
	}
	var mtuBeforeHook int
	if record.Env.MTU == 0 {
		link, err := m.activeLink(record.Name)
		if err != nil {
			return 0, err
		}
		mtuBeforeHook = link.MTU
	}
	if err := m.journalHook(m.lifetime(record.Name), journal, record, state.HookPostUp, command, configDir); err != nil {
		return 0, err
	}
	return mtuBeforeHook, nil
}

// PostUp can replace the link or reassign a source prefix or preshared key.
// Keep packet guards in place until the saved grants have been verified.
func (m *Manager) checkPostUpSources(ctx context.Context, record *state.HookRecord, s tunnelConfig) error {
	if !record.Filtering {
		return nil
	}
	if err := m.guardStartingLink(ctx, record); err != nil {
		return err
	}
	verified, err := vpn.VerifiedSources(ctx, m, record.Name, s.peers)
	if err != nil {
		return err
	}
	if _, reduced := verifiedClients(s.Firewall.Clients, verified); reduced {
		return errors.New("PostUp changed WireGuard source ownership required by the saved firewall policy")
	}
	return nil
}
