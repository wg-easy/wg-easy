package network

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/netip"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func (m *Manager) lifetime(name string) context.Context {
	if p := m.tunnels[name].daemon; p != nil {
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
			if routes.learned == nil {
				routes.learned = make(map[wgtypes.Key]netip.AddrPort)
			}
			routes.learned[key] = addr
		}
	}
	return nil
}

func (m *Manager) StartTunnel(name, kind string, input Startup) (*Status, error) {
	checked := m.checkedStart
	m.checkedStart = checkedStart{}
	s, err := input.startConfig(name)
	if err != nil {
		return nil, err
	}
	endpoints := input.CheckedEndpoints
	if driver := checked.driver; driver != nil {
		if driver.name == name && driver.kind == kind {
			s.driver = driver
			if checked.endpoints != nil {
				endpoints = checked.endpoints
			}
		} else if endpoints != nil || checked.endpoints != nil {
			return nil, errors.New("tunnel identity changed after restart preflight")
		}
	}
	routes, err := s.routePlan()
	if err != nil {
		return nil, err
	}
	if endpoints != nil {
		for i := range s.peers {
			peer := &s.peers[i]
			key, err := wgtypes.ParseKey(peer.PublicKey)
			if err != nil {
				return nil, err
			}
			checked := endpoints[key.String()]
			if peer.Endpoint != nil {
				if err := peer.UseCheckedEndpoint(checked); err != nil {
					return nil, err
				}
			} else if checked.Endpoint == "" && checked.Address.IsValid() {
				if routes.learned == nil {
					routes.learned = make(map[wgtypes.Key]netip.AddrPort)
				}
				routes.learned[key] = checked.Address
			}
		}
	}
	return m.startTunnel(name, kind, s, routes, s.CheckedEndpoints != nil)
}

func (m *Manager) startTunnel(name, kind string, s tunnelConfig, routes *routePlan, replacing bool) (_ *Status, err error) {
	// A legacy endpoint's UDP service may be unknown on this host. Report
	// invalid peers before creating a link or running its startup hooks.
	if err := vpn.ValidatePeers(s.peers); err != nil {
		return nil, err
	}
	if err := m.createDown(name, kind, s.driver); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, m.Stop(name))
		}
	}()
	ctx, cancel := m.operationContext(m.lifetime(name))
	defer cancel()
	journal, err := m.owner.OpenHookJournal()
	if err != nil {
		return nil, err
	}
	defer journal.Release()
	configDir, err := m.writeStartupConfig(journal, name, s)
	if err != nil {
		return nil, err
	}
	namespace, err := networkNamespace()
	if err != nil {
		return nil, err
	}
	if err := routes.restoreLearned(journal, name, namespace); err != nil {
		return nil, err
	}
	linkState := m.active[name]
	linkState.learned = routes.learned
	m.active[name] = linkState
	record := &state.HookRecord{
		Name:      name,
		Index:     m.active[name].index,
		LinkGroup: m.active[name].group,
		Namespace: namespace,
		Env: hooks.Environment{
			Table:       s.RoutingTable,
			MTU:         s.MTU,
			Amnezia:     kind == vpn.AmneziaWG,
			DisableIPv6: s.DisableIPv6,
		},
		Filtering: *s.Firewall.Enabled,
		PreDown:   s.Hooks.PreDown,
		PostDown:  s.Hooks.PostDown,
	}

	if record.Filtering {
		record.FilterID = rand.Uint64() | 1
	}
	if err := s.checkStartFirewall(ctx, name, record.FilterID); err != nil {
		return nil, err
	}
	if err := journal.Save(record, state.HookStarting); err != nil {
		return nil, err
	}
	if record.Filtering || routes.defaults.automatic() != (policy.Families{}) || s.Hooks != (hooks.Commands{}) {
		// The previous manager cannot recover host rules if this link disappears.
		if err := journal.MarkLegacyHook(record); err != nil {
			return nil, err
		}
	}
	preUpMark, err := m.runPreUp(ctx, journal, record, s.Hooks.PreUp, configDir)
	if err != nil {
		return nil, err
	}
	deferred, err := m.configureNewLink(name, s)
	if err != nil {
		return nil, err
	}
	beforePostUp := *routes
	if s.Hooks.PostUp != "" {
		// An existing tunnel route can carry traffic while PostUp installs a
		// more specific route. Reconcile all explicit sites after the hook.
		beforePostUp.explicitSites = nil
	}
	pendingRoutes, err := m.startRoutes(ctx, &beforePostUp, record, journal, deferred)
	if err != nil {
		return nil, err
	}
	// Endpoint MTU detection uses the routes and socket mark installed above.
	autoMTU, err := m.configureMTU(name, s.MTU, s.DisableIPv6, nil)
	if err != nil {
		return nil, err
	}
	if record.Filtering {
		apply := firewall.Apply
		if s.Hooks.PostUp != "" {
			// A hook can prepend ACCEPT rules ahead of INPUT and FORWARD.
			// Keep an earlier drop until its changes have been reconciled.
			err := firewall.InstallPostUpGuard(ctx, name, !s.DisableIPv6, record.FilterID, func() error {
				record.PostUpGuard = true
				return journal.Save(record, record.Phase)
			})
			if err != nil {
				return nil, err
			}
			apply = firewall.ApplyGuarded
		}
		if err := apply(ctx, name, !s.DisableIPv6, record.FilterID, s.Firewall); err != nil {
			return nil, err
		}
	}

	mtuBeforeHook, err := m.runPostUp(journal, record, s.Hooks.PostUp, configDir)
	if err != nil {
		return nil, err
	}
	if s.Hooks.PostUp != "" {
		if err := m.checkPostUpSources(ctx, record, s); err != nil {
			return nil, err
		}
	}
	if len(s.peers) > 0 || s.Hooks.PostUp != "" {
		device, err := m.routingStats(m.sessionContext, name)
		if err != nil {
			return nil, err
		}
		paths := m.deviceEndpoints(name, device)
		hints := routes.durableHints(device.Peers)
		// Record this observation even when a pool conflict rolls back startup.
		if len(hints) > 0 {
			if err := saveLearned(journal, record, hints); err != nil {
				return nil, err
			}
		}
		if len(deferred) > 0 {
			if err := checkPoolRoutes(record.Index, deferred, paths, false, hookRouteChanges{}); err != nil {
				return nil, err
			}
			if err := m.EnsureAddresses(name, deferred); err != nil {
				return nil, err
			}
		}
		siteErr, err := m.syncRoutePlanWithStats(name, routes, record.Gateway, device)
		if err != nil {
			return nil, err
		}
		pendingRoutes = siteErr
		if err := paths.checkStartedPools(record.Index, s.addresses); err != nil {
			return nil, err
		}
	}
	if s.Hooks.PostUp != "" {
		if mtuBeforeHook != 0 {
			autoMTU, err = m.refreshPostUpMTU(name, s.DisableIPv6, mtuBeforeHook)
			if replacing && errors.Is(err, ErrAutomaticMTU) {
				// A previously successful hook can change an external route on
				// this run. Keep the link serving and retry MTU on the next apply.
				pendingRoutes = errors.Join(pendingRoutes, err)
				autoMTU = nil
			} else if err != nil {
				return nil, err
			}
		}
		if record.Filtering {
			if err := firewall.Apply(ctx, name, !s.DisableIPv6, record.FilterID, s.Firewall); err != nil {
				return nil, err
			}
		}
	}
	tunnel := m.tunnels[name]
	tunnel.record = record
	m.tunnels[name] = tunnel
	link, err := m.activeLink(name)
	if err != nil {
		return nil, err
	}
	link.PendingRoutes = pendingRoutes
	base := configuredTunnel{
		kind:      kind,
		network:   s.Network,
		addresses: s.addresses,
		table:     routes.table,
		port:      s.Device.ListenPort,
		mtu:       s.MTU,
		autoMTU:   autoMTU,
		defaults:  routes.defaults,
		preUpMark: preUpMark,

		postUp: s.Hooks.PostUp,
	}
	if s.Hooks.PreUp != "" {
		base.preUpFile = s.preUpFile()
	}
	if err := saveLearned(journal, record, m.active[name].savedLearned); err != nil {
		return nil, err
	}
	if err := releasePostUpGuard(ctx, journal, record); err != nil {
		return nil, err
	}
	m.configured[name] = base
	m.setReady(name, true)
	return link, nil
}

