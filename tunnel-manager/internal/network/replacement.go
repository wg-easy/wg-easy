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
	next        tunnelConfig
	routes      *routePlan
	addressPlan string
	restoring   bool // Restoration requires fresh grants after its hooks.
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
	return startPlan{next: s, routes: routes, restoring: true}
}

// Restoring the previous network must wait for a new SQLite read. Retain
// its driver and route hints, never the pre-hook authorization snapshot.
type restoration struct {
	driver  *restartDriver
	env     hooks.Environment
	learned map[wgtypes.Key]netip.AddrPort
}

// A successful warm preparation includes journaled teardown. If only an
// interrupted journal remained, check the proposed clients on the cleaned host.
func (m *Manager) prepareStart(r reconciliation, kind string, warm bool, input Startup) (_ *startPlan, err error) {
	name := r.Name
	a := m.beginUpdate(r, prepare, input.desired())
	defer a.finish(&err)
	if !validName(name) {
		return nil, errInvalidName
	}
	if !warm {
		return m.prepareColdStart(name, kind, input)
	}
	g := m.generation(name)
	if g.base.kind != "" && g.base.kind != kind {
		return nil, errors.New("tunnel protocol changed during restart")
	}
	proposal, err := m.PrepareRestart(name, input)
	if err != nil {
		return nil, err
	}
	if proposal == nil && input.ReplacementClients != nil {
		input.Clients, input.ReplacementClients = input.ReplacementClients, nil
	}
	if proposal == nil && g.base.rebuild {
		// The failed stop cleared the runtime record. An explicit restart
		// still needs warm admission against a surviving journaled link.
		a.before, err = m.interruptedServingRecord(name)
		if err != nil {
			return nil, err
		}
		if a.before != nil {
			proposal, err = input.startPlan(name)
			if err == nil {
				err = m.admitReplacement(a.before, proposal)
			}
			if err != nil {
				return nil, errors.Join(err, m.suspendPendingAccess(name))
			}
		}
	}
	if proposal != nil {
		link, same, err := m.linkForTeardown(m.sessionContext, a.before)
		if err != nil {
			return nil, err
		}
		if !same || link == nil || !link.Owned || link.Kind != kind {
			return nil, ErrForeignLink
		}
	}
	if err := m.recover(name, r.Intent == restart, proposal); err != nil {
		return nil, err
	}
	if proposal != nil {
		return proposal, nil
	}
	return m.prepareColdStart(name, kind, input)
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
	if x.restoring {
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
	return m.livePlan(m.sessionContext, r)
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
func (m *Manager) livePlan(ctx context.Context, r *state.HookRecord) (*StartedPlan, error) {
	name := r.Name
	if r.AddressProof == "" || r.Phase != state.HookReady || r.PostUpGuard || r.Failed != "" || r.LinkGroup == 0 {
		return nil, nil
	}
	link, same, err := m.linkForTeardown(ctx, r)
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
		if ready, err := m.checkReady(ctx, name, false); err != nil || !ready {
			return nil, err
		}
	}
	if len(r.Gateways) == 0 {
		return nil, nil
	}
	if err := verifyGateways(ctx, r.Index, r.Gateways); err != nil {
		if errors.Is(err, errMissingGateway) {
			return nil, nil
		}
		return nil, err
	}
	// Peer grants can change during the gateway dump. Read them afterwards.
	// recordedDevice also rechecks link ownership and state after the read.
	device, final, err := m.recordedDevice(ctx, r)
	if err != nil {
		return nil, err
	}
	if !final.Up || addressProof(r, device) != r.AddressProof || grantsExpired(r.GrantsExpireAt) {
		return nil, nil
	}
	return &StartedPlan{AddressPlan: r.AddressPlan, Managed: managed, proof: r.AddressProof, grantsExpireAt: r.GrantsExpireAt}, nil
}
