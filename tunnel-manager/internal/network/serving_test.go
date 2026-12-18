package network

import (
	"context"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
)

// Start a verified, published generation before interrupting the next command.
func StartPublishedForTest(t *testing.T, m *Manager, name, kind string, s Startup) {
	t.Helper()
	send := func(r *dataResponse) any {
		t.Helper()
		result, err := m.Reconcile(ReconcileRequest{Name: name, Intent: boot, Resume: r})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	id := strings.Repeat("a", 64)
	request := send(nil).(dataRequest)
	link := send(&dataResponse{Token: request.Token, Cold: &coldProposal{savedSettings: savedSettings{desiredConfig: s.desired(), Kind: kind}, Fingerprint: id}}).(verifiedLink)
	send(&dataResponse{Token: link.Request.Token, Operation: start, Snapshot: id})
	if !m.Outcome(name).Ready {
		t.Fatal("unready generation")
	}
}

// Host fixtures exercise individual operations directly. The running manager
// creates the reconciliation only when accepting an intent.
func (m *Manager) BeginSession(ctx context.Context) func() {
	return m.beginSession(ctx)
}

func (m *Manager) UpdatePeers(name string, cfg *firewall.Config, apply func(func(bool) error) error) error {
	return m.updatePeers(name, &grantSettings{filter: cfg}, apply)
}

func (m *Manager) StartTunnel(name, kind string, input Startup) (*Status, error) {
	return m.startTunnel(reconciliation{Name: name}, kind, input)
}

func (m *Manager) PrepareStart(name, kind string, warm, manual bool, families []string, input Startup) (string, error) {
	r := reconciliation{Name: name}
	if manual {
		r.Intent = restart
	}
	return m.prepareStart(r, kind, warm, families, input)
}

func (m *Manager) Activate(name, kind, ticket string) (*Status, error) {
	return m.activate(reconciliation{Name: name}, kind, ticket)
}

func (m *Manager) Recover(name string, manual bool, keys ...string) error {
	return m.recoverJournal(reconciliation{Name: name, revoked: retiredKeys(keys)}, manual)
}

func (m *Manager) RecoverServing(name string, s Startup, keys ...string) error {
	return m.recoverServing(reconciliation{Name: name, revoked: retiredKeys(keys)}, grantSnapshot{desiredConfig: s.desired()})
}

func (m *Manager) ApplySettings(name string, s Startup, keys ...string) error {
	saved := savedSettings{desiredConfig: s.desired(), Kind: m.generation(name).base.kind}
	return m.applyServing(reconciliation{Name: name, revoked: retiredKeys(keys)}, saved, update)
}

func (m *Manager) ReconcileAccess(name string, s Startup, rejected map[int]PeerExport, keys ...string) error {
	return m.applyAccess(reconciliation{Name: name, revoked: retiredKeys(keys)}, grantSnapshot{desiredConfig: s.desired(), ExportFields: rejected})
}
