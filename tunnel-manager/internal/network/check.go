package network

import (
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

var ErrRoutedReply = errors.New("routed reply firewall check failed")

// SaveProbe can check host capabilities before a SQLite commit. Only a
// restart proposal carries the network and grants needed to replace a link.
type SaveProbe struct {
	Name          string        `json:"name"`
	FilterTables  bool          `json:"filterTables"`
	ReplyFamilies []string      `json:"replyFamilies"`
	DisableIPv6   bool          `json:"disableIpv6"`
	MTU           int           `json:"mtu"`
	Device        *ProbeDevice  `json:"device"`
	Clients       []ProbeClient `json:"clients"`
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
	if err := m.checkReplyFamilies(ctx, p.ReplyFamilies); err != nil {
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
	if p.Clients != nil {
		s.peers = make([]vpn.Peer, len(p.Clients))
		for i, client := range p.Clients {
			s.peers[i] = vpn.Peer{PublicKey: client.PublicKey, Endpoint: client.ServerEndpoint}
		}
	}
	return withMTUGuidance(m.checkLiveEndpoints(ctx, r.Name, s, false))
}

func withMTUGuidance(err error) error {
	if errors.Is(err, ErrAutomaticMTU) {
		return fmt.Errorf("%w. Set an explicit MTU on the server only after verifying the intended path supports it", err)
	}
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
	plan := proposalPlan(s, routes, input)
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

// PrepareRestart pins a proposal on the current generation. Its ticket
// becomes valid only after Recover finishes teardown and all hook checks.
func (m *Manager) PrepareRestart(name string, families []string, input Startup) (*preparedRestart, error) {
	m.generation(name).replacement.clear()
	r, err := m.recordForCheck(name)
	if err != nil {
		return nil, err
	}
	if r == nil {
		ctx, cancel := m.operationContext(m.lifetime(name))
		defer cancel()
		return nil, m.checkReplyFamilies(ctx, families)
	}
	saved, err := input.parseConfig()
	if err != nil {
		return nil, err
	}
	request := reconciliation{Name: name}
	u, err := m.planUpdate(request, saved, true)
	if err != nil {
		return nil, err
	}
	if u.routeErr != nil {
		return nil, m.rejectSettings(name, u, u.routeErr)
	}
	// Explicit restart uses the saved port, addresses and hook expansion.
	if input.ReplacementClients != nil {
		input.Clients = input.ReplacementClients
		saved, err = input.parseConfig()
		if err != nil {
			return nil, m.rejectSettings(name, u, err)
		}
	}
	next, err := saved.forGeneration(name, configuredTunnel{})
	if err != nil {
		return nil, m.rejectSettings(name, u, err)
	}
	if err := vpn.ValidatePeers(next.peers); err != nil {
		return nil, m.rejectSettings(name, u, err)
	}
	nextPlan, err := next.routePlan()
	if err != nil {
		return nil, m.rejectSettings(name, u, err)
	}
	// Masked sites can become active after expiry. Use the families the
	// caller computed against the proposed addresses throughout admission.
	next.replyFamilies = slices.Clone(families)
	candidate := proposalPlan(next, nextPlan, input)
	if err := m.admitReplacement(r, &candidate); err != nil {
		if _, conflict := errors.AsType[policy.AllocationError](err); !conflict && !errors.Is(err, ErrRouteConflict) {
			return nil, m.rejectSettings(name, u, err)
		}
		return nil, m.reconcileServing(request, u, update, err)
	}
	proposal := &preparedRestart{Ticket: rand.Text(), running: u, startPlan: candidate}
	m.generation(name).replacement.prepare(proposal)
	return proposal, nil
}

func (link *managedLink) hintsSaved(peers map[wgtypes.Key]netip.AddrPort) bool {
	return !link.hintsUncertain && maps.Equal(peers, link.savedLearned)
}

func (m *Manager) rememberLearned(record *state.HookRecord, peers map[wgtypes.Key]netip.AddrPort) error {
	j, err := m.owner.OpenHookJournal(m.sessionContext)
	if err != nil {
		return err
	}
	defer j.Release()
	link := &m.generation(record.Name).link
	err = saveLearned(j, record, peers)
	if err == nil && link.hintsUncertain && len(peers) == 0 {
		// A previous removal can be visible but still need a directory sync.
		err = j.Sync()
	}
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

func saveLearned(j *state.HookJournal, record *state.HookRecord, peers map[wgtypes.Key]netip.AddrPort) error {
	learned := state.LearnedEndpoints{Namespace: record.Namespace, Peers: make(map[string]netip.AddrPort, len(peers))}
	for key, addr := range peers {
		learned.Peers[key.String()] = addr
	}
	return j.SaveLearned(record.Name, learned)
}
