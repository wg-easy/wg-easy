package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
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
	ctx := m.lifetime(name)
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
		return m.checkSavedRestart(r, families, s, prepare)
	}
	if err := checkReplyFamilies(ctx, families); err != nil {
		return nil, err
	}
	if r == nil || s.Device == nil {
		return nil, nil
	}
	return nil, m.checkDeviceSave(r, s)
}

func checkReplyFamilies(ctx context.Context, families []string) error {
	for _, family := range families {
		if err := firewall.CheckReply(ctx, family); err != nil {
			return fmt.Errorf("%w: %w", ErrRoutedReply, err)
		}
	}
	return nil
}

func (m *Manager) checkDeviceSave(r *state.HookRecord, input Startup) error {
	s := tunnelConfig{Startup: input}
	if err := m.checkAmnezia(r.Name, s.Device.Amnezia); err != nil {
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

func (m *Manager) checkSavedRestart(r *state.HookRecord, families []string, input Startup, prepare bool) (map[string]vpn.CheckedEndpoint, error) {
	name := r.Name
	saved, err := input.parseConfig()
	if err != nil {
		return nil, err
	}
	running, err := m.prepareUpdate(name, saved)
	if err != nil {
		return nil, err
	}
	if err := checkReplyFamilies(m.lifetime(name), families); err != nil {
		return nil, m.rejectSettings(name, running, err)
	}
	if err := m.checkAmnezia(name, running.Device.Amnezia); err != nil {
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
	err = m.checkRestart(r, next, nextPlan)
	if err == nil {
		if prepare {
			if err := m.rememberLearned(r, nextPlan.learned); err != nil {
				return nil, m.rejectSettings(name, running, err)
			}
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
		if prepare {
			tunnel := m.tunnels[name]
			tunnel.prepared = &preparedRestart{running: running, next: next}
			m.tunnels[name] = tunnel
		}
		return checked, nil
	}
	if _, conflict := errors.AsType[policy.AllocationError](err); !conflict && !errors.Is(err, ErrRouteConflict) {
		return nil, m.rejectSettings(name, running, err)
	}
	// A routing conflict still permits live updates on the serving link.
	serving, _, routeErr, applyErr := m.applyLive(r, running, plan)
	if applyErr != nil {
		applyErr = m.reconcileRejectedUpdate(name, running, applyErr)
	}
	return nil, errors.Join(err, applyErr, routeErr, m.exportLiveUpdate(name, running, serving, applyErr != nil || routeErr != nil))
}

// A running device exposes the backend capabilities for a save or restart.
func (m *Manager) checkAmnezia(name string, s *vpn.AmneziaSettings) error {
	if s == nil {
		return nil
	}
	d, err := vpn.OpenDevice(m, name)
	if err != nil {
		return err
	}
	defer d.Release()
	return d.CheckSavedAmnezia(*s)
}

func (m *Manager) checkRestart(r *state.HookRecord, s tunnelConfig, routes *routePlan) error {
	if *s.Firewall.Enabled && s.Hooks.PostUp != "" {
		if err := firewall.CheckPostUpGuard(m.lifetime(r.Name), !s.DisableIPv6); err != nil {
			return err
		}
	}
	live, err := m.recoveredStats(r)
	if err != nil {
		return err
	}
	m.active[r.Name].inheritEndpoints(live)
	if port := s.Device.ListenPort; live.ListenPort != int(port) {
		if err := probeListenPort(r.Name, port); err != nil {
			return err
		}
	}
	if !routes.table.automatic {
		if err := routes.checkNumericDefaults(r.Index); err != nil {
			return err
		}
	}
	paths, err := m.restartPaths(r, s, routes)
	if err != nil {
		return err
	}
	if err := routes.checkLearnedRoutes(r, s, paths, live.Peers, m.active[r.Name].hookRoutes); err != nil {
		return err
	}
	return m.checkRestartEndpoints(r, s, paths)
}

func (m *Manager) restartPaths(r *state.HookRecord, s tunnelConfig, routes *routePlan) (routeEndpoints, error) {
	mark, err := m.restartMark(r, s, routes)
	return routeEndpoints{noLowerBroadcast: m.active[r.Name].noLowerBroadcast, listenPort: int(s.Device.ListenPort), firewallMark: int(mark), userspace: m.tunnels[r.Name].daemon != nil}, err
}

func probeListenPort(name string, port uint16) error {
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
