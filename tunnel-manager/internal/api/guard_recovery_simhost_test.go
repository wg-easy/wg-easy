//go:build simhost

package api_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func TestRestorationLiveChange(t *testing.T) {
	for _, change := range []string{"site", "staged-table", "private-key", "mtu", "post-down-mtu", "post-down-table",
		"remove-host", "unchanged", "unmanaged", "default-from-off", "default-after-restore", "default-managed"} {
		t.Run(change, func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			table := "100"
			if change == "unmanaged" || change == "default-from-off" || change == "default-after-restore" {
				table = "off"
			}
			_, restore := waitForPostDownWithTable(t, call, table)
			grants := servingSettings()
			delete(grants, "name")
			grants["routingTable"] = table
			client := grants["clients"].([]message)[0]
			site := []string{"192.0.2.0/24"}
			switch change {
			case "default-managed":
				client["serverAllowedIps"] = []string{"0.0.0.0/0"}
			case "default-after-restore":
				grants["routingTable"] = "auto"
			case "post-down-mtu":
				grants["mtu"] = 1300
			case "post-down-table":
				grants["routingTable"] = "101"
			case "staged-table":
				// Restoration continues serving on 100 even though the saved
				// settings request disabling route management.
				grants["routingTable"] = "off"
				client["serverAllowedIps"] = site
			}
			token := requestToken(t, restore(grants), "grants")
			switch change {
			case "default-from-off", "default-after-restore":
				grants["routingTable"] = "auto"
				client["serverAllowedIps"] = []string{"0.0.0.0/0"}
			case "remove-host", "unmanaged":
				grants["clients"] = []message{}
			case "site":
				client["serverAllowedIps"] = site
			case "staged-table":
				delete(client, "serverAllowedIps")
			case "private-key":
				grants["device"].(message)["privateKey"] = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAE="
			case "mtu":
				grants["mtu"] = 1300
			}
			r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart",
				"resume": message{"token": token, "grants": grants}})
			if !strings.Contains(r.Error, "listen port") || r.Outcome.Generation != network.Restored || !r.Outcome.AccessConfirmed {
				t.Fatalf("lost the original rejection or fresh grants: %+v", r)
			}
			if !r.Outcome.Ready || !r.Outcome.SyncPending || r.Outcome.Next != network.Sync {
				t.Fatalf("restore ignored pending live work: %+v", r)
			}
			token = begin(t, call, "maintain", "serving")
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
				"resume": message{"token": token, "serving": grants}})
			if r.Error != "" || !r.Outcome.Ready || r.Outcome.SyncPending {
				t.Fatalf("live change did not converge: %+v", r)
			}
			if strings.HasPrefix(change, "default-") && (!r.Outcome.RestartRequired || r.Outcome.RestartCause != network.Routing) {
				t.Fatalf("lost the pending default route: %+v", r)
			}
			if change == "mtu" || change == "post-down-mtu" {
				if link, err := simhost.Read(); err != nil || link == nil || link.MTU != 1300 {
					t.Fatalf("maintenance missed the MTU edit: %v", err)
				}
			}
		})
	}
}

func TestRestorationEndpointChange(t *testing.T) {
	for _, change := range []string{"existing", "new"} {
		t.Run(change, func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			_, restore := waitForPostDown(t, call)
			grants := servingSettings()
			delete(grants, "name")
			token := requestToken(t, restore(grants), "grants")
			// PostUp changed SQLite after the restored device was configured.
			clients := grants["clients"].([]message)
			if change == "existing" {
				clients[0]["serverEndpoint"] = "peer.test:51820"
			} else {
				clients = append(clients, pendingPeer())
				grants["clients"] = clients
			}
			key := clients[len(clients)-1]["publicKey"]
			r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart",
				"resume": message{"token": token, "grants": grants}})
			if !r.Outcome.Ready || !r.Outcome.SyncPending || r.Outcome.Next != network.Sync {
				t.Fatalf("restored grants lost the pending endpoint change: %+v", r)
			}
			checkGrantGuards(t, false)
			if err := os.WriteFile(filepath.Join(simhost.Dir, "dns"), []byte("198.51.100.3"), 0600); err != nil {
				t.Fatal(err)
			}
			token = begin(t, call, "maintain", "serving")
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
				"resume": message{"token": token, "serving": grants}})
			link, err := simhost.Read()
			if err != nil || link == nil || len(link.Device.Peers) != len(clients) ||
				r.Error != "" || !r.Outcome.Ready || r.Outcome.SyncPending {
				t.Fatalf("maintenance did not apply the new endpoint: %+v (%v)", r, err)
			}
			for _, peer := range link.Device.Peers {
				if peer.PublicKey.String() == key && peer.Endpoint.String() == "198.51.100.3:51820" {
					return
				}
			}
			t.Fatal("configured endpoint missing after maintenance")
		})
	}
}

