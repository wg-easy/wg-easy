//go:build simhost

package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	send := func(answer *dataResponse) any {
		t.Helper()
		value, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: boot, Resume: answer})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	s.AddressPlan = strings.Repeat("a", 64)
	proposal := s.fixtureProposal(vpn.WireGuard)
	cold := send(nil).(dataRequest)
	prepare := send(&dataResponse{Token: cold.Token, Cold: &proposal}).(dataRequest)
	link := send(&dataResponse{Token: prepare.Token, Operation: activate, Snapshot: s.AddressPlan}).(verifiedLink)
	if _, err := m.VerifyPublication("wg0", link.Request.Token); err != nil {
		t.Fatal(err)
	}
	return proposal.savedSettings, dataResponse{Token: link.Request.Token, Operation: activate,
		Publication: &publicationResult{AddressPlan: s.AddressPlan, Status: "committed"}}
}

// A committed transaction may be followed by a visible journal rename but
// no durable acknowledgement. Keep both sides of that checkpoint available.
func interruptedPublication(t *testing.T, m *Manager, s Startup) (savedSettings, *state.HookRecord) {
	t.Helper()
	saved, ack := unconfirmedStart(t, m, s)
	ack.Publication = nil
	ack.Failure = "sync failure"
	if _, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: boot, Resume: &ack}); err == nil {
		t.Fatal("expected interrupted acknowledgement")
	}
	runtime := &m.generation("wg0").runtime
	j, err := m.owner.OpenHookJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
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
	record, err := j.Read("wg0")
	if err != nil || record == nil || record.AddressPlan != "" || record.AddressProof != "" {
		t.Fatalf("expected a visible consumed proof: %v", err)
	}
	return saved, record
}

func recoverAfterPublisherLoss(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(simhost.Dir, "at-hook")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected PreDown to wait for recovery: %v", err)
	}
	fresh := NewManager(simhost.Dir)
	defer fresh.Close()
	if err := fresh.Recover("wg0", false); err != nil {
		t.Fatal(err)
	}
}

