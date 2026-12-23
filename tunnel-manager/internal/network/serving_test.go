package network

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
)

func (m *Manager) PrepareRestart(name string, input Startup) (*startPlan, error) {
	return m.prepareRestart(reconciliation{Name: name, Intent: restart, current: &event{step: replace}}, input)
}

// Start a verified, published generation before interrupting the next command.
func StartPublishedForTest(t *testing.T, m *Manager, name, kind string, s Startup) {
	t.Helper()
	if _, err := m.StartTunnel(name, kind, s); err != nil {
		t.Fatal(err)
	}
	if !m.ServingReady(t.Context(), name) {
		t.Fatal("unpublished generation")
	}
}

func (s Startup) fixtureProposal(kind string) coldProposal {
	proposal := coldProposal{savedSettings: savedSettings{Settings: s.Settings, Kind: kind}}
	proposal.Fingerprint = cmp.Or(s.AddressPlan, strings.Repeat("a", 64))
	if s.AddressPlan != "" || s.AddressChanges != nil {
		proposal.PublishedFingerprint = strings.Repeat("f", 64)
	}
	return proposal
}

// Host tests supply a fixed settings snapshot. The production controller
// chooses every operation, including grant reads after shutdown hooks.
func (m *Manager) runFixture(r *ReconcileRequest, kind string, s Startup, pause requestKind) (*Status, error) {
	// Match the wire: later edits cannot mutate the serving network in place.
	if s.Network != nil {
		s.Network = new(*s.Network)
	}
	proposal := s.fixtureProposal(kind)
	saved := proposal.savedSettings
	var link *Status
	op := start
	if r.Resume != nil {
		op = activate
	}
	for {
		result, err := m.Reconcile(*r)
		if result == true && pause != "" {
			return nil, fmt.Errorf("completed without a %s request", pause)
		}
		if err != nil || result == true {
			return link, err
		}
		r.RevokedKeys = nil
		if verified, ok := result.(verifiedLink); ok {
			link, result = verified.Status, verified.Request
		}
		req := result.(dataRequest)
		answer := &dataResponse{Token: req.Token}
		switch req.Kind {
		case requestCold:
			proposal.Clients = s.proposed().Clients
			// A cold start needs an allocation or filtering to pause for a reread.
			if pause == requestSnapshot && !*s.Firewall.Enabled {
				proposal.PublishedFingerprint = strings.Repeat("f", 64)
			}
			answer.Cold = &proposal
		case requestReplacement:
			answer.Replacement = &restartProposal{coldProposal: proposal, AddressChanges: s.AddressChanges}
		case requestSnapshot, requestConfirm:
			if req.Kind == requestSnapshot {
				op = activate
			}
			answer.Operation, answer.Snapshot = op, proposal.Fingerprint
		case requestPublish:
			id, err := m.VerifyPublication(r.Name, req.Token)
			if err != nil {
				return nil, err
			}
			answer.Operation, answer.Publication = op, &publicationResult{Status: "committed", AddressPlan: id}
		case requestServing, requestRebuild, requestHeld:
			answer.Serving = &saved
		case requestGrants:
			answer.Grants = &saved
		default:
			return nil, fmt.Errorf("unexpected request %q", req.Kind)
		}
		r.Resume = answer
		if req.Kind == pause {
			return link, nil
		}
	}
}

// Host fixtures can give an operation and final cleanup a short deadline.
func (m *Manager) BeginSession(ctx context.Context) func() {
	m.closeDeadline, _ = ctx.Deadline()
	return m.beginSession(ctx)
}

func (m *Manager) UpdatePeers(name string, cfg *firewall.Config, apply func(func(bool) error) error) error {
	return m.updatePeers(name, &grantSettings{filter: cfg}, apply)
}

func (m *Manager) StartTunnel(name, kind string, input Startup) (*Status, error) {
	return m.runFixture(&ReconcileRequest{Name: name, Intent: boot}, kind, input, "")
}

// Single-host and point-to-point prefixes have no assignable client slots.
// Exercise Linux local-route capture on those links below the allocation protocol.
func (m *Manager) StartForPoolRouteTest(name, kind string, input Startup) (*Status, error) {
	plan, err := input.startPlan(name)
	if err != nil {
		return nil, err
	}
	return m.executeStart(name, kind, *plan)
}

func (m *Manager) CheckStart(name, kind string, input Startup) error {
	_, err := m.prepareColdStart(name, kind, input.proposed())
	return err
}

func (m *Manager) RestartTunnel(name, kind string, s Startup) (*Status, error) {
	return m.runFixture(&ReconcileRequest{Name: name, Intent: restart}, kind, s, "")
}

// Pause for a host change between admission and the SQLite reread.
func (m *Manager) PrepareStart(name, kind string, s Startup) (func() (*Status, error), error) {
	r := ReconcileRequest{Name: name, Intent: restart}
	if _, err := m.runFixture(&r, kind, s, requestSnapshot); err != nil {
		return nil, err
	}
	return func() (*Status, error) {
		return m.runFixture(&r, kind, s, "")
	}, nil
}

// Leave the publication request outstanding for interrupted-commit tests.
func (m *Manager) StartForPublication(name, kind string, s Startup) (*Status, error) {
	return m.runFixture(&ReconcileRequest{Name: name, Intent: boot}, kind, s, requestPublish)
}

// Inspect the journal alone, without requesting a subsequent start.
func (m *Manager) Recover(name string, manual bool) error {
	return m.recover(name, manual, nil)
}

func (m *Manager) Maintain(name string, s Startup, keys ...string) error {
	_, err := m.runFixture(&ReconcileRequest{Name: name, Intent: maintain, RevokedKeys: keys}, m.generation(name).base.kind, s, "")
	return err
}

func (m *Manager) ApplySettings(name string, s Startup) error {
	_, err := m.runFixture(&ReconcileRequest{Name: name, Intent: save}, m.generation(name).base.kind, s, "")
	return err
}

func (m *Manager) ExpectStagedSave(t *testing.T, name string, s Startup, reason error) {
	t.Helper()
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatalf("save %s expecting %q: %v", name, reason, err)
	}
	report := m.Outcome(name).Terminal
	if report == nil {
		t.Fatalf("save %s missing terminal report, expected %q", name, reason)
	}
	if report.RestartReason != reason.Error() {
		t.Fatalf("save %s restart reason = %q, want %q", name, report.RestartReason, reason)
	}
}

func (m *Manager) Revoke(name string, s Startup, keys ...string) error {
	_, err := m.runFixture(&ReconcileRequest{Name: name, Intent: revoke, RevokedKeys: keys}, m.generation(name).base.kind, s, "")
	return err
}

// Isolate the grant-only write for malformed grants or missing host resources.
func (m *Manager) ReconcileAccess(name string, s Startup) error {
	return m.applyAccess(reconciliation{Name: name, current: &event{step: restrict}}, savedSettings{Settings: s.Settings})
}
