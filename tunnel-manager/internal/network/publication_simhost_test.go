//go:build simhost

package network

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func unconfirmedStart(t *testing.T, m *Manager, s Startup) (savedSettings, dataResponse) {
	t.Helper()
	saved := savedSettings{desiredConfig: s.desired(), Kind: vpn.WireGuard}
	send := func(answer *dataResponse) any {
		t.Helper()
		value, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: boot, Resume: answer})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	id := strings.Repeat("a", 64)
	cold := send(nil).(dataRequest)
	prepare := send(&dataResponse{Token: cold.Token, Cold: &coldProposal{savedSettings: saved, Fingerprint: id, AddressPlan: id}}).(dataRequest)
	link := send(&dataResponse{Token: prepare.Token, Operation: activate, Snapshot: id}).(verifiedLink)
	if _, err := m.VerifyPublication("wg0", link.Request.Token); err != nil {
		t.Fatal(err)
	}
	return saved, dataResponse{Token: link.Request.Token, Operation: activate, Publication: &publicationResult{AddressPlan: id, Status: "committed"}}
}

func TestPublicationCheckpoint(t *testing.T) {
	for _, mode := range []string{"renamed", "different-journal", "different-link"} {
		t.Run(mode, func(t *testing.T) {
			m, s := simulatedTunnel(t)
			saved, ack := unconfirmedStart(t, m, s)
			// Leave the worker waiting for recovery after SQLite has committed.
			ack.Publication = nil
			ack.Failure = "sync failure"
			if _, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: boot, Resume: &ack}); err == nil {
				t.Fatal("expected interrupted acknowledgement")
			}
			runtime := &m.generation("wg0").runtime
			before := runtime.record.LinkGroup
			j, err := m.owner.OpenHookJournal(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			func() {
				defer j.Release()
				r, err := j.Read("wg0")
				if err != nil {
					t.Fatal(err)
				}
				lost := errors.New("directory sync failed")
				err = runtime.persistPublication(r, true, func(record *state.HookRecord, phase state.HookPhase) error {
					if err := j.Save(record, phase); err != nil {
						return err
					}
					return lost
				})
				if !errors.Is(err, lost) {
					t.Fatal(err)
				}
				if mode == "different-journal" {
					changed := *r
					changed.PreDown = "true"
					if err := j.Save(&changed, state.HookReady); err != nil {
						t.Fatal(err)
					}
				}
			}()
			if m.ServingReady(t.Context(), "wg0") {
				t.Fatal("ready before durable acknowledgement")
			}
			if mode != "renamed" {
				if mode == "different-link" {
					link, err := simhost.Read()
					if err != nil {
						t.Fatal(err)
					}
					link.Device.ListenPort++
					if err := link.Write(); err != nil {
						t.Fatal(err)
					}
				}
				p := continuation{reconciliation: reconciliation{Name: "wg0", current: &event{}}}
				if err := m.recoverPublication(&p); err != nil || p.current.published != nil || !p.unpublished {
					t.Fatalf("recovered a different generation: %v", err)
				}
				return
			}
			next, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: save})
			request, ok := next.(dataRequest)
			if err != nil || !ok || request.Kind != requestServing {
				t.Fatalf("lost committed generation after rename: %v (%v)", next, err)
			}
			_, err = m.Reconcile(ReconcileRequest{Name: "wg0", Intent: save, Resume: &dataResponse{Token: request.Token, Serving: &saved}})
			if err != nil || runtime.record == nil || runtime.record.LinkGroup != before || runtime.record.AddressProof != "" || !m.ServingReady(t.Context(), "wg0") {
				t.Fatalf("did not resume the verified generation: %v", err)
			}
		})
	}
}

