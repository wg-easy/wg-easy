//go:build simhost

package network

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// SQLite selected an active peer. Its deadline passes before the worker
// receives the answer. Only targeted removals may reach the serving link.
func TestStaleServingGrants(t *testing.T) {
	for _, path := range []string{"save", "access", "withdraw", "fallback"} {
		for _, filtering := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-filter=%t", path, filtering), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					m, s := simulatedTunnel(t)
					s.Firewall.Enabled = &filtering
					expiring := simulatedPeer(1, "10.8.0.2", "fd08::2")
					expiring.GrantExpiresAt = time.Now().Add(time.Hour).UnixMilli()
					kept := simulatedPeer(2, "10.8.0.3", "fd08::3", "192.0.2.0/24")
					kept.GrantExpiresAt = time.Now().Add(2 * time.Hour).UnixMilli()
					kept.ServerEndpoint = new("203.0.113.1:51820")
					s.Clients = []ClientSettings{expiring, kept}
					request := ReconcileRequest{Name: "wg0", Intent: save}
					retired := simulatedPeer(3, "10.8.0.4", "fd08::4")
					if path == "withdraw" || path == "fallback" {
						s.Clients = append(s.Clients, retired)
						request.Intent, request.RevokedKeys = revoke, []string{retired.PublicKey}
					}
					StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
					before, err := simhost.Read()
					if err != nil {
						t.Fatal(err)
					}
					export := filepath.Join(simhost.Dir, "wg0.conf")
					original, err := os.ReadFile(export)
					if err != nil {
						t.Fatal(err)
					}

					next, err := m.Reconcile(request)
					if err != nil {
						t.Fatal(err)
					}
					request.RevokedKeys = nil
					response := dataResponse{Token: next.(dataRequest).Token}
					request.Resume = &response
					changed := kept
					changed.ServerEndpoint = new("203.0.113.2:51900")
					changed.PreSharedKey = &expiring.PublicKey
					changed.ServerAllowedIPs = []string{"198.51.100.0/24"}
					s.Clients = []ClientSettings{expiring, changed, simulatedPeer(4, "10.8.0.5", "fd08::5")}
					saved := savedSettings{Settings: s.Settings, Kind: vpn.WireGuard}
					if path == "access" || path == "fallback" {
						response.Failure, response.Invalid = "invalid settings", true
						next, err = m.Reconcile(request)
						if err != nil || next.(dataRequest).Kind != requestGrants {
							t.Fatalf("expected fallback grants: %v", err)
						}
						response = dataResponse{Token: next.(dataRequest).Token, Grants: &saved}
					} else {
						response.Serving = &saved
					}
					time.Sleep(time.Hour)
					_, err = m.Reconcile(request)
					if !errors.Is(err, ErrStaleSnapshot) {
						t.Fatalf("expected stale snapshot: %v", err)
					}
					live, err := simhost.Read()
					if err != nil || live == nil || !live.Up || len(live.Device.Peers) != 1 || !reflect.DeepEqual(live.Device.Peers[0], before.Device.Peers[1]) {
						t.Fatalf("stale snapshot did not remove only expired and revoked keys: %v", err)
					}
					if current, err := os.ReadFile(export); err != nil || !bytes.Equal(current, original) {
						t.Fatalf("stale snapshot replaced export: %v", err)
					}
					o := m.Outcome("wg0")
					if o.Next != Sync || !o.SyncPending || o.Ready == filtering {
						t.Fatalf("expected a fresh sync with filtered traffic guarded: %+v", o)
					}
					if request.Intent == revoke {
						want := fmt.Sprintf("%x", sha256.Sum256([]byte("removed\n"+retired.PublicKey)))
						if !o.AccessConfirmed || o.AccessProof == nil || o.AccessProof.Kind != "removed" || o.AccessProof.Fingerprint != want {
							t.Fatalf("incidental expiry changed the requested proof: %+v", o)
						}
					} else if o.AccessConfirmed {
						t.Fatal("confirmed stale peer set")
					}
					if filtering {
						checkPacketGuards(t)
					}

					s.Clients = []ClientSettings{changed}
					next, err = m.Reconcile(ReconcileRequest{Name: "wg0", Intent: maintain})
					if err != nil || next.(dataRequest).Kind != requestServing {
						t.Fatalf("expected fresh settings: %v", err)
					}
					saved.Settings = s.Settings
					response = dataResponse{Token: next.(dataRequest).Token, Serving: &saved}
					_, err = m.Reconcile(ReconcileRequest{Name: "wg0", Intent: maintain, Resume: &response})
					if o := m.Outcome("wg0"); err != nil || !o.Ready || !o.AccessConfirmed || o.SyncPending {
						t.Fatalf("fresh sync failed: %+v (%v)", o, err)
					}
					if filtering {
						checkReleasedGuards(t)
					}
				})
			})
		}
	}
}

