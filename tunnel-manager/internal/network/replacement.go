package network

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// A start plan carries the exact peer, driver and route inputs to be used by
// both admission and activation. Only a new start can carry an address plan.
type startPlan struct {
	next             tunnelConfig
	routes           *routePlan
	addressPlan      string
	awaitRefresh     bool // Restoration requires fresh grants after its hooks.
	awaitPublication bool // Controller starts require a fresh SQLite acknowledgement.
}

func proposalPlan(s tunnelConfig, routes *routePlan, input Startup) startPlan {
	// PreUp can depend on both the contents and the path of its file.
	// Account for a private allocation during admission as well as startup.
	if input.AddressPlan != "" && s.hookConfig == "" {
		s.hookConfig = s.config
	}
	return startPlan{next: s, routes: routes, addressPlan: input.AddressPlan}
}

// Every start, including restoration after teardown, uses the deadline
// of the actual selected peers. Live updates cannot carry an address plan.
func (s tunnelConfig) grantDeadline() int64 {
	var first int64
	for _, c := range s.Clients {
		if at := c.GrantExpiresAt; at != 0 && (first == 0 || at < first) {
			first = at
		}
	}
	return first
}

func grantContext(parent context.Context, deadline int64) (context.Context, context.CancelFunc) {
	if deadline == 0 {
		return parent, func() {}
	}
	return context.WithDeadline(parent, time.UnixMilli(deadline))
}

func grantsExpired(deadline int64) bool {
	return deadline != 0 && time.Now().UnixMilli() >= deadline
}

func (p startPlan) checkGrants() error {
	if grantsExpired(p.next.grantDeadline()) {
		return ErrStaleSnapshot
	}
	return nil
}

// Restoration and live rebuilds carry only the serving settings.
func servingPlan(s tunnelConfig, routes *routePlan) startPlan {
	return startPlan{next: s, routes: routes}
}

type preparedRestart struct {
	Ticket        string
	refreshGrants bool
	running       tunnelConfig
	startPlan
}

// A warm proposal is tied to the serving link until journaled teardown
// completes. Only then can its ticket be spent. An interrupted attempt is
// recovered from the journal, never by replaying the in-memory proposal.
type replacementPhase uint8

const (
	idle replacementPhase = iota
	preparing
	awaitingActivation
)

// Restoring the previous network must wait for a new SQLite read. Retain
// its driver and route hints, never the pre-hook authorization snapshot.
type restoration struct {
	driver  *restartDriver
	env     hooks.Environment
	learned map[wgtypes.Key]netip.AddrPort
}

type replacement struct {
	phase    replacementPhase
	proposal *preparedRestart
}

func (r *replacement) clear() { *r = replacement{phase: idle} }

func (r *replacement) prepare(proposal *preparedRestart) {
	*r = replacement{phase: preparing, proposal: proposal}
}

// Only an interrupted preparation may resume. A recovery request explicitly
// abandons any pending activation from a previous SQLite snapshot.
func (r *replacement) resume() *preparedRestart {
	if r.phase == preparing {
		return r.proposal
	}
	r.clear()
	return nil
}

func (r *replacement) stage(proposal *preparedRestart) {
	*r = replacement{phase: awaitingActivation, proposal: proposal}
}

func (r *replacement) activate(kind, ticket string) (startPlan, error) {
	a := r.proposal
	if r.phase != awaitingActivation || ticket == "" || ticket != a.Ticket || kind != a.next.driver.kind {
		return startPlan{}, errors.New("stale tunnel startup ticket")
	}
	r.clear()
	return a.startPlan, nil
}

// prepareStart runs the checks and any down hooks before the caller
// re-reads SQLite. An empty ticket requests fresh cold preparation.
func (m *Manager) prepareStart(r reconciliation, kind string, warm bool, families []string, input Startup) (ticket string, err error) {
	name := r.Name
	defer m.beginUpdate(r, prepare, input.desired()).finish(&err)
	if !validName(name) {
		return "", errInvalidName
	}
	g := m.generation(name)
	g.replacement.clear()
	if warm {
		if g.base.kind != "" && g.base.kind != kind {
			return "", errors.New("tunnel protocol changed during restart")
		}
		proposal, err := m.PrepareRestart(name, families, input)
		if err != nil {
			return "", err
		}
		if proposal == nil {
			// Resolve any interrupted journal before a fresh cold preparation.
			return "", m.recover(name, r.Intent == restart, nil)
		}
		// Invalidate only the proposal on a failed observation. Teardown
		// rechecks the serving record before it deletes the link.
		link, same, err := m.linkForTeardown(m.sessionContext, g.runtime.record)
		if err == nil && (!same || link == nil || !link.Owned || link.Kind != kind) {
			err = ErrForeignLink
		}
		if err != nil {
			g.replacement.clear()
			return "", err
		}
		proposal.refreshGrants = true
		if err := m.recover(name, r.Intent == restart, proposal); err != nil {
			return "", err
		}
	} else if err := m.CheckStart(name, kind, families, input); err != nil {
		return "", err
	}
	attempt := m.generation(name).replacement
	if attempt.phase != awaitingActivation {
		return "", errors.New("tunnel preparation was interrupted")
	}
	return attempt.proposal.Ticket, nil
}

func (m *Manager) activate(r reconciliation, kind, ticket string) (link *Status, err error) {
	name := r.Name
	a := m.begin(r, activate, nil)
	defer func() { a.finish(&err) }()
	plan, err := m.generation(name).replacement.activate(kind, ticket)
	if err != nil {
		return nil, err
	}
	a.clients = plan.next.Clients
	plan.awaitPublication = r.current != nil
	return m.executeStart(name, kind, plan)
}

