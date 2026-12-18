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
	for _, change := range []string{"site", "staged-table", "private-key", "mtu"} {
		t.Run(change, func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			_, restore := waitForPostDownWithTable(t, call, "100")
			grants := servingSettings()
			delete(grants, "name")
			grants["routingTable"], grants["mtu"] = "100", 1400
			client := grants["clients"].([]message)[0]
			site := []string{"192.0.2.0/24"}
			if change == "staged-table" {
				// Restoration continues serving on 100 even though the saved
				// settings request disabling route management.
				grants["routingTable"] = "off"
				client["serverAllowedIps"] = site
			}
			token := requestToken(t, restore(grants), "grants")
			switch change {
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
			if !r.Outcome.Ready || !r.Outcome.SyncPending || r.Outcome.Next != network.Sync {
				t.Fatalf("restore ignored a live change after PostUp: %+v", r)
			}
			token = begin(t, call, "maintain", "serving")
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
				"resume": message{"token": token, "serving": grants}})
			if r.Error != "" || !r.Outcome.Ready || r.Outcome.SyncPending {
				t.Fatalf("live change did not converge: %+v", r)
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
			grants["mtu"] = 1400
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
			grants["device"].(message)["listenPort"] = 51901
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
			// A fresh snapshot can withdraw the peer while the rebuild runs.
			grants["clients"] = []message{}
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
				"resume": message{"token": token, "grants": grants}})
			up, err := simhost.Read()
			if err != nil || up == nil || !up.Up || up.Group == down.Group || up.Device.ListenPort != 51820 || len(up.Device.Peers) != 0 ||
				r.Error != "" || !r.Outcome.Ready || !r.Outcome.AccessConfirmed || !m.ServingReady(t.Context(), "wg0") {
				t.Fatalf("maintenance failed to restore the previous listener with current grants: %+v (%v)", r, err)
			}
			checkGrantGuards(t, false)
		})
	}
}