// SQLite committed a withdrawal, then both processes died before the first
// revoke request. The inherited link still has the old published grants.
func TestRecoverPublishedWithdrawal(t *testing.T) {
	for _, tc := range []struct {
		name, fault, iface              string
		filtering, restart, interrupted bool
	}{
		{name: "published", iface: "wg0"},
		{name: "renamed", iface: "wg1", filtering: true},
		{name: "restart-after-failure", fault: "before:peers", iface: "wg0", filtering: true, restart: true},
		{name: "retry-lost-write", fault: "after:peers", iface: "wg0"},
		{name: "after-PreDown", iface: "wg0", interrupted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, s := simulatedTunnel(t)
			t.Setenv("WG_TEST_HOST", simhost.Dir)
			s.Firewall.Enabled = &tc.filtering
			s.Hooks.PreDown = `cp "$WG_TEST_HOST/link.json" "$WG_TEST_HOST/at-hook" && cp "$CONFIG_FILE" "$WG_TEST_HOST/pre.conf"`
			if tc.interrupted {
				s.Hooks.PreDown += ` && echo lookup > "$WG_TEST_HOST/fault"`
			}
			s.Hooks.PostDown = `cp "$CONFIG_FILE" "$WG_TEST_HOST/post.conf"`
			retired := simulatedPeer(1, "10.8.0.2", "fd08::2")
			retired.ServerEndpoint = new("203.0.113.1:51820")
			kept := simulatedPeer(2, "10.8.0.3", "fd08::3", "10.8.0.0/24")
			kept.Name = "retained"
			s.Clients = []ClientSettings{retired, kept}
			StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
			fault := filepath.Join(simhost.Dir, "fault")
			if tc.interrupted {
				// PreDown completed before the edit. Only PostDown is pending.
				if err := m.Stop("wg0"); err == nil || !strings.Contains(err.Error(), "lookup") {
					t.Fatalf("expected interruption after PreDown: %v", err)
				}
				if err := os.Remove(fault); err != nil {
					t.Fatal(err)
				}
				// The pinned PostDown file still needs syntax checks after PreDown.
				path := filepath.Join(simhost.Dir, ".wg-easy", "down-configs", "wg0.conf")
				file, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				const label = "# Client: retained"
				_, block, found := strings.Cut(string(file), label)
				if !found {
					t.Fatal("missing retained peer in pinned configuration")
				}
				input := string(file) + label + strings.Replace(block, "10.8.0.0/24", "broken", 1) +
					label + strings.TrimSuffix(block, "\n") + "Endpoint = broken\n\n"
				if err := os.WriteFile(path, []byte(input), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.owner.Close(); err != nil {
				t.Fatal(err)
			}
			fresh := NewManager(simhost.Dir)
			defer fresh.Close()
			req := ReconcileRequest{Name: tc.iface, Intent: maintain, RevokedKeys: []string{retired.PublicKey}}
			if tc.fault != "" {
				if err := os.WriteFile(fault, []byte(tc.fault), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := fresh.Reconcile(req); !errors.Is(err, ErrAccessPending) || !strings.Contains(err.Error(), tc.fault) || fresh.Outcome(req.Name).AccessProof != nil {
					t.Fatalf("expected unconfirmed removal after %s: %v", tc.fault, err)
				}
				if err := os.Remove(fault); err != nil {
					t.Fatal(err)
				}
				if link, err := simhost.Read(); err != nil || link == nil || link.Up {
					t.Fatalf("failed removal did not suspend the link: %v", err)
				}
				if _, err := os.Stat(filepath.Join(simhost.Dir, "at-hook")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("PreDown ran before withdrawal: %v", err)
				}
				if tc.filtering {
					checkPacketGuards(t)
				}
				if tc.restart {
					req = ReconcileRequest{Name: tc.iface, Intent: restart}
				}
			}
			result, err := fresh.Reconcile(req)
			if err != nil {
				t.Fatal(err)
			}
			if req.Intent == restart {
				if data, ok := result.(dataRequest); !ok || data.Kind != requestCold {
					t.Fatalf("expected cold startup after retry: %v", result)
				}
			} else if o := fresh.Outcome(req.Name); o.Generation != Absent || o.AccessProof == nil || o.AccessProof.Kind != "removed" {
				t.Fatalf("missing proof after recovery: %+v", o)
			}
			read := func(name string) []byte {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(simhost.Dir, name))
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			configs := []string{"post.conf"}
			if !tc.interrupted {
				var link simhost.Link
				if err := json.Unmarshal(read("at-hook"), &link); err != nil {
					t.Fatal(err)
				}
				if len(link.Device.Peers) != 1 || link.Device.Peers[0].PublicKey.String() != kept.PublicKey {
					t.Error("PreDown did not observe just the surviving peer")
				}
				configs = append(configs, "pre.conf")
			}
			for _, name := range configs {
				data := read(name)
				if bytes.Contains(data, []byte(retired.PublicKey)) || bytes.Count(data, []byte(kept.PublicKey)) != 1 {
					t.Errorf("%s did not retain only the surviving peer", name)
				}
			}
			if !bytes.Contains(read(".wg-easy/go-learned-"+req.Name), []byte(*retired.ServerEndpoint)) {
				t.Error("lost the final endpoint before withdrawal")
			}
		})
	}
}

// EOF can arrive after the manager accepts the revoke but before SQLite
// supplies the remaining grants. Close can then run the hooks itself.
func TestPendingWithdrawalAtDisconnect(t *testing.T) {
	for _, reenable := range []bool{false, true} {
		t.Run(fmt.Sprintf("reenable=%t", reenable), func(t *testing.T) {
			m, s := simulatedTunnel(t)
			t.Setenv("WG_TEST_HOST", simhost.Dir)
			s.Hooks.PreDown = `cp "$CONFIG_FILE" "$WG_TEST_HOST/pre.conf"`
			peer := simulatedPeer(1, "10.8.0.2", "fd08::2")
			s.Clients = []ClientSettings{peer}
			_, disconnect, end := m.OpenSession()
			StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
			if reenable {
				// A live manager can finish the withdrawal and verify a new grant.
				disabled := s
				disabled.Clients = []ClientSettings{}
				if err := m.Revoke("wg0", disabled, peer.PublicKey); err != nil {
					t.Fatal(err)
				}
				if err := m.ApplySettings("wg0", s); err != nil {
					t.Fatal(err)
				}
			} else {
				result, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: revoke, RevokedKeys: []string{peer.PublicKey}})
				if data, ok := result.(dataRequest); err != nil || !ok || data.Kind != requestServing {
					t.Fatalf("expected serving settings request: %v", err)
				}
			}
			disconnect()
			end()
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(simhost.Dir, "pre.conf"))
			if err != nil || bytes.Contains(data, []byte(peer.PublicKey)) != reenable {
				t.Fatalf("shutdown hook received the wrong grant after disconnect: %v", err)
			}
		})
	}
}

