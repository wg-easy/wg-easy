//go:build simhost

package network

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// PreDown reserves the requested port. The old generation now needs fresh
// grants before opening traffic, even if the new snapshot disables filtering.
func retainedAfterPreDown(t *testing.T, filtering bool) (*Manager, grantSettings) {
	t.Helper()
	m, s := simulatedTunnel(t)
	t.Setenv("WG_TEST_HOST", simhost.Dir)
	s.Hooks.PreDown = `echo 51901 > "$WG_TEST_HOST/occupied"`
	s.Firewall.Enabled = &filtering
	s.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2")}
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
	s.Device.ListenPort = 51901
	request, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: restart})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := coldProposal{savedSettings: savedSettings{desiredConfig: s.desired(), Kind: vpn.WireGuard}, Fingerprint: strings.Repeat("a", 64)}
	answer := dataResponse{Token: request.(dataRequest).Token, Replacement: &restartProposal{coldProposal: snapshot}}
	result, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: restart, Resume: &answer})
	next, ok := result.(dataRequest)
	if err != nil || !ok || next.Kind != requestGrants {
		t.Fatalf("expected a grant refresh after PreDown: %v (%v)", result, err)
	}
	checkPacketGuards(t)
	config, err := s.startConfig("wg0")
	if err != nil {
		t.Fatal(err)
	}
	return m, m.generation("wg0").accessPolicy(config)
}

// Target only the IPv6 release, so recovery can write both families again.
func interruptIPv6Release(t *testing.T, when string) func(error) {
	t.Helper()
	trace := func(name string) []string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(simhost.Dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.FieldsFunc(string(data), func(r rune) bool { return r == '\n' })
	}
	release := []string{"iptables commit", "ip6tables commit"}
	// Selectors use the one-based position in the full attempt log.
	index := len(trace("attempts")) + len(release)
	start := len(trace("effects"))
	fault := fmt.Sprintf("%s:ip6tables@%d", when, index)
	path := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(path, []byte(fault), 0600); err != nil {
		t.Fatal(err)
	}
	if when == "before" {
		release = release[:len(release)-1]
	}
	return func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), fault) {
			t.Fatalf("expected an interrupted guard release at %s: %v", fault, err)
		}
		effects := trace("effects")
		stop := slices.Index(effects, "fault "+fault)
		if stop < start || !slices.Equal(effects[start:stop], release) {
			t.Fatalf("expected completed release writes %v at fault %s, got trace %v", release, fault, effects)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRetainedGrantCommit(t *testing.T) {
	for _, change := range []string{"expiry", "filtered", "late-expiry", "blocked-read", "rename", "partial-release", "lost-release-ack"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, grants := retainedAfterPreDown(t, change == "filtered")
				r := m.generation("wg0").runtime.record
				j, err := m.owner.OpenHookJournal(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer j.Release()
				check := func(guarded bool) {
					t.Helper()
					disk, err := j.Read("wg0")
					if err != nil || disk == nil || disk.GrantGuard != guarded || r.GrantGuard != guarded || disk.Unpublished || r.Unpublished {
						t.Fatalf("expected retained grants with guard=%t on disk and in memory: %v", guarded, err)
					}
					if guarded {
						checkPacketGuards(t)
					} else {
						checkReleasedGuards(t)
					}
				}
				check(true)
				deadline := time.Now().Add(time.Hour).UnixMilli()
				var checkRelease func(error)
				staged := false
				err = m.confirmGrants(j, r, deadline, func(ctx context.Context) error {
					if staged {
						if change == "blocked-read" {
							select {
							case <-ctx.Done():
								return ctx.Err()
							case <-time.After(2 * time.Hour):
								t.Fatal("post-release read outlived the grant deadline")
							}
						}
						if change == "late-expiry" {
							time.Sleep(time.Hour)
						}
						return nil
					}
					staged = true
					// Observe both sides of staging without sleeping in real time.
					check(true)
					files, err := filepath.Glob(filepath.Join(j.Name(), ".go-tmp-*"))
					if err != nil || len(files) != 1 {
						t.Fatalf("expected one staged record before verification: %v", err)
					}
					switch change {
					case "late-expiry", "blocked-read":
						return nil
					case "rename":
						return os.Remove(files[0])
					case "partial-release":
						checkRelease = interruptIPv6Release(t, "before")
					case "lost-release-ack":
						checkRelease = interruptIPv6Release(t, "after")
					default:
						time.Sleep(time.Hour)
					}
					return nil
				})
				switch change {
				case "partial-release", "lost-release-ack":
					if checkRelease == nil {
						t.Fatalf("failed before staging the guard release: %v", err)
					}
					checkRelease(err)
				case "rename":
					if !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("expected a failed rename: %v", err)
					}
				default:
					if !errors.Is(err, ErrStaleSnapshot) {
						t.Fatalf("accepted expired grants after staging: %v", err)
					}
				}
				check(true)
				if err := m.confirmGrantRefresh(r, grants); err != nil {
					t.Fatal(err)
				}
				check(false)
			})
		})
	}
}

