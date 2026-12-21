//go:build simhost

package api_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func TestEmptyRestorationAwaitsRefresh(t *testing.T) {
	m := simulatedManager(t)
	call, _ := session(t, m)
	_, restore := waitForPostDown(t, call)
	token := requestToken(t, restore(nil), "grants")
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart",
		"resume": message{"token": token, "failure": "refresh failed"}})
	if !strings.Contains(r.Error, "refresh failed") || !r.Outcome.SyncPending || r.Outcome.Ready || m.ServingReady(t.Context(), "wg0") {
		t.Fatalf("published an empty restoration before refresh: %+v", r)
	}
	// A later snapshot can include the first peer.
	grants := servingSettings()
	delete(grants, "name")
	token = begin(t, call, "maintain", "serving")
	r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
		"resume": message{"token": token, "serving": grants}})
	if r.Error != "" || !r.Outcome.AccessConfirmed || !r.Outcome.Ready || !m.ServingReady(t.Context(), "wg0") {
		t.Fatalf("did not confirm the refreshed generation: %+v", r)
	}
}

func TestRestorationRejectsUnexpectedPeer(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	_, restore := waitForPostDown(t, call)
	grants := servingSettings()
	delete(grants, "name")
	grants["clients"] = []message{}
	// No initial peers means no packet guard. PostUp can still add a peer.
	grants["hooks"] = message{
		"postUp":  `cd "$WG_TEST_HOST" && sed -E 's/"Peers":(null|\[\])/"Peers":[{"PublicKey":[5]}]/' link.json > changed && mv changed link.json`,
		"preDown": `cp "$WG_TEST_HOST/link.json" "$WG_TEST_HOST/down.json"`,
	}
	if r := restore(grants); !strings.Contains(r.Error, "peer grants differ") {
		t.Fatalf("expected verification to reject the extra peer: %+v", r)
	}
	if down := observedPreDown(t); len(down.Device.Peers) != 0 {
		t.Fatal("PreDown saw a peer installed by PostUp")
	}
}

func observedPreDown(t *testing.T) simhost.Link {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(simhost.Dir, "down.json"))
	if err != nil {
		t.Fatal(err)
	}
	var down simhost.Link
	if err := json.Unmarshal(raw, &down); err != nil {
		t.Fatal(err)
	}
	return down
}

// Restoration runs PostUp with guarded peers. Only a fresh grant read
// after that hook can authorize keeping them in the shutdown snapshot.
func TestRestorationWithdrawal(t *testing.T) {
	for _, filtering := range []bool{false, true} {
		for _, action := range []string{"confirmed", "retry", "retry-disabled", "close", "inherited", "lost-refresh", "blocked-snapshot"} {
			t.Run(fmt.Sprintf("filter=%t-%s", filtering, action), func(t *testing.T) {
				m := simulatedManager(t)
				call, end := session(t, m)
				previous, restore := waitForPostDown(t, call)
				grants := servingSettings()
				delete(grants, "name")
				grants["device"].(message)["listenPort"] = 51901
				grants["firewall"] = message{"enabled": filtering}
				grants["hooks"] = message{
					"postUp":  `grep -Fx '[Peer]' "$CONFIG_FILE" >/dev/null`,
					"preDown": `cp "$WG_TEST_HOST/link.json" "$WG_TEST_HOST/down.json" && cp "$CONFIG_FILE" "$WG_TEST_HOST/down.conf"`,
				}
				token := requestToken(t, restore(grants), "grants")
				link, err := simhost.Read()
				if err != nil || link == nil || link.Group == previous.Group || link.Device.ListenPort != 51820 || len(link.Device.Peers) != 1 {
					t.Fatalf("expected a restored peer on the original port: %v", err)
				}
				checkGrantGuards(t, true)

				want := 0
				if action == "blocked-snapshot" {
					// PostUp revoked the client, but the verified replacement
					// for its private hook file cannot be written.
					dir := filepath.Join(simhost.Dir, ".wg-easy", "down-configs")
					if err := os.Rename(dir, dir+".held"); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(dir, nil, 0600); err != nil {
						t.Fatal(err)
					}
					grants["clients"] = []message{}
					r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": token, "grants": grants}})
					if err := os.Remove(dir); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(dir+".held", dir); err != nil {
						t.Fatal(err)
					}
					after, err := simhost.Read()
					if err != nil || after == nil || len(after.Device.Peers) != 0 || !r.Outcome.SyncPending {
						t.Fatalf("expected a revoked peer and pending export: %+v (%v)", r, err)
					}
					// Recovery rechecks the file independently. Inspect the
					// guards here before that second check can hide a failure.
					if r.Outcome.Ready {
						t.Fatal("released access before securing the shutdown snapshot")
					}
					checkGrantGuards(t, true)
				} else if action != "lost-refresh" {
					answer := message{"token": token, "failure": "refresh failed"}
					if action == "confirmed" {
						answer = message{"token": token, "grants": grants}
						want = 1
					}
					r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": answer})
					if r.Outcome.Generation != network.Restored || !strings.Contains(r.Error, "listen port") || r.Outcome.Ready != (want == 1) {
						t.Fatalf("unexpected restoration result: %+v", r)
					}
					checkGrantGuards(t, want == 0)
				}
				if action == "retry" || action == "retry-disabled" {
					if action == "retry-disabled" {
						grants["clients"] = []message{}
					}
					want = len(grants["clients"].([]message))
					next := begin(t, call, "maintain", "serving")
					r := call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain", "resume": message{"token": next, "serving": grants}})
					if r.Error != "" || !r.Outcome.Ready || !r.Outcome.AccessConfirmed {
						t.Fatalf("retry failed: %+v", r)
					}
					checkGrantGuards(t, false)
				}
				end()
				if action == "inherited" || action == "blocked-snapshot" {
					m = inheritRestoration(t, m)
				}
				if err := m.Close(); err != nil {
					t.Fatal(err)
				}

				down := observedPreDown(t)
				if down.Group != link.Group {
					t.Fatal("PreDown missed the restored generation")
				}
				conf, err := os.ReadFile(filepath.Join(simhost.Dir, "down.conf"))
				if err != nil || !strings.Contains(string(conf), "ListenPort = 51820") {
					t.Fatalf("PreDown lost the restored port: %v", err)
				}
				if peers, entries := len(down.Device.Peers), strings.Count(string(conf), "\n[Peer]"); peers != want || entries != want {
					t.Fatalf("PreDown observed %d device peers and %d config peers, want %d", peers, entries, want)
				}
			})
		}
	}
}

// Interrupt shutdown before it can touch the peers and recover the same link.
func inheritRestoration(t *testing.T, m *network.Manager) *network.Manager {
	t.Helper()
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("lookup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err == nil || !strings.Contains(err.Error(), "lookup") {
		t.Fatalf("expected interrupted teardown: %v", err)
	}
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	fresh := network.NewManager(simhost.Dir)
	call, end := session(t, fresh)
	begin(t, call, "boot", "cold")
	end()
	return fresh
}
