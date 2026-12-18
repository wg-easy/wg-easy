//go:build simhost

package api_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func waitForPostDown(t *testing.T, call func(string, message) reply) (*simhost.Link, func(message) reply) {
	t.Helper()
	return waitForPostDownWithTable(t, call, "off")
}

func waitForPostDownWithTable(t *testing.T, call func(string, message) reply, table string) (*simhost.Link, func(message) reply) {
	t.Helper()
	base := message{"name": "wg0", "kind": "wireguard",
		"device":       message{"privateKey": "Hx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8=", "listenPort": 51820},
		"network":      message{"ipv4Cidr": "10.8.0.0/24", "ipv6Cidr": "fd08::/64"},
		"routingTable": table, "firewall": message{"enabled": false},
		"clients": []message{},
		"hooks":   message{"postDown": `echo 51901 > "$WG_TEST_HOST/occupied"`},
	}
	startServing(t, call, base)
	link, err := simhost.Read()
	if err != nil || link == nil {
		t.Fatalf("original tunnel missing: %v", err)
	}
	delete(base, "hooks")
	delete(base, "name")
	base["device"].(message)["listenPort"] = 51901
	base["fingerprint"] = strings.Repeat("a", 64)
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": begin(t, call, "restart", "replacement"), "replacement": base}})
	delete(base, "fingerprint")
	var data struct{ Kind, Token string }
	if err := json.Unmarshal(r.Result, &data); err != nil || data.Kind != "grants" || data.Token == "" || r.Outcome.Generation != network.Absent {
		t.Fatalf("expected a grant request after deletion: %+v", r)
	}
	return link, func(grants message) reply {
		if grants == nil {
			grants = base
		}
		return call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": data.Token, "grants": grants}})
	}
}

func TestRestorationRechecksDepartedGeneration(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	link, resume := waitForPostDown(t, call)
	// The requested name remains free. Its old index and marker are visible
	// under a new name by the time the application answers the grant request.
	link.Device.Name = "renamed"
	if err := link.Write(); err != nil {
		t.Fatal(err)
	}
	r := resume(nil)
	if !strings.Contains(r.Error, "listen port") || r.Outcome.Generation != network.Unknown || r.Outcome.Ready || r.Outcome.AccessConfirmed || !r.Outcome.RestorePending || r.Outcome.Next != network.Rebuild {
		t.Fatalf("unverified departure authorized restoration: %+v", r)
	}
	current, err := simhost.Read()
	if err != nil || current == nil || current.Device.Name != "renamed" || current.Group != link.Group || current.Index != link.Index {
		t.Fatalf("changed a renamed interface: %v", err)
	}
}

func TestRestorationChecksThePreviousPortBeforeCreatingALink(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	_, resume := waitForPostDown(t, call)
	// The competing listener moves while waiting for current permissions.
	if err := os.WriteFile(filepath.Join(simhost.Dir, "occupied"), []byte("51820"), 0600); err != nil {
		t.Fatal(err)
	}
	r := resume(nil)
	if !strings.Contains(r.Error, "listen port") || r.Outcome.Generation != network.Absent || r.Outcome.Ready || !r.Outcome.RestorePending || r.Outcome.Next != network.Rebuild {
		t.Fatalf("restored onto a busy port: %+v", r)
	}
	groups, err := os.ReadFile(filepath.Join(simhost.Dir, "groups"))
	if err != nil || len(groups) != 1 {
		t.Fatalf("created a second generation despite an occupied port: %q (%v)", groups, err)
	}
}

func TestMaintenanceChecksRetiredKeysAcrossRestoration(t *testing.T) {
	for _, conflict := range []string{"rebuild", "grants", "none"} {
		t.Run(conflict, func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			_, resume := waitForPostDown(t, call)
			occupied := filepath.Join(simhost.Dir, "occupied")
			if err := os.WriteFile(occupied, []byte("51820"), 0600); err != nil {
				t.Fatal(err)
			}
			if r := resume(nil); !r.Outcome.RestorePending || r.Outcome.Next != network.Rebuild {
				t.Fatalf("expected a pending restoration: %+v", r)
			}
			if err := os.Remove(occupied); err != nil {
				t.Fatal(err)
			}
			base := servingSettings()
			delete(base, "name")
			peers := base["clients"].([]message)
			retired := peers[0]["publicKey"].(string)
			r := call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain", "revokedKeys": []string{retired}})
			for _, step := range []string{"rebuild", "grants"} {
				token := requestToken(t, r, step)
				base["clients"] = []message{}
				if step == conflict {
					base["clients"] = peers
				}
				field := "serving"
				if step == "grants" {
					field = "grants"
				}
				r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain", "resume": message{"token": token, field: base}})
				if step == conflict {
					if !strings.Contains(r.Error, "pending removal") {
						t.Fatalf("accepted a retired key in %s: %+v", step, r)
					}
					break
				}
			}
			if conflict == "none" {
				if r.Error != "" || !r.Outcome.Ready || !r.Outcome.AccessConfirmed {
					t.Fatalf("fresh restoration failed: %+v", r)
				}
				expectProof(t, r, "removed", retired)
			}
			if link, err := simhost.Read(); err != nil || link != nil && len(link.Device.Peers) != 0 {
				t.Fatalf("unexpected peers after restoration: %v", err)
			}
		})
	}
}

func TestRestorationPreservesRejectedFieldsBeforeRefresh(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	_, resume := waitForPostDown(t, call)
	grants := servingSettings()
	delete(grants, "name")
	grants["hooks"] = message{"preUp": `grep -E '^(AllowedIPs|Endpoint) =' "$CONFIG_FILE" > "$WG_TEST_HOST/pre-up"`}
	grants["exportFields"] = message{"1": message{"endpoint": "bad-address", "invalidSites": []string{"bad-site"}}}
	r := resume(grants)
	token := requestToken(t, r, "grants")
	checkGrantGuards(t, true)
	r = call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": token, "failure": "refresh failed"}})
	if r.Outcome.Ready || !r.Outcome.SyncPending || r.Outcome.AccessConfirmed {
		t.Fatalf("published restoration without fresh grants: %+v", r)
	}
	checkGrantGuards(t, true)
	if !strings.Contains(r.Error, "refresh failed") || r.Outcome.Generation != network.Restored {
		t.Fatalf("expected a failed refresh after restoration: %+v", r)
	}
	public, err := os.ReadFile(filepath.Join(simhost.Dir, "wg0.conf"))
	if err != nil || !strings.Contains(string(public), "Endpoint = bad-address") || !strings.Contains(string(public), "bad-site") {
		t.Fatalf("restoration dropped rejected saved fields: %v", err)
	}
	hook, err := os.ReadFile(filepath.Join(simhost.Dir, "pre-up"))
	if err != nil || string(hook) != "AllowedIPs = 10.8.0.42/32, fd08::2/128\n" {
		t.Fatalf("restoration hook did not receive serving grants: %q (%v)", hook, err)
	}
	link, err := simhost.Read()
	if err != nil || link == nil || len(link.Device.Peers) != 1 || link.Device.Peers[0].Endpoint != nil || len(link.Device.Peers[0].AllowedIPs) != 2 {
		t.Fatalf("restoration used rejected fields on device: %v", err)
	}
}