func TestRetainedGrantDrift(t *testing.T) {
	m, grants := retainedAfterPreDown(t, false)
	r := m.generation("wg0").runtime.record
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("change-peer-on-release"), 0600); err != nil {
		t.Fatal(err)
	}
	err := m.confirmGrantRefresh(r, grants)
	if err == nil || !strings.Contains(err.Error(), "live peer access") || !r.GrantGuard {
		t.Fatalf("missed a grant change during firewall release: %v", err)
	}
	checkPacketGuards(t)
}

func TestRetainedGrantWorkerLoss(t *testing.T) {
	m, _ := retainedAfterPreDown(t, false)
	// Lose the worker after release, before the final journal rename.
	if err := firewall.ReleaseGuards(t.Context(), "wg0", true); err != nil {
		t.Fatal(err)
	}
	if err := m.owner.Close(); err != nil {
		t.Fatal(err)
	}
	fresh := NewManager(simhost.Dir)
	defer fresh.Close()
	blocked := errors.New("delete blocked")
	steps := lifecycleSteps()
	for i := range steps {
		if steps[i].name == "delete" {
			steps[i].down = func(*teardown) error { return blocked }
		}
	}
	x := teardown{m: fresh, name: "wg0", replacement: "wg0", mode: automaticTeardown}
	if err := x.execute(steps); !errors.Is(err, blocked) {
		t.Fatalf("expected interrupted deletion: %v", err)
	}
	checkPacketGuards(t)
	if err := fresh.Recover("wg0", false); err != nil {
		t.Fatal(err)
	}
	checkReleasedGuards(t)
}

func checkReleasedGuards(t *testing.T) {
	t.Helper()
	for _, table := range []string{"iptables", "ip6tables"} {
		rules, err := os.ReadFile(filepath.Join(simhost.Dir, table))
		if err != nil || strings.Contains(string(rules), "wg-easy rebuild wg0") {
			t.Fatalf("guard cleanup failed for %s: %v", table, err)
		}
	}
}

func TestGrantSession(t *testing.T) {
	for _, change := range []string{"disconnect", "daemon", "expiry", "commit"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Long macOS temporary paths exceed the Unix socket limit.
				if change == "daemon" {
					t.Setenv("TMPDIR", "/tmp")
				}
				m, s := simulatedTunnel(t)
				ctx, disconnect, end := m.OpenSession()
				defer end()
				if change == "daemon" {
					for name, value := range map[string]string{"driver": "userspace", "executable": "daemon"} {
						if err := os.WriteFile(filepath.Join(simhost.Dir, name), []byte(value), 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
				deadline := time.Now().Add(time.Hour).UnixMilli()
				want := context.Canceled
				switch change {
				case "disconnect":
					disconnect()
				case "daemon":
					if err := m.generation("wg0").runtime.daemon.Stop(t.Context()); err != nil {
						t.Fatal(err)
					}
				case "expiry":
					time.Sleep(time.Hour)
					want = ErrStaleSnapshot
				case "commit":
					want = nil
				}
				committed := false
				err := m.commitGrants("wg0", deadline, func() error {
					committed = true
					if m.grantCommit.TryLock() {
						m.grantCommit.Unlock()
						t.Fatal("disconnect can race the grant rename")
					}
					return ctx.Err()
				})
				if !errors.Is(err, want) || committed != (want == nil) {
					t.Fatalf("unexpected grant commit: committed=%t err=%v", committed, err)
				}
			})
		})
	}
}