func TestPublicationBarrier(t *testing.T) {
	for _, tc := range []struct {
		change               string
		corrupt, interrupted bool
	}{
		{change: "link-down"}, {change: "changed-peers"}, {change: "expired"},
		{change: "shutdown"},
		{change: "corrupt-snapshot", corrupt: true},
		{change: "interrupted-shutdown", interrupted: true},
		{change: "corrupt-interrupted-shutdown", corrupt: true, interrupted: true},
		{change: "read-only-shutdown"}, {change: "worker-loss"},
	} {
		change := tc.change
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, s := simulatedTunnel(t)
				t.Setenv("WG_TEST_HOST", simhost.Dir)
				s.Hooks.PreDown = `cp "$WG_TEST_HOST/link.json" "$WG_TEST_HOST/at-hook" && cp "$CONFIG_FILE" "$WG_TEST_HOST/hook.conf"`
				peer := simulatedPeer(1, "10.8.0.2", "fd08::2")
				peer.GrantExpiresAt = time.Now().Add(time.Hour).UnixMilli()
				s.Clients = []ClientSettings{peer}
				_, r := interruptedPublication(t, m, s)
				switch change {
				case "link-down", "changed-peers", "expired":
					p := continuation{reconciliation: reconciliation{Name: "wg0", current: &event{step: inspectJournal}}}
					synced := false
					j, err := m.owner.OpenHookJournal(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					err = m.inspectPublication(&p, j, r, func() error {
						synced = true
						if change == "expired" {
							time.Sleep(time.Hour)
							return nil
						}
						link, err := simhost.Read()
						if err != nil {
							return err
						}
						if change == "link-down" {
							link.Up = false
						} else {
							link.Device.Peers[0].AllowedIPs = nil
						}
						return link.Write()
					})
					j.Release()
					if err != nil || !synced || p.current.published != nil || !p.unpublished {
						t.Fatalf("accepted stale publication after sync: %v", err)
					}
					fallthrough
				case "shutdown":
					if err := m.Close(); err != nil {
						t.Fatal(err)
					}
				case "corrupt-snapshot", "interrupted-shutdown", "corrupt-interrupted-shutdown":
					file := filepath.Join(simhost.Dir, ".wg-easy", "go-learned-wg0")
					fault := filepath.Join(simhost.Dir, "fault")
					if tc.corrupt {
						if err := os.WriteFile(file, []byte("{"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					if tc.interrupted {
						if err := os.WriteFile(fault, []byte("before:peers"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					err := m.Close()
					if tc.corrupt {
						if err == nil || !strings.Contains(err.Error(), "endpoint snapshot for wg0") {
							t.Fatalf("expected shutdown snapshot error: %v", err)
						}
						if err := os.Remove(file); err != nil {
							t.Fatal(err)
						}
					}
					if tc.interrupted {
						if !errors.Is(err, ErrAccessPending) {
							t.Fatalf("expected a pending withdrawal: %v", err)
						}
						if err := os.Remove(fault); err != nil {
							t.Fatal(err)
						}
						recoverAfterPublisherLoss(t)
					}
					if link, err := simhost.Read(); err != nil || link != nil {
						t.Fatalf("expected unpublished link removal: %v", err)
					}
				case "read-only-shutdown":
					// Allow journal reads but block writes before rename.
					dir := filepath.Join(simhost.Dir, ".wg-easy")
					if err := os.Chmod(dir, 0500); err != nil {
						t.Fatal(err)
					}
					err := m.Close()
					if restoreErr := os.Chmod(dir, 0700); restoreErr != nil {
						t.Fatal(restoreErr)
					}
					if err == nil && os.Geteuid() == 0 {
						t.Skip("root can write through read-only directory permissions")
					}
					if !errors.Is(err, os.ErrPermission) {
						t.Fatalf("expected a failed journal write on shutdown: %v", err)
					}
					recoverAfterPublisherLoss(t)
				case "worker-loss":
					// Drop the volume lease without giving teardown a chance to run.
					if err := m.owner.Close(); err != nil {
						t.Fatal(err)
					}
					recoverAfterPublisherLoss(t)
				}
				link, err := os.ReadFile(filepath.Join(simhost.Dir, "at-hook"))
				if err != nil {
					t.Fatal(err)
				}
				var atHook simhost.Link
				if err := json.Unmarshal(link, &atHook); err != nil {
					t.Fatal(err)
				}
				if len(atHook.Device.Peers) != 0 {
					t.Errorf("unconfirmed peers reached PreDown (count %d)", len(atHook.Device.Peers))
				}
				config, err := os.ReadFile(filepath.Join(simhost.Dir, "hook.conf"))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(config), "[Peer]") {
					t.Error("unconfirmed config reached PreDown")
				}
			})
		})
	}
}

func TestPublicationCheckpoint(t *testing.T) {
	for _, mode := range []string{"renamed", "failed-verification", "different-journal", "different-link"} {
		t.Run(mode, func(t *testing.T) {
			m, s := simulatedTunnel(t)
			saved, record := interruptedPublication(t, m, s)
			runtime := &m.generation("wg0").runtime
			before := runtime.record.LinkGroup
			if mode == "different-journal" {
				j, err := m.owner.OpenHookJournal(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				record.PreDown = "true"
				err = j.Save(record, state.HookReady)
				j.Release()
				if err != nil {
					t.Fatal(err)
				}
			}
			if m.ServingReady(t.Context(), "wg0") {
				t.Fatal("ready before durable acknowledgement")
			}
			if mode == "failed-verification" {
				fault := filepath.Join(simhost.Dir, "fault")
				if err := os.WriteFile(fault, []byte("lookup"), 0600); err != nil {
					t.Fatal(err)
				}
				p := continuation{reconciliation: reconciliation{Name: "wg0", current: &event{step: inspectJournal}}}
				if err := m.recoverPublication(&p); err == nil || !strings.Contains(err.Error(), "lookup") || p.current.published != nil || !p.unpublished {
					t.Fatalf("failed verification advanced publication: %v", err)
				}
				if err := os.Remove(fault); err != nil {
					t.Fatal(err)
				}
			} else if mode != "renamed" {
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
				p := continuation{reconciliation: reconciliation{Name: "wg0", current: &event{step: inspectJournal}}}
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
			if err != nil || runtime.record == nil || runtime.record.LinkGroup != before || runtime.record.AddressProof != "" || runtime.record.Unpublished || !m.ServingReady(t.Context(), "wg0") {
				t.Fatalf("did not resume the verified generation: %v", err)
			}
		})
	}
}

func checkPacketGuards(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"iptables", "ip6tables"} {
		rules, err := os.ReadFile(filepath.Join(simhost.Dir, tool))
		if err != nil || strings.Count(string(rules), "wg-easy rebuild wg0") != 4 {
			t.Fatalf("unpublished peers not contained by %s: %v", tool, err)
		}
	}
}

func TestGrantDeadline(t *testing.T) {
	for _, filtering := range []bool{false, true} {
		t.Run(fmt.Sprintf("refresh-filter=%t", filtering), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, s := simulatedTunnel(t)
				s.Firewall.Enabled = &filtering
				peer := simulatedPeer(1, "10.8.0.2", "fd08::2")
				peer.GrantExpiresAt = time.Now().Add(time.Hour).UnixMilli()
				s.Clients = []ClientSettings{peer}
				config, err := s.startConfig("wg0")
				if err != nil {
					t.Fatal(err)
				}
				routes, err := config.routePlan()
				if err != nil {
					t.Fatal(err)
				}
				plan := servingPlan(config, routes)
				if _, err := m.executeStart("wg0", vpn.WireGuard, plan); err != nil {
					t.Fatal(err)
				}
				checkPacketGuards(t)
				g := m.generation("wg0")
				grants := g.accessPolicy(config)
				err = m.updatePeers("wg0", &grants, func(before func(bool) error) error {
					if err := m.applyPeerAccess("wg0", grants, before, false); err != nil {
						return err
					}
					// The device accepted the grant, but confirmation took too long.
					time.Sleep(time.Hour)
					return nil
				})
				if !grantsExpired(grants.deadline) || err == nil || !g.runtime.record.Unpublished || m.Ready(t.Context(), "wg0") {
					t.Fatalf("confirmed expired restoration: %v", err)
				}
				checkPacketGuards(t)
			})
		})
	}
	// A grant can expire after SQLite reads the fingerprint but before the
	// worker receives it. Reject before exporting the proposed listener.
	t.Run("activate", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m, s := simulatedTunnel(t)
			peer := simulatedPeer(1, "10.8.0.2", "fd08::2")
			deadline := time.Now().Add(time.Hour)
			peer.GrantExpiresAt = deadline.UnixMilli()
			s.Clients = []ClientSettings{peer}
			StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
			reply := preparedRestartReply(t, m, s)
			<-time.After(time.Until(deadline))
			if _, err := m.Reconcile(reply); !errors.Is(err, ErrStaleSnapshot) {
				t.Fatalf("expired activation: %v", err)
			}
			if cfg, err := os.ReadFile(filepath.Join(simhost.Dir, "wg0.conf")); err != nil || !strings.Contains(string(cfg), "ListenPort = 51820") {
				t.Fatalf("expired proposal replaced the previous export: %v", err)
			}
			if _, err := m.Reconcile(reply); !errors.Is(err, ErrInvalidReconcile) {
				t.Fatalf("replayed expired activation: %v", err)
			}
		})
	})
	t.Run("acknowledge", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m, s := simulatedTunnel(t)
			peer := simulatedPeer(1, "10.8.0.2", "fd08::2")
			peer.GrantExpiresAt = time.Now().Add(time.Hour).UnixMilli()
			s.Clients = []ClientSettings{peer}
			_, ack := unconfirmedStart(t, m, s)
			checkPacketGuards(t)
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
		serving := simulatedPeer(2, "10.8.0.3", "fd08::3")
		s.Clients = []ClientSettings{serving}
		StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
		if err := os.WriteFile(filepath.Join(simhost.Dir, "occupied"), []byte("51901"), 0600); err != nil {
			t.Fatal(err)
		}
		s.Device.ListenPort = 51901
		peer := simulatedPeer(1, "10.8.0.2", "fd08::2")
		peer.GrantExpiresAt = time.Now().UnixMilli()
		serving.GrantExpiresAt = peer.GrantExpiresAt
		s.Clients = []ClientSettings{peer, serving}
		request, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: restart})
		if err != nil {
			t.Fatal(err)
		}
		snapshot := s.fixtureProposal(vpn.WireGuard)
		response := dataResponse{Token: request.(dataRequest).Token, Replacement: &restartProposal{coldProposal: snapshot}}
		result, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: restart, Resume: &response})
		link, readErr := simhost.Read()
		if readErr != nil || link == nil || !link.Up || len(link.Device.Peers) != 0 {
			t.Fatalf("rejected restart left expired peers on the serving link: %v", readErr)
		}
		refresh, ok := result.(dataRequest)
		if err != nil || !ok || refresh.Kind != requestGrants {
			t.Fatalf("no refresh after stale rejection: %v (%v)", result, err)
		}
		s.Clients = []ClientSettings{}
		fresh := savedSettings{Settings: s.Settings, Kind: vpn.WireGuard}
		_, err = m.Reconcile(ReconcileRequest{Name: "wg0", Intent: restart, Resume: &dataResponse{Token: refresh.Token, Grants: &fresh}})
		if err == nil || !strings.Contains(err.Error(), "address already in use") || !m.ServingReady(t.Context(), "wg0") {
			t.Fatalf("lost port rejection or serving generation: %v", err)
		}
	})
	t.Run("rebuild", func(t *testing.T) {
		m, s := simulatedTunnel(t)
		StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
		peer := simulatedPeer(1, "10.8.0.2", "fd08::2")
		peer.GrantExpiresAt = time.Now().UnixMilli()
		s.Clients = []ClientSettings{peer}
		fault := filepath.Join(simhost.Dir, "fault")
		if err := os.WriteFile(fault, []byte("read-device"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := m.ApplySettings("wg0", s); !errors.Is(err, ErrAccessPending) || !strings.Contains(err.Error(), "read-device") || m.Outcome("wg0").Next != Rebuild {
			t.Fatalf("failed grant check did not suspend the tunnel: %v", err)
		}
		if err := os.Remove(fault); err != nil {
			t.Fatal(err)
		}
		if err := m.Maintain("wg0", s); !errors.Is(err, ErrStaleSnapshot) {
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
	if _, err := m.PrepareRestart("wg0", s); err == nil || !strings.Contains(err.Error(), "ip6tables") {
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
	proposal := s.fixtureProposal(vpn.WireGuard)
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

// A restart without renumbering still waits for a new snapshot after teardown.
func preparedRestartReply(t *testing.T, m *Manager, s Startup) ReconcileRequest {
	t.Helper()
	restartRequest := ReconcileRequest{Name: "wg0", Intent: restart}
	s.Device.ListenPort++
	if _, err := m.runFixture(&restartRequest, vpn.WireGuard, s, requestSnapshot); err != nil {
		t.Fatal(err)
	}
	return restartRequest
}

// Disconnect can cancel a session while the worker still has a reply queued.
func TestCancelledPreparedRestart(t *testing.T) {
	m, s := simulatedTunnel(t)
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
	_, disconnect, end := m.OpenSession()
	defer end()
	restartRequest := preparedRestartReply(t, m, s)
	disconnect()
	if _, err := m.Reconcile(restartRequest); !errors.Is(err, context.Canceled) || m.AwaitingResponse() || m.Outcome("wg0").Operation == activate {
		t.Fatalf("accepted snapshot after cancellation: %v (%+v)", err, m.Outcome("wg0"))
	}
	if link, err := simhost.Read(); err != nil || link != nil {
		t.Fatalf("started cancelled proposal: %v (%v)", link != nil, err)
	}
}
