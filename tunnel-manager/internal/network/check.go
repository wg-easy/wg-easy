package network

import (
	"context"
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

func (m *Manager) checkDeviceSave(r *state.HookRecord, input Startup) error {
	s := tunnelConfig{desiredConfig: input.desired()}
	if err := m.checkAmnezia(m.sessionContext, r.Name, s.Device.Amnezia); err != nil {
		return err
	}
	// A save keeps the running port and address families until restart.
	base := m.generation(r.Name).base
	_, s.Device = s.deviceFor(base)
	s.DisableIPv6 = r.Env.DisableIPv6
	s.addresses = base.addresses
	if s.Clients != nil {
		s.peers = make([]vpn.Peer, len(s.Clients))
		for i, client := range s.Clients {
			s.peers[i] = vpn.Peer{PublicKey: client.PublicKey, Endpoint: client.ServerEndpoint}
		}
	}
	ctx, cancel := m.operationContext(m.lifetime(r.Name))
	defer cancel()
	_, err := m.checkLiveEndpoints(ctx, r.Name, s, false)
	return err
}

func (m *Manager) checkSavedRestart(ctx context.Context, r *state.HookRecord, families []string, input Startup, prepare bool) (*preparedRestart, error) {
	name := r.Name
	saved, err := input.parseConfig()
	if err != nil {
		return nil, err
	}
	u, err := m.generation(name).planUpdate(name, saved)
	if err != nil {
		return nil, err
	}
	running := u.live
	// A standalone check asks whether the host supports a save now.
	// Only a prepared replacement can run hooks before installing policy.
	if !prepare {
		if err := m.checkReplyFamilies(ctx, families); err != nil {
			return nil, m.rejectSettings(name, running, err)
		}
	}
	if u.routeErr != nil {
		return nil, m.rejectSettings(name, running, u.routeErr)
	}
	// Explicit restart uses the saved port, addresses and hook expansion.
	if input.ReplacementClients != nil {
		input.Clients = input.ReplacementClients
		saved, err = input.parseConfig()
		if err != nil {
			return nil, m.rejectSettings(name, running, err)
		}
	}
	next, err := saved.forGeneration(name, configuredTunnel{})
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
		return nil, m.reconcileLive(r, u, err)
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
