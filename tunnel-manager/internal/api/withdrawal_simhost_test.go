//go:build simhost

package api_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func pendingPeer() message {
	return message{
		"id": 2, "publicKey": "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"ipv4Address": "10.8.0.3", "ipv6Address": "fd08::3",
		"serverEndpoint": "peer.test:51820", "firewallIps": []string{"192.0.2.0/24"},
	}
}

func TestPartialGrantRefresh(t *testing.T) {
	for _, filter := range []bool{false, true} {
		t.Run(fmt.Sprintf("filter=%t", filter), func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			_, restore := waitForPostDown(t, call)
			grants := servingSettings()
			delete(grants, "name")
			grants["firewall"] = message{"enabled": filter}
			grants["mtu"] = 1400
			token := requestToken(t, restore(grants), "grants")
			r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart",
				"resume": message{"token": token, "failure": "temporary grant read error"}})
			if r.Outcome.Ready || !r.Outcome.SyncPending {
				t.Fatalf("expected a pending grant read: %+v", r)
			}
			checkGrantGuards(t, true)

			// A maintenance retry can see a new peer whose DNS is still pending.
			clients := grants["clients"].([]message)
			grants["clients"] = append(clients, pendingPeer())
			token = begin(t, call, "maintain", "serving")
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
				"resume": message{"token": token, "serving": grants}})
			if !strings.Contains(r.Error, "resolve endpoint") || !r.Outcome.Ready || !r.Outcome.SyncPending {
				t.Fatalf("partial refresh blocked healthy peers or lost its retry: %+v", r)
			}
			link, err := simhost.Read()
			if err != nil || link == nil || len(link.Device.Peers) != 1 || link.Device.Peers[0].PublicKey.String() != clients[0]["publicKey"] {
				t.Fatalf("expected only the original peer after partial refresh: %v", err)
			}
			checkGrantGuards(t, false)
		})
	}
}

func TestWithdrawalLeavesUnresolvedPeerPending(t *testing.T) {
	for _, path := range []string{"revoke", "maintain", "route-error"} {
		t.Run(path, func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			base := servingSettings()
			retired := base["clients"].([]message)[0]
			base["routingTable"], base["mtu"] = "100", 1400
			base["firewall"] = message{"enabled": true}
			startServing(t, call, base)
			delete(base, "name")
			pending := pendingPeer()
			base["clients"] = []message{retired, pending}
			sync := func(intent string) reply {
				token := begin(t, call, intent, "serving")
				return call("tunnel.reconcile", message{"name": "wg0", "intent": intent, "resume": message{"token": token, "serving": base}})
			}
			if r := sync("save"); !strings.Contains(r.Error, "resolve endpoint") || !r.Outcome.SyncPending {
				t.Fatalf("expected a pending DNS lookup: %+v", r)
			}
			key := retired["publicKey"].(string)
			original, err := simhost.Read()
			if err != nil || original == nil || len(original.Device.Peers) != 1 || original.Device.Peers[0].PublicKey.String() != key {
				t.Fatalf("expected only the original peer after the failed save: %v", err)
			}

			// A grant-only fallback cannot apply a pending peer, MTU or route.
			fault := filepath.Join(simhost.Dir, "fault")
			if err := os.WriteFile(fault, []byte("read-routes"), 0600); err != nil {
				t.Fatal(err)
			}
			intent := "revoke"
			if path == "maintain" {
				intent = "maintain"
			}
			base["clients"], base["mtu"] = []message{pending}, 1300
			r := call("tunnel.reconcile", message{"name": "wg0", "intent": intent, "revokedKeys": []string{key}})
			resume := func(data message) reply {
				return call("tunnel.reconcile", message{"name": "wg0", "intent": intent, "resume": data})
			}
			token := requestToken(t, r, "serving")
			wantError := "SQLite busy"
			if path == "route-error" {
				wantError = "invalid routing table"
				base["routingTable"] = "invalid"
				r = resume(message{"token": token, "serving": base})
				base["routingTable"] = "100"
			} else {
				r = resume(message{"token": token, "failure": wantError})
				r = resume(message{"token": requestToken(t, r, "grants"), "grants": base})
			}
			expectProof(t, r, "removed", key)
			if !strings.Contains(r.Error, wantError) || strings.Contains(r.Error, "read-routes") || !r.Outcome.Ready || r.Outcome.Next != network.Sync {
				t.Fatalf("lost failure or live retry: %+v", r)
			}
			link, err := simhost.Read()
			if err != nil || link == nil || link.Group != original.Group || link.MTU != original.MTU {
				t.Fatalf("withdrawal changed the serving transport: %v", err)
			}
			if len(link.Device.Peers) != 0 {
				t.Fatal("withdrawal activated an unresolved peer")
			}
			rules, err := os.ReadFile(filepath.Join(simhost.Dir, "iptables"))
			if err != nil || strings.Contains(string(rules), "-s 10.8.0.3/32") || strings.Contains(string(rules), "-s 10.8.0.42/32") {
				t.Fatalf("unexpected firewall grants: %s (%v)", rules, err)
			}

			if err := os.Remove(fault); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(simhost.Dir, "dns"), []byte("198.51.100.3"), 0600); err != nil {
				t.Fatal(err)
			}
			if r := sync("maintain"); r.Error != "" || r.Outcome.SyncPending {
				t.Fatalf("maintenance failed: %+v", r)
			}
			link, err = simhost.Read()
			if err != nil || link == nil || link.MTU != 1300 || len(link.Device.Peers) != 1 ||
				link.Device.Peers[0].PublicKey.String() != pending["publicKey"] || link.Device.Peers[0].Endpoint.String() != "198.51.100.3:51820" {
				t.Fatalf("maintenance did not activate the resolved peer: %v", err)
			}
		})
	}
}
