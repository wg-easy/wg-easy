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

// Setup import can commit a server key and request a warm boot without a
// preceding live save. A hook can also read an edit that predates the restart.
// In either case all SQLite snapshots agree, but the device is still behind.
func TestAccessRetryUsesServingConfig(t *testing.T) {
	for _, path := range []string{"boot", "preDown", "fallback", "withdraw"} {
		for _, change := range []string{"key", "endpoint", "unchanged"} {
			t.Run(path+"-"+change, func(t *testing.T) {
				call, _ := session(t, simulatedManager(t))
				s := servingSettings()
				client := s["clients"].([]message)[0]
				// Compare the saved hostname, even though the device has an IP.
				client["serverEndpoint"] = "peer.test:51820"
				if err := os.WriteFile(filepath.Join(simhost.Dir, "dns"), []byte("192.0.2.1"), 0600); err != nil {
					t.Fatal(err)
				}
				if path == "preDown" {
					s["hooks"] = message{"preDown": `echo 51901 > "$WG_TEST_HOST/occupied"`}
				} else if path == "withdraw" {
					s["clients"] = []message{client, pendingPeer()}
				}
				startServing(t, call, s)
				s["clients"] = []message{client}
				delete(s, "name")
				delete(s, "hooks")
				device := s["device"].(message)
				oldKey := device["privateKey"].(string)
				device["listenPort"] = 51901
				endpoint := "192.0.2.1:51820"
				switch change {
				case "key":
					device["privateKey"] = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAE="
				case "endpoint":
					endpoint = "192.0.2.2:51820"
					client["serverEndpoint"] = endpoint
				}
				r := applyAccessSnapshot(t, call, s, path)
				if !r.Outcome.AccessConfirmed || r.Outcome.Generation != network.Retained {
					t.Fatalf("lost the serving generation: %+v", r)
				}
				checkDevice := func(key, endpoint string) {
					t.Helper()
					link, err := simhost.Read()
					if err != nil || link == nil || link.Device.ListenPort != 51820 || link.Device.PrivateKey.String() != key ||
						len(link.Device.Peers) != 1 || link.Device.Peers[0].Endpoint.String() != endpoint {
						t.Fatalf("unexpected serving key, port or endpoint: %v", err)
					}
				}
				checkDevice(oldKey, "192.0.2.1:51820")
				if path == "withdraw" && change == "unchanged" {
					if r.Outcome.SyncPending || r.Outcome.Next != network.Maintain {
						t.Fatalf("ordinary withdrawal scheduled a sync: %+v", r)
					}
					return
				}
				if !r.Outcome.SyncPending || r.Outcome.Next != network.Sync {
					t.Fatalf("access update lost pending live work: %+v", r)
				}
				token := begin(t, call, "maintain", "serving")
				r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
					"resume": message{"token": token, "serving": s}})
				if r.Error != "" || r.Outcome.SyncPending || !r.Outcome.RestartRequired {
					t.Fatalf("maintenance failed or activated the staged network: %+v", r)
				}
				checkDevice(device["privateKey"].(string), endpoint)
				r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain"})
				if r.Error != "" || r.Outcome.SyncPending || r.Outcome.Terminal == nil || r.Outcome.Terminal.Scope != "routes" {
					t.Fatalf("maintenance repeated the live sync: %+v", r)
				}
				if path == "withdraw" && applyAccessSnapshot(t, call, s, path).Outcome.SyncPending {
					t.Fatal("withdrawal repeated an applied device edit")
				}
			})
		}
	}
}

// A hook or previous grant write can remove a peer or its endpoint
// even when neither setting changed in SQLite.
func TestAccessAfterPeerLoss(t *testing.T) {
	const endpoint = "192.0.2.1:51820"
	for _, test := range []struct {
		name, path, endpoint string
		loseEndpointOnly     bool
	}{
		{name: "boot", path: "boot", endpoint: endpoint},
		{name: "withdraw", path: "withdraw"},
		{name: "lost-endpoint", path: "withdraw", endpoint: endpoint, loseEndpointOnly: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			s := servingSettings()
			client := s["clients"].([]message)[0]
			if test.endpoint != "" {
				client["serverEndpoint"] = test.endpoint
			}
			if test.path == "withdraw" {
				other := pendingPeer()
				delete(other, "serverEndpoint")
				s["clients"] = []message{client, other}
			}
			startServing(t, call, s)
			link, err := simhost.Read()
			if err != nil || link == nil || len(link.Device.Peers) == 0 {
				t.Fatalf("missing original peer: %v", err)
			}
			if test.loseEndpointOnly {
				link.Device.Peers[0].Endpoint = nil
			} else {
				link.Device.Peers = link.Device.Peers[1:]
			}
			if err := link.Write(); err != nil {
				t.Fatal(err)
			}
			delete(s, "name")
			s["clients"] = []message{client}
			s["device"].(message)["listenPort"] = 51901
			r := applyAccessSnapshot(t, call, s, test.path)
			if !r.Outcome.SyncPending || r.Outcome.Next != network.Sync {
				t.Fatalf("peer loss did not schedule a full sync: %+v", r)
			}
			token := begin(t, call, "maintain", "serving")
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
				"resume": message{"token": token, "serving": s}})
			link, err = simhost.Read()
			if r.Error != "" || r.Outcome.SyncPending || err != nil || link == nil || len(link.Device.Peers) != 1 ||
				link.Device.Peers[0].PublicKey.String() != client["publicKey"] ||
				test.endpoint != "" && link.Device.Peers[0].Endpoint.String() != test.endpoint {
				t.Fatalf("maintenance missed the peer or endpoint: %+v (%v)", r, err)
			}
		})
	}
}

func applyAccessSnapshot(t *testing.T, call func(string, message) reply, s message, path string) reply {
	t.Helper()
	if path == "withdraw" {
		key := pendingPeer()["publicKey"].(string)
		token := requestToken(t, call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "revokedKeys": []string{key}}), "serving")
		r := call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke",
			"resume": message{"token": token, "serving": s}})
		if r.Error != "" {
			t.Fatal(r.Error)
		}
		expectProof(t, r, "removed", key)
		return r
	}
	if path == "boot" {
		if err := os.WriteFile(filepath.Join(simhost.Dir, "occupied"), []byte("51901"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	token := begin(t, call, "boot", "replacement")
	resume := func(data message) reply {
		return call("tunnel.reconcile", message{"name": "wg0", "intent": "boot", "resume": data})
	}
	reason := "listen port"
	var r reply
	if path == "fallback" {
		reason = "invalid proposal"
		r = resume(message{"token": token, "invalid": true, "failure": reason})
	} else {
		s["fingerprint"] = strings.Repeat("a", 64)
		r = resume(message{"token": token, "replacement": s})
		delete(s, "fingerprint")
	}
	if path != "boot" {
		r = resume(message{"token": requestToken(t, r, "grants"), "grants": s})
	}
	if !strings.Contains(r.Error, reason) {
		t.Fatalf("missing original rejection: %+v", r)
	}
	return r
}