func TestRetainedLiveChange(t *testing.T) {
	for _, change := range []string{"mtu", "endpoint", "unchanged"} {
		t.Run(change, func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			s := servingSettings()
			s["mtu"] = 1400
			s["hooks"] = message{"preDown": `echo 51901 > "$WG_TEST_HOST/occupied"`}
			startServing(t, call, s)
			delete(s, "name")
			delete(s, "hooks")
			s["device"].(message)["listenPort"] = 51901
			s["fingerprint"] = strings.Repeat("a", 64)
			token := begin(t, call, "restart", "replacement")
			r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart",
				"resume": message{"token": token, "replacement": s}})
			token = requestToken(t, r, "grants")
			delete(s, "fingerprint")
			switch change {
			case "mtu":
				s["mtu"] = 1300
			case "endpoint":
				s["clients"].([]message)[0]["serverEndpoint"] = "192.0.2.1:51820"
			}
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "restart",
				"resume": message{"token": token, "grants": s}})
			o := r.Outcome
			if !strings.Contains(r.Error, "listen port") || o.Generation != network.Retained || !o.AccessConfirmed || o.Ready || !o.RestartRequired {
				t.Fatalf("lost the PreDown rejection: %+v", r)
			}
			if !o.SyncPending || o.Next != network.Sync {
				t.Fatalf("retained link lost a PreDown edit: %+v", r)
			}
			token = begin(t, call, "maintain", "serving")
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
				"resume": message{"token": token, "serving": s}})
			link, err := simhost.Read()
			if r.Error != "" || r.Outcome.Ready || r.Outcome.SyncPending || !r.Outcome.RestartRequired ||
				err != nil || link == nil || link.Device.ListenPort != 51820 || len(link.Device.Peers) != 1 ||
				link.MTU != s["mtu"] || change == "endpoint" && link.Device.Peers[0].Endpoint.String() != "192.0.2.1:51820" {
				t.Fatalf("maintenance missed the edit or activated the proposal: %+v (%v)", r, err)
			}
		})
	}
}

// IPv4 opens first. If IPv6 fails both during release and while restoring
// the guards, suspension leaves a down link that a grant write cannot raise.
func TestRebuildAfterFailedGuardRelease(t *testing.T) {
	for _, failure := range []string{"before:ip6tables", "after:ip6tables"} {
		t.Run(failure, func(t *testing.T) {
			m := simulatedManager(t)
			call, _ := session(t, m)
			_, restore := waitForPostDown(t, call)
			grants := servingSettings()
			delete(grants, "name")
			token := requestToken(t, restore(grants), "grants")
			checkGrantGuards(t, true)

			fault := filepath.Join(simhost.Dir, "fault")
			if err := os.WriteFile(fault, []byte(failure), 0600); err != nil {
				t.Fatal(err)
			}
			r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart",
				"resume": message{"token": token, "grants": grants}})
			if err := os.Remove(fault); err != nil {
				t.Fatal(err)
			}
			down, err := simhost.Read()
			if err != nil || down == nil || down.Up || strings.Count(r.Error, failure) != 2 || r.Outcome.Ready || r.Outcome.Next != network.Rebuild {
				t.Fatalf("failed guard recovery did not schedule a rebuild of the suspended link: %+v (%v)", r, err)
			}

			token = begin(t, call, "maintain", "rebuild")
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
				"resume": message{"token": token, "serving": grants}})
			token = requestToken(t, r, "grants")
			checkGrantGuards(t, true)
			// The refresh withdraws the peer immediately. The live retry
			// must leave the new port staged.
			grants["device"].(message)["listenPort"] = 51901
			grants["clients"] = []message{}
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
				"resume": message{"token": token, "grants": grants}})
			up, err := simhost.Read()
			if err != nil || up == nil || !up.Up || up.Group == down.Group || up.Device.ListenPort != 51820 || len(up.Device.Peers) != 0 ||
				r.Error != "" || !r.Outcome.RestartRequired || !r.Outcome.StagedOnly || !r.Outcome.SyncPending ||
				!r.Outcome.Ready || !r.Outcome.AccessConfirmed || !m.ServingReady(t.Context(), "wg0") {
				t.Fatalf("maintenance failed to restore the previous listener with current grants: %+v (%v)", r, err)
			}
			checkGrantGuards(t, false)
			token = begin(t, call, "maintain", "serving")
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
				"resume": message{"token": token, "serving": grants}})
			current, err := simhost.Read()
			if err != nil || current == nil || current.Group != up.Group || current.Device.ListenPort != 51820 || len(current.Device.Peers) != 0 ||
				r.Error != "" || !r.Outcome.Ready || !r.Outcome.StagedOnly || r.Outcome.SyncPending {
				t.Fatalf("rebuild retry did not settle on the serving network: %+v (%v)", r, err)
			}
		})
	}
}