func TestGrantDeadline(t *testing.T) {
	t.Run("acknowledge", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m, s := simulatedTunnel(t)
			peer := simulatedPeer(1, "10.8.0.2", "fd08::2")
			peer.GrantExpiresAt = time.Now().Add(time.Hour).UnixMilli()
			s.Clients = []ClientSettings{peer}
			_, ack := unconfirmedStart(t, m, s)
			for _, tool := range []string{"iptables", "ip6tables"} {
				rules, err := os.ReadFile(filepath.Join(simhost.Dir, tool))
				if err != nil || strings.Count(string(rules), "wg-easy rebuild wg0") != 4 {
					t.Fatalf("unpublished peers not contained by %s: %v", tool, err)
				}
			}
			time.Sleep(time.Hour)
			if plan, err := m.StartedPlan("wg0"); err != nil || plan != nil {
				t.Fatalf("expired proof still accepted: %v", err)
			}
			if _, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: boot, Resume: &ack}); !errors.Is(err, ErrStaleSnapshot) {
				t.Fatalf("expired acknowledgement: %v", err)
			}
			if link, err := simhost.Read(); err != nil || link != nil || m.ServingReady(t.Context(), "wg0") {
				t.Fatalf("expired activation survived: %v", err)
			}
		})
	})
	t.Run("rejected", func(t *testing.T) {
		m, s := simulatedTunnel(t)
		StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
		if err := os.WriteFile(filepath.Join(simhost.Dir, "occupied"), []byte("51901"), 0600); err != nil {
			t.Fatal(err)
		}
		s.Device.ListenPort = 51901
		peer := simulatedPeer(1, "10.8.0.2", "fd08::2")
		peer.GrantExpiresAt = time.Now().UnixMilli()
		s.Clients = []ClientSettings{peer}
		request, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: restart})
		if err != nil {
			t.Fatal(err)
		}
		snapshot := coldProposal{savedSettings: savedSettings{desiredConfig: s.desired(), Kind: vpn.WireGuard}, Fingerprint: strings.Repeat("a", 64)}
		response := dataResponse{Token: request.(dataRequest).Token, Replacement: &restartProposal{coldProposal: snapshot}}
		result, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: restart, Resume: &response})
		link, readErr := simhost.Read()
		if readErr != nil || link == nil || !link.Up || len(link.Device.Peers) != 0 {
			t.Fatalf("rejected restart applied expired peers: %v", readErr)
		}
		refresh, ok := result.(dataRequest)
		if err != nil || !ok || refresh.Kind != requestGrants {
			t.Fatalf("no refresh after stale rejection: %v (%v)", result, err)
		}
		s.Clients = []ClientSettings{}
		fresh := grantSnapshot{desiredConfig: s.desired(), Kind: vpn.WireGuard}
		_, err = m.Reconcile(ReconcileRequest{Name: "wg0", Intent: restart, Resume: &dataResponse{Token: refresh.Token, Grants: &fresh}})
		if err == nil || !strings.Contains(err.Error(), "address already in use") || !m.ServingReady(t.Context(), "wg0") {
			t.Fatalf("lost port rejection or serving generation: %v", err)
		}
	})
	t.Run("rebuild", func(t *testing.T) {
		m, s := simulatedTunnel(t)
		StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
		m.generation("wg0").base.rebuild = true
		peer := simulatedPeer(1, "10.8.0.2", "fd08::2")
		peer.GrantExpiresAt = time.Now().UnixMilli()
		s.Clients = []ClientSettings{peer}
		if err := m.RecoverServing("wg0", s); !errors.Is(err, ErrStaleSnapshot) {
			t.Fatalf("restored expired peer: %v", err)
		}
	})
}

func TestSimulatedCreate(t *testing.T) {
	for _, stage := range []string{"before", "after"} {
		t.Run(stage, func(t *testing.T) {
			simulatedTunnel(t)
			for file, value := range map[string]string{"fault": stage + ":create", "block-export-on-create": "1", "default.disable_ipv6": "1"} {
				if err := os.WriteFile(filepath.Join(simhost.Dir, file), []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := create(t.Context(), "wg0", vpn.WireGuard, "", 1, &restartDriver{kind: vpn.WireGuard}, nil); err == nil || !strings.Contains(err.Error(), stage+":create") {
				t.Fatalf("create fault: %v", err)
			}
			for _, file := range []string{"wg0.disable_ipv6", "wg0.conf", "link.json"} {
				_, err := os.Stat(filepath.Join(simhost.Dir, file))
				if stage == "before" && !os.IsNotExist(err) || stage == "after" && err != nil {
					t.Fatalf("%s changed on the wrong side of create: %v", file, err)
				}
			}
		})
	}
}

func TestUnfilteredGuardAdmission(t *testing.T) {
	m, s := simulatedTunnel(t)
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
	s.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2")}
	s.AddressPlan = strings.Repeat("a", 64)
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("ip6tables"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PrepareRestart("wg0", nil, s); err == nil || !strings.Contains(err.Error(), "ip6tables") {
		t.Fatalf("missing guard listing escaped admission: %v", err)
	}
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	if !m.ServingReady(t.Context(), "wg0") {
		t.Fatal("failed admission retired serving tunnel")
	}
}

func TestFailedStartupConfirmation(t *testing.T) {
	m, s := simulatedTunnel(t)
	s.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2")}
	start := func(response *dataResponse) any {
		t.Helper()
		result, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: boot, Resume: response})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	req := start(nil).(dataRequest)
	proposal := coldProposal{savedSettings: savedSettings{desiredConfig: s.desired(), Kind: vpn.WireGuard}, Fingerprint: strings.Repeat("a", 64)}
	link := start(&dataResponse{Token: req.Token, Cold: &proposal}).(verifiedLink)
	_, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: boot, Resume: &dataResponse{Token: link.Request.Token, Operation: "start", Failure: "settings unreadable"}})
	if err == nil || !strings.Contains(err.Error(), "settings unreadable") {
		t.Fatalf("missing confirmation error: %v", err)
	}
	current, err := simhost.Read()
	if err != nil || current != nil && current.Up && len(current.Device.Peers) > 0 {
		t.Fatalf("unconfirmed grants remained usable: %v", err)
	}
}