func (m *Manager) configureNewLink(name string, s tunnelConfig) ([]netip.Prefix, error) {
	ctx, cancel := m.operationContext(m.lifetime(name))
	defer cancel()
	restart, err := vpn.ApplySaved(ctx, m, name, *s.Device, s.peers, nil, nil)
	if err != nil {
		return nil, err
	}
	if restart {
		return nil, errors.New("PreUp set AmneziaWG parameters that require a fresh interface to reset")
	}
	addresses := s.addresses
	var deferred []netip.Prefix
	link := m.active[name]
	if len(link.learned) > 0 {
		device, err := m.routingStats(ctx, name)
		if err != nil {
			return nil, err
		}
		addresses, deferred, err = s.initialAddresses(link.index, m.deviceEndpoints(name, device))
		if err != nil {
			return nil, err
		}
	}
	finishObservation := m.observePoolBroadcast(name, addresses)
	defer finishObservation()
	if err := m.EnsureAddresses(name, addresses); err != nil {
		return nil, err
	}
	return deferred, m.raise(name)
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
	if err := m.runStartupHook(ctx, journal, record, state.HookPreUp, command, configDir); err != nil {
		return 0, err
	}
	if err := m.saveHookOutcome(journal, record, state.HookPreUpDone); err != nil {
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
		return 0, m.saveHookOutcome(journal, record, state.HookReady)
	}
	var mtuBeforeHook int
	if record.Env.MTU == 0 {
		link, err := m.activeLink(record.Name)
		if err != nil {
			return 0, err
		}
		mtuBeforeHook = link.MTU
	}
	if err := m.runStartupHook(m.lifetime(record.Name), journal, record, state.HookPostUp, command, configDir); err != nil {
		return 0, err
	}
	if err := m.saveHookOutcome(journal, record, state.HookReady); err != nil {
		return 0, err
	}
	return mtuBeforeHook, nil
}

// A confirmed launch failure leaves only the previous phase's effects to inspect.
func (m *Manager) runStartupHook(ctx context.Context, journal *state.HookJournal, record *state.HookRecord, phase state.HookPhase, command, configDir string) error {
	previous := record.Phase
	if err := m.markHook(journal, record, phase); err != nil {
		return err
	}
	err := m.runHook(ctx, record, command, configDir, journal)
	if errors.Is(err, hooks.ErrNotStarted) && !errors.Is(err, hooks.ErrUnconfirmedGroup) {
		return errors.Join(err, m.saveHookOutcome(journal, record, previous))
	}
	return err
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
