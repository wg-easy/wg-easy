//go:build simhost

package api_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/api"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func TestWithdrawalAtEOF(t *testing.T) {
	for _, test := range []string{"revoke", "maintain", "save", "restart", "malformed", "read-error"} {
		t.Run(test, func(t *testing.T) {
			m := simulatedManager(t)
			input, requests := io.Pipe()
			defer requests.Close()
			replies, output := io.Pipe()
			defer replies.Close()
			done := make(chan error, 1)
			go func() {
				done <- api.Serve(input, output, m)
				output.Close()
			}()
			s := servingSettings()
			kept := pendingPeer()
			delete(kept, "serverEndpoint")
			s["clients"] = append(s["clients"].([]message), kept)
			s["hooks"] = message{"preDown": `cp "$WG_TEST_HOST/link.json" "$WG_TEST_HOST/down.json" && cp "$CONFIG_FILE" "$WG_TEST_HOST/down.conf"`}
			startServing(t, rpc(t, requests, replies), s)
			// No final newline. The dispatcher receives this command and
			// the read error together, before the lifecycle worker can accept it.
			key := s["clients"].([]message)[0]["publicKey"].(string)
			intent := test
			var readErr error
			if test == "read-error" {
				intent, readErr = "revoke", io.ErrUnexpectedEOF
			}
			params := message{"name": "wg0", "revokedKeys": []any{key}}
			if test == "malformed" {
				intent = "revoke"
				params["mtu"] = "bad"
			}
			params["intent"] = intent
			line, err := json.Marshal(message{"id": 1, "method": "tunnel.reconcile", "params": params})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := requests.Write(line); err != nil {
				t.Fatal(err)
			}
			requests.CloseWithError(readErr)
			data, err := io.ReadAll(replies)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, readErr) {
				t.Fatalf("Serve returned %v, want %v", err, readErr)
			}
			if readErr != nil {
				if len(data) != 0 {
					t.Fatalf("unexpected reply after read failure: %s", data)
				}
				// Leave PreDown pending after the device withdrawal. The next
				// process must recover the verified grants from the same volume.
				path := os.Getenv("PATH")
				t.Setenv("PATH", t.TempDir())
				if err := m.Close(); !errors.Is(err, hooks.ErrNotStarted) {
					t.Fatalf("expected unstarted PreDown: %v", err)
				}
				t.Setenv("PATH", path)
				call, _ := session(t, managerOnCurrentHost(t))
				begin(t, call, "boot", "cold")
			} else {
				var result reply
				if err := json.Unmarshal(data, &result); err != nil || result.Error == "" || result.Outcome.AccessConfirmed || string(result.Outcome.Intent) != intent {
					t.Fatalf("canceled withdrawal reported success: %s", data)
				}
				if err := m.Close(); err != nil {
					t.Fatal(err)
				}
			}
			// Only valid revoke and maintain commands can carry removal targets.
			want := 1
			if intent == "restart" || intent == "save" || test == "malformed" {
				want = 2
			}
			keptKey := kept["publicKey"].(string)
			peers := observedPreDown(t).Device.Peers
			if len(peers) != want || (want == 1 && peers[0].PublicKey.String() != keptKey) {
				t.Fatalf("unexpected PreDown grants for canceled %s", intent)
			}
			conf, err := os.ReadFile(filepath.Join(simhost.Dir, "down.conf"))
			if err != nil || strings.Count(string(conf), "[Peer]") != want ||
				!strings.Contains(string(conf), keptKey) || strings.Contains(string(conf), key) != (want == 2) {
				t.Fatalf("unexpected PreDown configuration for canceled %s: %v", intent, err)
			}
		})
	}
}

func pendingPeer() message {
	return message{
		"id": 2, "publicKey": "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"ipv4Address": "10.8.0.3", "ipv6Address": "fd08::3",
		"serverEndpoint": "peer.test:51820", "firewallIps": []string{"192.0.2.0/24"},
	}
}

// A replacement can reject the port immediately, or lose the link
// observation and need an independent removal request on the next intent.
func TestWithdrawalRouteRetry(t *testing.T) {
	for _, path := range []string{"occupied", "unknown", "disputed"} {
		t.Run(path, func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			s := servingSettings()
			s["routingTable"] = "100"
			if path == "disputed" {
				// With no managed route changes, only the grant read can
				// signal that a reassigned key may need a full sync.
				s["routingTable"] = "off"
			}
			startServing(t, call, s)
			delete(s, "name")
			key := s["clients"].([]message)[0]["publicKey"].(string)
			control, value := "occupied", "51901"
			if path != "occupied" {
				control, value = "fault", "lookup-after-probe"
			} else {
				s["clients"] = []message{}
			}
			file := filepath.Join(simhost.Dir, control)
			if err := os.WriteFile(file, []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
			s["device"].(message)["listenPort"] = 51901
			s["fingerprint"] = strings.Repeat("a", 64)
			token := begin(t, call, "restart", "replacement")
			r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart",
				"resume": message{"token": token, "replacement": s}})
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			delete(s, "fingerprint")
			if path != "occupied" {
				if r.Outcome.Generation != network.Unknown || r.Outcome.SyncPending || r.Outcome.Next != network.Recover {
					t.Fatalf("expected an uncertain link without a previous sync failure: %+v", r)
				}
				s["clients"] = []message{}
				r = call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "revokedKeys": []string{key}})
				token = requestToken(t, r, "grants")
				r = call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke",
					"resume": message{"token": token, "grants": s}})
				if r.Error != "" {
					t.Fatal(r.Error)
				}
				expectProof(t, r, "removed", key)
			} else if !strings.Contains(r.Error, "listen port") {
				t.Fatalf("missing port rejection: %+v", r)
			}
			if !r.Outcome.AccessConfirmed || !r.Outcome.Ready || !r.Outcome.SyncPending || r.Outcome.Next != network.Sync {
				t.Fatalf("withdrawal left a stale route plan: %+v", r)
			}
			if link, err := simhost.Read(); err != nil || link == nil || len(link.Device.Peers) != 0 {
				t.Fatalf("withdrawal did not remove the peer immediately: %v", err)
			}
			if path == "disputed" {
				peer := pendingPeer()
				delete(peer, "serverEndpoint")
				peer["publicKey"] = key
				s["clients"] = []message{peer}
			}
			token = begin(t, call, "maintain", "serving")
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
				"resume": message{"token": token, "serving": s}})
			if r.Error != "" || !r.Outcome.Ready || r.Outcome.SyncPending {
				t.Fatalf("route retry failed: %+v", r)
			}
			if path == "disputed" {
				expectProof(t, r, "peers", key)
			}
		})
	}
}