// Manual restarts, live rebuilds and interrupted teardowns all recheck the
// serving generation here before starting (or resuming) its down hooks.
func (m *Manager) admitReplacement(r *state.HookRecord, plan *startPlan) error {
	return m.checkRestart(r, plan, true)
}

type StartedPlan struct {
	AddressPlan    string
	Managed        bool
	proof          string
	grantsExpireAt int64
}

// Bind a verified plan to its generation and cryptokey routing table.
// Device iteration order, roaming endpoints and counters can change while
// the same allocation is serving. Keep the digest and required gateway prefixes in the journal.
func addressProof(r *state.HookRecord, device *vpn.Device) string {
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %q %d %d %s %s %d\n", r.AddressPlan, r.Namespace, r.Name, r.Index, r.LinkGroup,
		recordedKind(r), device.PublicKey, device.ListenPort)
	fmt.Fprintln(h, r.Gateways)
	if r.GrantsExpireAt != 0 {
		fmt.Fprintln(h, r.GrantsExpireAt)
	}
	peers := slices.Clone(device.Peers)
	slices.SortFunc(peers, func(a, b wgtypes.Peer) int {
		return bytes.Compare(a.PublicKey[:], b.PublicKey[:])
	})
	for _, peer := range peers {
		h.Write(peer.PublicKey[:])
		h.Write(peer.PresharedKey[:])
		prefixes := make([]netip.Prefix, len(peer.AllowedIPs))
		for i, ip := range peer.AllowedIPs {
			prefixes[i] = iputil.PrefixFromIPNet(ip).Masked()
		}
		slices.SortFunc(prefixes, netip.Prefix.Compare)
		fmt.Fprintln(h, prefixes)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (x *startup) confirmActivation() error {
	device, err := vpn.OpenDevice(x.ctx, x.m, x.name)
	if err != nil {
		return err
	}
	device.Release()
	if err := device.VerifyActivation(*x.next.Device, x.next.peers); err != nil {
		return err
	}
	r := x.record
	link, err := x.m.activeLink(r.Name)
	if err != nil {
		return err
	}
	if !link.Up || link.Index != r.Index || !link.hasRecordMarker(r) {
		return fmt.Errorf("replacement %s is not serving", r.Name)
	}
	if err := verifyGateways(x.ctx, r.Index, x.next.addresses); err != nil {
		return err
	}
	if x.addressPlan == "" && !x.awaitPublication {
		return nil
	}
	confirmed := *r
	confirmed.AddressPlan = x.addressPlan
	confirmed.GrantsExpireAt = x.next.grantDeadline()
	confirmed.Gateways = x.next.addresses
	confirmed.AddressProof = addressProof(&confirmed, device)
	if err := x.journal.Save(&confirmed, state.HookReady); err != nil {
		return err
	}
	*r = confirmed
	return nil
}

// StartedPlan runs before recovery can remove a previous manager's link.
// A journal alone cannot authorize a SQLite write after a lost reply.
func (m *Manager) StartedPlan(name string) (*StartedPlan, error) {
	j, err := m.publicationJournal(name)
	if err != nil || j == nil {
		return nil, err
	}
	defer j.Release()
	r, err := j.Read(name)
	if err != nil || r == nil || r.AddressPlan == "" {
		return nil, err
	}
	return m.livePlan(r)
}

func (m *Manager) publicationJournal(name string) (*state.HookJournal, error) {
	if !validName(name) {
		return nil, errInvalidName
	}
	if _, err := m.owner.Claim(); err != nil {
		return nil, err
	}
	j, err := m.owner.OpenHookJournal(m.sessionContext)
	if errors.Is(err, hooks.ErrUnconfirmedGroup) {
		// Recover handles suspension and explicit hook acknowledgement.
		return nil, nil
	}
	return j, err
}

// Validate the same evidence for recovery, the final SQLite check and
// acknowledgement. Failed observations leave the proof available for retry.
func (m *Manager) livePlan(r *state.HookRecord) (*StartedPlan, error) {
	name := r.Name
	if r.AddressProof == "" || r.Phase != state.HookReady || r.PostUpGuard || r.Failed != "" || r.LinkGroup == 0 {
		return nil, nil
	}
	link, same, err := m.linkForTeardown(m.sessionContext, r)
	if errors.Is(err, ErrForeignLink) && m.generation(name).runtime.unpublished == nil {
		return nil, nil
	}
	if err != nil || !same || link == nil || !link.Up {
		return nil, err
	}
	active := m.generation(name).runtime.record
	managed := active != nil
	if managed {
		if active.AddressProof != r.AddressProof {
			return nil, nil
		}
		if ready, err := m.checkReady(m.sessionContext, name, false); err != nil || !ready {
			return nil, err
		}
	}
	device, final, err := m.recordedDevice(r)
	// A failed observation is not a mismatch. Preserve the journal and
	// serving link until the caller can retry the failed host read.
	if err != nil {
		return nil, err
	}
	if !final.Up || addressProof(r, device) != r.AddressProof || len(r.Gateways) == 0 {
		return nil, nil
	}
	if err := verifyGateways(m.sessionContext, r.Index, r.Gateways); err != nil {
		if errors.Is(err, errMissingGateway) {
			return nil, nil
		}
		return nil, err
	}
	// Addresses can survive a link going down during the gateway dump.
	link, same, err = m.linkForTeardown(m.sessionContext, r)
	if err != nil || !same || link == nil || !link.Up || grantsExpired(r.GrantsExpireAt) {
		return nil, err
	}
	return &StartedPlan{AddressPlan: r.AddressPlan, Managed: managed, proof: r.AddressProof, grantsExpireAt: r.GrantsExpireAt}, nil
}
