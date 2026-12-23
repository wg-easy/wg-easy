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

func TestMaintenanceResumesInterruptedRestoration(t *testing.T) {
	for _, phase := range []string{"creating", "post-up"} {
		t.Run(phase, func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			previous, resume := waitForPostDown(t, call)
			grants := servingSettings()
			delete(grants, "name")
			grants["device"].(message)["listenPort"] = 51901
			var failed *simhost.Link
			if phase == "creating" {
				interruptRestorationCreation(t, resume)
			} else {
				failed = interruptRestorationPostUp(t, previous, resume, grants)
			}

			token := begin(t, call, "maintain", "rebuild")
			r := call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain", "resume": message{"token": token, "serving": grants}})
			if r.Error != "" {
				t.Fatalf("maintenance could not resume interrupted restoration: %s", r.Error)
			}
			token = requestToken(t, r, "grants")
			if failed != nil {
				if down := observedPreDown(t); down.Group != failed.Group || len(down.Device.Peers) != 0 {
					t.Fatal("did not withdraw the interrupted restoration's grants before PreDown")
				}
				checkGrantGuards(t, true)
			}
			grants["clients"] = []message{}
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain", "resume": message{"token": token, "grants": grants}})
			if r.Error != "" || !r.Outcome.Ready || !r.Outcome.AccessConfirmed || r.Outcome.RestorePending || r.Outcome.Generation != network.Restored {
				t.Fatalf("maintenance failed to restore the previous listener: %+v", r)
			}
			link, err := simhost.Read()
			if err != nil || link == nil || link.Group == previous.Group || (failed != nil && link.Group == failed.Group) || link.Device.ListenPort != 51820 || len(link.Device.Peers) != 0 {
				t.Fatalf("expected a fresh generation with refreshed grants on the previous port: %v", err)
			}
			checkGrantGuards(t, false)
		})
	}
}

func interruptRestorationPostUp(t *testing.T, previous *simhost.Link, resume func(message) reply, grants message) *simhost.Link {
	t.Helper()
	// PostUp completes, but the next link lookup fails during both
	// verification and cleanup of the unpublished restoration.
	grants["hooks"] = message{
		"postUp":  `if [ ! -e "$WG_TEST_HOST/attempted" ]; then touch "$WG_TEST_HOST/attempted" && echo lookup > "$WG_TEST_HOST/fault"; fi`,
		"preDown": `cp "$WG_TEST_HOST/link.json" "$WG_TEST_HOST/down.json"`,
	}
	r := resume(grants)
	if err := os.Remove(filepath.Join(simhost.Dir, "fault")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Error, "lookup") || r.Outcome.Ready || r.Outcome.InspectionHold || !r.Outcome.RestorePending || r.Outcome.Next != network.Rebuild {
		t.Fatalf("expected an interrupted restoration: %+v", r)
	}
	failed, err := simhost.Read()
	if err != nil || failed == nil || failed.Group == previous.Group || len(failed.Device.Peers) != 1 {
		t.Fatalf("expected the unpublished restoration to survive: %v", err)
	}
	checkGrantGuards(t, true)
	return failed
}

func TestRestorationTracksRenamedGeneration(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	previous, resume := waitForPostDown(t, call)
	grants := servingSettings()
	delete(grants, "name")
	grants["device"].(message)["listenPort"] = 51901
	failed := interruptRestorationPostUp(t, previous, resume, grants)
	failed.Up, failed.Device.Name = false, "renamed"
	if err := failed.Write(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		failed.Device.Name = "wg0"
		if err := failed.Write(); err != nil {
			t.Error(err)
		}
	})
	key := grants["clients"].([]message)[0]["publicKey"].(string)
	grants["clients"] = []message{}
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "revokedKeys": []string{key}})
	token := requestToken(t, r, "grants")
	r = call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "resume": message{"token": token, "grants": grants}})
	if r.Error == "" || r.Outcome.Generation != network.Unknown || r.Outcome.AccessConfirmed || r.Outcome.AccessProof != nil {
		t.Fatalf("confirmed removal on the original link while the restoration was still tracked: %+v", r)
	}
}

func interruptRestorationCreation(t *testing.T, resume func(message) reply) {
	t.Helper()
	// Link creation fails after the intent is journaled. Block removal of
	// that intent so the journal is the only evidence left for maintenance.
	dir := filepath.Join(simhost.Dir, ".wg-easy", "down-configs")
	if err := os.Rename(dir, dir+".held"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("before:create"), 0600); err != nil {
		t.Fatal(err)
	}
	r := resume(nil)
	if !strings.Contains(r.Error, "before:create") || !r.Outcome.RestorePending || r.Outcome.Next != network.Rebuild {
		t.Fatalf("expected a pending restoration: %+v", r)
	}
	journal, err := os.ReadFile(filepath.Join(simhost.Dir, ".wg-easy", "go-hooks-wg0"))
	var record struct{ Phase string }
	if err != nil || json.Unmarshal(journal, &record) != nil || record.Phase != "creating" {
		t.Fatalf("expected an unfinished creation record: %v", err)
	}
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".held", dir); err != nil {
		t.Fatal(err)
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

func TestRestorationExportsOnlyCurrentGrantsBeforeRefresh(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	_, resume := waitForPostDown(t, call)
	grants := servingSettings()
	delete(grants, "name")
	grants["hooks"] = message{"preUp": `grep -E '^(AllowedIPs|Endpoint) =' "$CONFIG_FILE" > "$WG_TEST_HOST/pre-up"`}
	grants["clients"].([]message)[0]["serverAllowedIps"] = []string{"192.0.2.0/24"}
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
	const allowed = "AllowedIPs = 10.8.0.42/32, fd08::2/128, 192.0.2.0/24\n"
	public, err := os.ReadFile(filepath.Join(simhost.Dir, "wg0.conf"))
	if err != nil || !strings.Contains(string(public), allowed) || strings.Contains(string(public), "Endpoint =") {
		t.Fatalf("restoration did not export the current grants: %v", err)
	}
	hook, err := os.ReadFile(filepath.Join(simhost.Dir, "pre-up"))
	if err != nil || string(hook) != allowed {
		t.Fatalf("restoration hook did not receive serving grants: %q (%v)", hook, err)
	}
	link, err := simhost.Read()
	if err != nil || link == nil || len(link.Device.Peers) != 1 || link.Device.Peers[0].Endpoint != nil || len(link.Device.Peers[0].AllowedIPs) != 3 {
		t.Fatalf("restoration did not install the current grants: %v", err)
	}
}