func TestRejectedRestartPendingDefault(t *testing.T) {
	for _, path := range []string{"occupied", "fallback", "already-reported"} {
		t.Run(path, func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			s := servingSettings()
			startServing(t, call, s)
			delete(s, "name")
			s["device"].(message)["listenPort"] = 51901
			s["routingTable"] = "auto"
			s["clients"].([]message)[0]["serverAllowedIps"] = []string{"0.0.0.0/0"}
			if path == "already-reported" {
				token := begin(t, call, "save", "serving")
				r := call("tunnel.reconcile", message{"name": "wg0", "intent": "save",
					"resume": message{"token": token, "serving": s}})
				if r.Error != "" || r.Outcome.RestartCause != network.Routing || r.Outcome.SyncPending {
					t.Fatalf("failed to stage the default before restart: %+v", r)
				}
			}
			token := begin(t, call, "restart", "replacement")
			var r reply
			reason := "invalid proposal"
			if path == "fallback" {
				r = call("tunnel.reconcile", message{"name": "wg0", "intent": "restart",
					"resume": message{"token": token, "invalid": true, "failure": reason}})
				token = requestToken(t, r, "grants")
				r = call("tunnel.reconcile", message{"name": "wg0", "intent": "restart",
					"resume": message{"token": token, "grants": s}})
			} else {
				reason = "listen port"
				if err := os.WriteFile(filepath.Join(simhost.Dir, "occupied"), []byte("51901"), 0600); err != nil {
					t.Fatal(err)
				}
				s["fingerprint"] = strings.Repeat("a", 64)
				r = call("tunnel.reconcile", message{"name": "wg0", "intent": "restart",
					"resume": message{"token": token, "replacement": s}})
				delete(s, "fingerprint")
			}
			if !strings.Contains(r.Error, reason) || !r.Outcome.RestartRequired {
				t.Fatalf("lost the original rejection: %+v", r)
			}
			report := r.Outcome.Terminal
			if report == nil || report.Scope != "startup" || report.Rejection != "network" || report.State != "previous" {
				t.Fatalf("lost the rejected network during reconciliation: %+v", report)
			}
			if path != "fallback" && report.RestartReason != network.ErrPendingDefaultRoutes.Error() {
				t.Fatalf("replacement lost the pending default route: %+v", report)
			}
			if path == "already-reported" && r.Outcome.StagedOnly {
				t.Fatalf("lost a reported gateway change: %+v", r)
			}
			if !r.Outcome.SyncPending || r.Outcome.Next != network.Sync {
				t.Fatalf("rejection lost the staged default: %+v", r)
			}
			token = begin(t, call, "maintain", "serving")
			r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
				"resume": message{"token": token, "serving": s}})
			if r.Error != "" || r.Outcome.SyncPending || !r.Outcome.RestartRequired || r.Outcome.StagedOnly || r.Outcome.RestartCause != network.Routing {
				t.Fatalf("lost the pending default route: %+v", r)
			}
		})
	}
}

func TestRejectedRestartRetriesExport(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	s := servingSettings()
	s["hooks"] = message{"preDown": ":"}
	startServing(t, call, s)
	delete(s, "name")
	// With Table=off only the failed export needs a retry.
	s["clients"] = []message{}
	s["device"].(message)["listenPort"] = 51901
	s["fingerprint"] = strings.Repeat("a", 64)
	if err := os.WriteFile(filepath.Join(simhost.Dir, "occupied"), []byte("51901"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(simhost.Dir, ".wg-easy", "down-configs")
	if err := os.Chmod(dir, 0710); err != nil {
		t.Fatal(err)
	}
	token := begin(t, call, "restart", "replacement")
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart",
		"resume": message{"token": token, "replacement": s}})
	if !strings.Contains(r.Error, "listen port") || !strings.Contains(r.Error, "unsafe hook recovery") ||
		!r.Outcome.AccessConfirmed || !r.Outcome.SyncPending || r.Outcome.Next != network.Sync {
		t.Fatalf("rejection lost the failed export: %+v", r)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	delete(s, "fingerprint")
	token = begin(t, call, "maintain", "serving")
	r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain",
		"resume": message{"token": token, "serving": s}})
	file, err := os.ReadFile(filepath.Join(simhost.Dir, "wg0.conf"))
	if r.Error != "" || r.Outcome.SyncPending || !r.Outcome.RestartRequired || err != nil || strings.Contains(string(file), "[Peer]") {
		t.Fatalf("maintenance did not repair the export: %+v (%v)", r, err)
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