func TestWithdrawalAfterLinkDeletion(t *testing.T) {
	m, s := simulatedTunnel(t)
	t.Setenv("WG_TEST_HOST", simhost.Dir)
	s.Firewall.Enabled = new(true)
	s.Hooks.PreDown = `echo before:ip6tables > "$WG_TEST_HOST/fault"`
	s.Hooks.PostDown = `cp "$CONFIG_FILE" "$WG_TEST_HOST/post.conf"`
	peer := simulatedPeer(1, "10.8.0.2", "fd08::2")
	s.Clients = []ClientSettings{peer}
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
	send := func(intent Intent, keys []string, response *dataResponse) (any, error) {
		return m.Reconcile(ReconcileRequest{Name: "wg0", Intent: intent, RevokedKeys: keys, Resume: response})
	}
	first, err := send(restart, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Device.ListenPort++
	proposed := restartProposal{coldProposal: s.fixtureProposal(vpn.WireGuard)}
	_, err = send(restart, nil, &dataResponse{Token: first.(dataRequest).Token, Replacement: &proposed})
	if err == nil || !strings.Contains(err.Error(), "before:ip6tables") || m.generation("wg0").cleanup == nil {
		t.Fatalf("expected interruption before PostDown: %v, %+v", err, m.Outcome("wg0"))
	}
	if err := os.Remove(filepath.Join(simhost.Dir, "fault")); err != nil {
		t.Fatal(err)
	}
	keys := []string{peer.PublicKey}
	result, err := send(revoke, keys, nil)
	if req, ok := result.(dataRequest); err != nil || !ok || req.Kind != requestGrants {
		t.Fatalf("expected grants after interrupted cleanup: %v", err)
	}
	s.Clients = []ClientSettings{}
	_, err = send(revoke, nil, &dataResponse{Token: result.(dataRequest).Token, Grants: &savedSettings{Settings: s.Settings, Kind: vpn.WireGuard}})
	if !errors.Is(err, ErrAccessPending) || m.Outcome("wg0").AccessProof != nil {
		t.Fatalf("confirmed removal with unfiltered PostDown pending: %v", err)
	}
	_, err = send(maintain, keys, nil)
	if err != nil || m.Outcome("wg0").AccessProof == nil {
		t.Fatalf("missing proof after removal: %v, %+v", err, m.Outcome("wg0"))
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(simhost.Dir, "post.conf"))
	if err != nil || bytes.Contains(data, []byte(peer.PublicKey)) {
		t.Fatalf("PostDown retained a key after removal was confirmed: %v", err)
	}
}

// A hook can feed CONFIG_FILE back to the device before the next maintenance
// pass. Only the original blocks for surviving peers may reach either hook.
func TestWithdrawalDownConfig(t *testing.T) {
	for _, path := range []string{"public", "private", "already-absent", "interrupted", "interrupted-revoke", "interrupted-gone"} {
		t.Run(path, func(t *testing.T) {
			m, s := simulatedTunnel(t)
			t.Setenv("WG_TEST_HOST", simhost.Dir)
			s.Hooks.PreDown = `cp "$CONFIG_FILE" "$WG_TEST_HOST/at-hook"`
			s.Hooks.PostDown = `cp "$CONFIG_FILE" "$WG_TEST_HOST/post.conf"`
			expired := simulatedPeer(1, "10.8.0.2", "fd08::2")
			kept := simulatedPeer(2, "10.8.0.3", "fd08::3", "192.0.2.0/24", "203.0.113.7")
			kept.PreSharedKey = &expired.PublicKey
			kept.Name = "retained"
			retired := simulatedPeer(3, "10.8.0.4", "fd08::4")
			s.Clients = []ClientSettings{expired, kept, retired}
			StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
			public := filepath.Join(simhost.Dir, "wg0.conf")
			down := filepath.Join(simhost.Dir, ".wg-easy", "down-configs")
			read := func(file string) string {
				t.Helper()
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			original := read(public)
			if path == "public" {
				if err := os.Chmod(public, 0640); err != nil {
					t.Fatal(err)
				}
			}
			if path == "private" {
				s.Device.ListenPort++
				if err := m.ApplySettings("wg0", s); err != nil {
					t.Fatalf("stage port: %v", err)
				}
				original = read(filepath.Join(down, "wg0.conf"))
			}
			header, _, _ := strings.Cut(original, "# Client: ")
			_, survivor, _ := strings.Cut(original, "# Client: retained")
			survivor, _, _ = strings.Cut(survivor, "# Client: ")
			want := header + "# Client: retained" + survivor
			before := read(public)
			if path == "already-absent" {
				link, err := simhost.Read()
				if err != nil {
					t.Fatal(err)
				}
				link.Device.Peers = link.Device.Peers[1:2]
				if err := link.Write(); err != nil {
					t.Fatal(err)
				}
			}
			interrupted := strings.HasPrefix(path, "interrupted")
			if interrupted {
				// Leave the stale file in place, but fail the directory check.
				if err := os.Chmod(down, 0710); err != nil {
					t.Fatal(err)
				}
			}
			if path == "interrupted-revoke" {
				s.Clients = []ClientSettings{kept}
			} else {
				expired.GrantExpiresAt = time.Now().UnixMilli()
				kept.ServerAllowedIPs = []string{"198.51.100.0/24"}
				s.Clients = []ClientSettings{expired, kept, simulatedPeer(4, "10.8.0.5", "fd08::5")}
			}
			err := m.Revoke("wg0", s, retired.PublicKey)
			if err == nil || path != "interrupted-revoke" && !errors.Is(err, ErrStaleSnapshot) {
				t.Fatalf("expected a pending update: %v", err)
			}
			if read(public) != before {
				t.Fatal("withdrawal replaced public settings")
			}
			if interrupted {
				if !strings.Contains(err.Error(), "unsafe hook recovery") {
					t.Fatalf("private snapshot fault did not fire: %v", err)
				}
				if err := m.Close(); err == nil || !strings.Contains(err.Error(), "unsafe hook recovery") {
					t.Fatalf("expected blocked teardown: %v", err)
				}
				if err := os.Chmod(down, 0700); err != nil {
					t.Fatal(err)
				}
				if path == "interrupted-gone" {
					if err := simhost.Remove(); err != nil {
						t.Fatal(err)
					}
					want = header
				}
				recoverAfterPublisherLoss(t)
			} else {
				if snapshot, err := os.ReadFile(filepath.Join(down, "wg0.conf")); err != nil || string(snapshot) != want {
					t.Errorf("withdrawal left an incorrect shutdown snapshot: %v", err)
				}
				if err := m.Close(); err != nil {
					t.Fatal(err)
				}
			}
			for _, hook := range []string{"at-hook", "post.conf"} {
				if read(filepath.Join(simhost.Dir, hook)) != want {
					t.Errorf("%s received stale peers or changed settings", hook)
				}
			}
		})
	}
}

func TestShutdownFiltersPrivatePeerBlocks(t *testing.T) {
	m, s := simulatedTunnel(t)
	t.Setenv("WG_TEST_HOST", simhost.Dir)
	s.Hooks.PreDown = `cp "$CONFIG_FILE" "$WG_TEST_HOST/at-hook"`
	kept := simulatedPeer(1, "10.8.0.2", "fd08::2", "192.0.2.0/24")
	kept.Name = "retained"
	kept.ServerEndpoint = new("203.0.113.1:51820")
	other := simulatedPeer(2, "10.8.0.3", "fd08::3")
	other.Name = "stale"
	other.PreSharedKey = &kept.PublicKey
	s.Clients = []ClientSettings{kept, other}
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)

	path := filepath.Join(simhost.Dir, ".wg-easy", "down-configs", "wg0.conf")
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want, stale, found := strings.Cut(string(file), "# Client: stale")
	if !found || !strings.Contains(want, "# Client: retained") {
		t.Fatal("missing peer blocks in shutdown snapshot")
	}
	// Include stale credentials and grants as well as malformed copies
	// that decode to the same bytes as the current device keys.
	public, shared := other.PublicKey, *other.PreSharedKey
	input := want
	for _, edit := range [][2]string{
		{"PublicKey = ", ""}, {"PresharedKey = ", ""},
		{public, " " + public}, {shared, shared + " "},
		{public, public[:42] + "B="}, {shared, shared + "\r"},
		{shared, public}, {"10.8.0.3/32", "10.8.0.2/32"},
		{"\n\n", "\nEndpoint = broken\n\n"},
		{"\n\n", "\nPublicKey = " + public + "\n\n"},
	} {
		block := strings.Replace(stale, edit[0], edit[1], 1)
		if block == stale {
			t.Fatalf("missing field %q", edit[0])
		}
		input += "# Client: stale" + block
	}
	if err := os.WriteFile(path, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(simhost.Dir, "at-hook")); err != nil || string(got) != want {
		t.Fatalf("PreDown did not receive just the intact verified peer: %v", err)
	}
}

func TestPostDownKeepsRemovedPrivatePath(t *testing.T) {
	for _, published := range []bool{false, true} {
		t.Run(fmt.Sprintf("published=%t", published), func(t *testing.T) {
			m, s := simulatedTunnel(t)
			t.Setenv("WG_TEST_HOST", simhost.Dir)
			s.Hooks.PreDown = `echo "$CONFIG_FILE" >> "$WG_TEST_HOST/paths" && rm "$CONFIG_FILE" && echo lookup > "$WG_TEST_HOST/fault"`
			s.Hooks.PostDown = `test ! -e "$CONFIG_FILE" && echo "$CONFIG_FILE" >> "$WG_TEST_HOST/paths"`
			s.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2")}
			if published {
				StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
				s.Clients[0].GrantExpiresAt = time.Now().UnixMilli()
				if err := m.ApplySettings("wg0", s); !errors.Is(err, ErrStaleSnapshot) {
					t.Fatal(err)
				}
			} else {
				unconfirmedStart(t, m, s)
			}
			if err := m.Stop("wg0"); err == nil || !strings.Contains(err.Error(), "lookup") {
				t.Fatalf("expected interruption after PreDown: %v", err)
			}
			if err := os.Remove(filepath.Join(simhost.Dir, "fault")); err != nil {
				t.Fatal(err)
			}
			s.Device.ListenPort = 51901
			if err := m.SaveHeldConfig("wg0", s.Settings); err != nil {
				t.Fatal(err)
			}
			if file, err := os.ReadFile(filepath.Join(simhost.Dir, "wg0.conf")); err != nil || !strings.Contains(string(file), "ListenPort = 51901") {
				t.Fatalf("expected a changed public export: %v", err)
			}
			if err := m.owner.Close(); err != nil {
				t.Fatal(err)
			}
			recoverAfterPublisherLoss(t)
			file, err := os.ReadFile(filepath.Join(simhost.Dir, "paths"))
			path := filepath.Join(simhost.Dir, ".wg-easy", "down-configs", "wg0.conf")
			if err != nil || string(file) != path+"\n"+path+"\n" {
				t.Fatalf("shutdown changed paths or replayed a hook: %q, %v", file, err)
			}
		})
	}
}

func TestStaleGrantWithdrawalFailure(t *testing.T) {
	for _, fault := range []string{"before:peers", "before:ip6tables", "read-device"} {
		t.Run(fault, func(t *testing.T) {
			m, s := simulatedTunnel(t)
			s.Firewall.Enabled = new(fault == "before:ip6tables")
			s.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2")}
			StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
			if fault == "read-device" {
				// Observing existing default owners can fail during planning,
				// before the worker reaches the serving write.
				s.RoutingTable = "auto"
				s.Clients[0].ServerAllowedIPs = []string{"0.0.0.0/0"}
			}
			path := filepath.Join(simhost.Dir, "fault")
			if err := os.WriteFile(path, []byte(fault), 0600); err != nil {
				t.Fatal(err)
			}
			s.Clients[0].GrantExpiresAt = time.Now().UnixMilli()
			err := m.ApplySettings("wg0", s)
			if clear := os.Remove(path); clear != nil {
				t.Fatal(clear)
			}
			if !errors.Is(err, ErrAccessPending) || !errors.Is(err, ErrStaleSnapshot) || !strings.Contains(err.Error(), fault) {
				t.Fatalf("unverified expiry did not report failure: %v", err)
			}
			if o := m.Outcome("wg0"); o.Terminal == nil || o.Terminal.Scope != "live" || o.Next != Rebuild || o.Ready || o.AccessConfirmed {
				t.Fatalf("unverified expiry did not require a rebuild: %+v", o)
			}
			if link, err := simhost.Read(); err != nil || link == nil || link.Up {
				t.Fatalf("unverified expiry left the link up: %v", err)
			}
			s.Clients = []ClientSettings{}
			if err := m.Maintain("wg0", s); err != nil || !m.ServingReady(t.Context(), "wg0") {
				t.Fatalf("failed to restore after expiry: %v", err)
			}
		})
	}
}

func TestGrantExpiresBeforeLiveExport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, s := simulatedTunnel(t)
		s.Hooks.PostDown = "true"
		retired := simulatedPeer(2, "10.8.0.3", "fd08::3")
		changed := simulatedPeer(3, "10.8.0.4", "fd08::4", "192.0.2.0/24")
		s.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2"), changed, retired}
		s.Clients[0].GrantExpiresAt = time.Now().Add(time.Hour).UnixMilli()
		s.MTU = 1300
		StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
		m.writeMTU = func(link *Status, mtu int) error {
			time.Sleep(time.Hour)
			return m.setMTU(link, mtu)
		}
		s.MTU = 1400
		s.Clients = s.Clients[:2]
		s.Clients[1].ServerAllowedIPs = nil
		if err := m.Maintain("wg0", s, retired.PublicKey); !errors.Is(err, ErrStaleSnapshot) {
			t.Fatalf("accepted expiry during a live update: %v", err)
		}
		if link, err := simhost.Read(); err != nil || link == nil || !link.Up || link.MTU != 1400 || len(link.Device.Peers) != 1 || len(link.Device.Peers[0].AllowedIPs) != 2 {
			t.Fatalf("late expiry did not withdraw the peer after the MTU write: %v", err)
		}
		if file, err := os.ReadFile(filepath.Join(simhost.Dir, "wg0.conf")); err != nil || !strings.Contains(string(file), "MTU = 1300\n") {
			t.Fatalf("expired update replaced the original export: %v", err)
		}
		if file, err := os.ReadFile(filepath.Join(simhost.Dir, ".wg-easy", "down-configs", "wg0.conf")); err != nil || strings.Contains(string(file), "[Peer]") || !strings.Contains(string(file), "MTU = 1300\n") {
			t.Fatalf("shutdown snapshot missed a withdrawal before late expiry: %v", err)
		}
	})
}
