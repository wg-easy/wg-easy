package network

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

var ErrRoutedReply = errors.New("routed reply firewall check failed")

// SaveProbe can check host capabilities before a SQLite commit. Only a
// restart proposal carries the network and grants needed to replace a link.
type SaveProbe struct {
	Name         string        `json:"name"`
	FilterTables bool          `json:"filterTables"`
	DisableIPv6  bool          `json:"disableIpv6"`
	MTU          int           `json:"mtu"`
	Device       *ProbeDevice  `json:"device"`
	Clients      []ProbeClient `json:"clients"`
}

type ProbeDevice struct {
	Amnezia *vpn.AmneziaSettings `json:"amnezia"`
}

type ProbeClient struct {
	PublicKey      string  `json:"publicKey"`
	ServerEndpoint *string `json:"serverEndpoint"`
}

func (m *Manager) recordForCheck(name string) (*state.HookRecord, error) {
	link, err := m.Status(name)
	if err != nil {
		return nil, err
	}
	if link != nil && !link.Owned {
		return nil, fmt.Errorf("%s: %w", name, ErrForeignLink)
	}
	return m.generation(name).runtime.record, nil
}

func (m *Manager) Check(p SaveProbe) error {
	r, err := m.recordForCheck(p.Name)
	if err != nil {
		return err
	}
	ctx, cancel := m.operationContext(m.lifetime(p.Name))
	defer cancel()
	if p.FilterTables {
		var filterID uint64
		if r != nil {
			filterID = r.FilterID
		}
		if err := firewall.Check(ctx, p.Name, !p.DisableIPv6, filterID); err != nil {
			return err
		}
	}
	if err := m.checkReplies(ctx, p.FilterTables, !p.DisableIPv6); err != nil {
		return err
	}
	if r == nil || p.Device == nil {
		return nil
	}
	if err := m.checkAmnezia(m.sessionContext, r.Name, p.Device.Amnezia); err != nil {
		return err
	}
	// A save keeps the serving listener, address families and pools.
	base := m.generation(r.Name).base
	s := tunnelConfig{addresses: base.addresses}
	s.MTU, s.DisableIPv6 = p.MTU, r.Env.DisableIPv6
	s.Device = &vpn.DeviceSettings{ListenPort: base.port, Amnezia: p.Device.Amnezia}
	// Only padded automatic MTU can reject a save based on its paths.
	// The live update validates endpoints against its own snapshot.
	if s.MTU != 0 || s.Device.TransportPadding() == 0 {
		return nil
	}
	if p.Clients == nil {
		return errors.New("padded automatic MTU check requires a clients array")
	}
	s.peers = make([]vpn.Peer, len(p.Clients))
	for i, client := range p.Clients {
		s.peers[i] = vpn.Peer{PublicKey: client.PublicKey, Endpoint: client.ServerEndpoint}
	}
	return withMTUGuidance(m.checkLiveEndpoints(ctx, r.Name, s, false))
}

func withMTUGuidance(err error) error {
	if errors.Is(err, ErrAutomaticMTU) {
		return fmt.Errorf("%w. Set an explicit MTU on the server only after verifying the intended path supports it", err)
	}
	return err
}

// PreUp can establish DNS and routes, but startup needs a link and export
// before PreUp. Check these before requesting a fresh snapshot from SQLite.
func (m *Manager) prepareColdStart(name, kind string, input Startup) (*startPlan, error) {
	plan, err := input.startPlan(name)
	if err != nil {
		return nil, err
	}
	if err := m.admitColdStart(name, kind, plan); err != nil {
		return nil, err
	}
	return plan, nil
}

// Restoration needs the same first-consumer checks as a cold replacement.
func (m *Manager) admitColdStart(name, kind string, plan *startPlan) error {
	ctx, cancel := m.operationContext(m.lifetime(name))
	defer cancel()
	check := admission{m: m, ctx: ctx, name: name, kind: kind, phase: coldStart, startPlan: plan}
	return check.validate()
}

// The caller owns the proposal for the duration of this teardown only.
func (m *Manager) prepareRestart(request reconciliation, input Startup) (*startPlan, error) {
	name := request.Name
	r, err := m.recordForCheck(name)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, nil
	}
	saved, err := input.parseConfig()
	if err != nil {
		return nil, err
	}
	u, err := m.planUpdate(request, saved, true)
	if err != nil {
		return nil, err
	}
	if u.routeErr != nil {
		return nil, m.rejectSettings(name, u, u.routeErr)
	}
	// Explicit restart uses the saved port, addresses and hook expansion.
	if len(input.AddressChanges) > 0 {
		input = input.proposed()
		saved, err = input.parseConfig()
		if err != nil {
			return nil, m.rejectSettings(name, u, err)
		}
	}
	next, err := saved.forGeneration(name, configuredTunnel{})
	if err != nil {
		return nil, m.rejectSettings(name, u, err)
	}
	nextPlan, err := next.routePlan()
	if err != nil {
		return nil, m.rejectSettings(name, u, err)
	}
	candidate := proposalPlan(next, nextPlan, input)
	if err := m.admitReplacement(r, &candidate); err != nil {
		return nil, m.rejectSettings(name, u, err)
	}
	return &candidate, nil
}

func (link *managedLink) hintsSaved(peers map[wgtypes.Key]netip.AddrPort) bool {
	return !link.hintsUncertain && maps.Equal(peers, link.savedLearned)
}

func (m *Manager) rememberLearned(record *state.HookRecord, peers map[wgtypes.Key]netip.AddrPort, live []vpn.PeerStat) error {
	j, err := m.owner.OpenHookJournal(m.sessionContext)
	if err != nil {
		return err
	}
	defer j.Release()
	link := &m.generation(record.Name).link
	// A retained link can still roam or lose its last peer after a rejected
	// restart. Leave an unreadable snapshot intact for inspection.
	selected, err := j.SelectLearned(record.Name, record.Namespace)
	if err != nil {
		return err
	}
	// A second peer's roam can trigger a write before a repaired snapshot
	// is used for admission. Only a live endpoint outranks that repair.
	for _, peer := range live {
		if peer.Endpoint == nil && link.routePlan.passive[peer.PublicKey] {
			if addr, ok := selected.Peers[peer.PublicKey.String()]; ok {
				peers[peer.PublicKey] = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
			}
		}
	}
	return link.publishLearned(selected, peers)
}

func (link *managedLink) publishLearned(selected *state.LearnedSelection, peers map[wgtypes.Key]netip.AddrPort) error {
	// Either the replacement or a removal can be visible before its sync.
	err := selected.Publish(snapshotPeers(peers))
	link.hintsUncertain = err != nil
	if err != nil {
		link.savedLearned = nil
		return err
	}
	// A prepared replacement can be abandoned before the serving link stops.
	// Its next live save must compare against what preflight actually wrote.
	link.savedLearned = maps.Clone(peers)
	return nil
}

func (x *startup) saveLearned(peers map[wgtypes.Key]netip.AddrPort) error {
	return x.m.generation(x.name).link.publishLearned(x.selection, peers)
}

func snapshotPeers(peers map[wgtypes.Key]netip.AddrPort) map[string]netip.AddrPort {
	snapshot := make(map[string]netip.AddrPort, len(peers))
	for key, addr := range peers {
		snapshot[key.String()] = addr
	}
	return snapshot
}
