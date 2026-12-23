//go:build simhost

package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func TestUpdatesCannotActivateReplacement(t *testing.T) {
	t.Run("serving", func(t *testing.T) { checkUpdate(t, "serving", "apply", "tunnel.apply") })
	t.Run("access", func(t *testing.T) { checkUpdate(t, "access", "access", "tunnel.reconcileAccess") })
}

func servingSettings() message {
	return message{"name": "wg0", "kind": "wireguard",
		"device":       message{"privateKey": "Hx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8=", "listenPort": 51820},
		"network":      message{"ipv4Cidr": "10.8.0.0/24", "ipv6Cidr": "fd08::/64"},
		"routingTable": "off", "firewall": message{"enabled": false},
		"clients": []message{{"id": 1, "publicKey": "Hh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4=", "ipv4Address": "10.8.0.42", "ipv6Address": "fd08::2"}},
	}
}

func checkUpdate(t *testing.T, tag, operation, legacy string) {
	m := simulatedManager(t)
	call, _ := session(t, m)
	base := servingSettings()
	startServing(t, call, base)
	original, err := simhost.Read()
	if err != nil || original == nil || len(original.Device.Peers) != 1 {
		t.Fatalf("missing original peer: %v", err)
	}

	// A valid serving update would remove the peer. Neither the old endpoint
	// nor any request carrying activation authority may perform that write.
	revoked := []string{base["clients"].([]message)[0]["publicKey"].(string)}
	base["clients"] = []message{}
	base["device"].(message)["listenPort"] = 51901
	if r := call(legacy, base); r.Error == "" {
		t.Fatalf("legacy %s still accepted", legacy)
	}
	delete(base, "name")
	token := requestToken(t, call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "revokedKeys": revoked}), "serving")
	if tag == "access" {
		token = requestToken(t, call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "resume": message{"token": token, "invalid": true, "failure": "saved settings invalid"}}), "grants")
		tag = "grants"
	}
	send := func(data message) reply {
		return call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "resume": data})
	}
	command := message{"token": token, tag: base}
	if r := send(message{"token": token, "serving": base, "grants": base}); r.Error == "" {
		t.Fatalf("accepted both serving and grants for %s", tag)
	}
	for field, value := range (message{
		"ticket": "x", "token": "x", "addressPlan": "x", "addressChanges": []message{},
		"fingerprint": strings.Repeat("a", 64), "publishedFingerprint": strings.Repeat("b", 64),
		"publication": message{"status": "committed"}, "manualRestart": true, "kind": "amneziawg",
	}) {
		update := maps.Clone(base)
		update[field] = value
		r := send(message{"token": token, tag: update})
		if r.Error == "" || r.Outcome.AccessConfirmed || r.Outcome.Intent != "revoke" || r.Outcome.Operation != "reconcile" {
			t.Fatalf("invalid update %s did not get a rejected outcome: %+v", field, r)
		}
	}
	for _, field := range []string{"restart", "start", "resume", "serving", "access"} {
		if field == tag {
			continue
		}
		mixed := maps.Clone(command)
		mixed[field] = message{}
		if r := send(mixed); r.Error == "" {
			t.Fatalf("accepted %s alongside a live update", field)
		}
	}
	if l, err := simhost.Read(); err != nil || !reflect.DeepEqual(original, l) {
		t.Fatalf("invalid update affected the serving generation: %v", err)
	}
	r := send(command)
	if tag == "grants" {
		if !strings.Contains(r.Error, "saved settings invalid") || !r.Outcome.SyncPending {
			t.Fatalf("lost rejection: %+v", r)
		}
	} else if r.Error != "" || string(r.Result) != "true" || !r.Outcome.RestartRequired || r.Outcome.SyncPending {
		t.Fatalf("live update: %+v", r)
	}
	if string(r.Outcome.Operation) != operation || r.Outcome.Generation != network.Retained || !r.Outcome.Ready || !r.Outcome.AccessConfirmed {
		t.Fatalf("live update: %+v", r)
	}
	expectProof(t, r, "removed", revoked[0])
	if l, err := simhost.Read(); err != nil || l == nil || l.Index != original.Index || l.Group != original.Group ||
		!l.Up || l.Device.ListenPort != 51820 || len(l.Device.Peers) != 0 {
		t.Fatalf("serving generation did not apply only the peer removal: %v", err)
	}
}

// Fingerprints use canonical base64 sorted in ASCII order. List the expected
// observed identities here independently of their spelling on the wire.
func expectProof(t *testing.T, r reply, kind string, keys ...string) {
	t.Helper()
	sum := sha256.Sum256([]byte(kind + "\n" + strings.Join(keys, "\n")))
	want := network.AccessProof{Kind: kind, Fingerprint: hex.EncodeToString(sum[:])}
	if proof := r.Outcome.AccessProof; proof == nil || *proof != want {
		t.Fatalf("got proof %+v, want %+v (%s)", proof, want, r.Error)
	}
}

func TestAccessProofScope(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	base := servingSettings()
	startServing(t, call, base)
	delete(base, "name")
	peer := base["clients"].([]message)[0]["publicKey"].(string)
	save := func() reply {
		token := begin(t, call, "save", "serving")
		return call("tunnel.reconcile", message{"name": "wg0", "intent": "save", "resume": message{"token": token, "serving": base}})
	}
	expectProof(t, save(), "peers", peer)
	base["clients"] = []message{}
	other := "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	legacy := strings.TrimSuffix(peer, "4=") + "5="
	keys := []string{legacy, other, peer, "legacy invalid"}
	begin := call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "revokedKeys": keys})
	if begin.Outcome.AccessProof != nil {
		t.Fatalf("prior proof leaked into data request: %+v", begin.Outcome)
	}
	token := requestToken(t, begin, "serving")
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "resume": message{"token": token, "serving": base}})
	expectProof(t, r, "removed", other, peer)
	if r := call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain"}); r.Error != "" || r.Outcome.AccessProof != nil {
		t.Fatalf("route maintenance repeated a previous proof: %+v", r)
	}
	expectProof(t, save(), "peers")
}

func TestMaintenanceProvesRemovalBeforeColdStart(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	key := servingSettings()["clients"].([]message)[0]["publicKey"].(string)
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain", "revokedKeys": []string{key}})
	if r.Error != "" || r.Outcome.Terminal == nil || r.Outcome.Terminal.Scope != "access" ||
		r.Outcome.Generation != network.Absent || !r.Outcome.AccessConfirmed || r.Outcome.Next != network.Recover {
		t.Fatalf("recovery advanced before reporting removal: %+v", r)
	}
	expectProof(t, r, "removed", key)
	begin(t, call, "maintain", "cold")
}

func TestHeldMaintenanceVerifiesPendingRemoval(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	base := servingSettings()
	base["hooks"] = message{"preDown": "exit 1"}
	startServing(t, call, base)
	delete(base, "name")
	base["fingerprint"] = strings.Repeat("a", 64)
	token := begin(t, call, "restart", "replacement")
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": token, "replacement": base}})
	token = requestToken(t, r, "held")
	delete(base, "fingerprint")
	r = call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": token, "serving": base}})
	if !r.Outcome.InspectionHold || !strings.Contains(r.Error, "PreDown") {
		t.Fatalf("expected inspection hold: %+v", r)
	}
	key := base["clients"].([]message)[0]["publicKey"].(string)
	retry := message{"name": "wg0", "intent": "maintain", "revokedKeys": []string{key}}
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("lookup"), 0600); err != nil {
		t.Fatal(err)
	}
	r = call("tunnel.reconcile", retry)
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	if r.Error == "" || r.Outcome.AccessConfirmed || r.Outcome.AccessProof != nil || !r.Outcome.InspectionHold {
		t.Fatalf("failed lookup proved removal or cleared the hold: %+v", r)
	}
	r = call("tunnel.reconcile", retry)
	if r.Error != "" || !r.Outcome.AccessConfirmed || !r.Outcome.InspectionHold || r.Outcome.Next != network.Hold ||
		r.Outcome.Terminal == nil || r.Outcome.Terminal.Scope != "access" {
		t.Fatalf("expected proof without acknowledging the hold: %+v", r)
	}
	expectProof(t, r, "removed", key)
	r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain"})
	if r.Error != "" || r.Outcome.Operation != "idle" || !r.Outcome.InspectionHold || r.Outcome.AccessProof != nil {
		t.Fatalf("maintenance lost the hold or reused a proof: %+v", r)
	}
}

func TestHeldExportPreservesPendingPostDown(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	base := servingSettings()
	base["hooks"] = message{
		"preDown":  `echo lookup > "$WG_TEST_HOST/fault"; exit 1`,
		"postDown": `grep '^ListenPort' "$CONFIG_FILE" > "$WG_TEST_HOST/post-down"`,
	}
	startServing(t, call, base)
	delete(base, "name")
	delete(base, "hooks")
	base["device"].(message)["listenPort"] = 51901
	base["fingerprint"] = strings.Repeat("a", 64)
	token := begin(t, call, "restart", "replacement")
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": token, "replacement": base}})
	if err := os.Remove(filepath.Join(simhost.Dir, "fault")); err != nil {
		t.Fatal(err)
	}
	delete(base, "fingerprint")
	held := func(intent string, pending reply) reply {
		t.Helper()
		return call("tunnel.reconcile", message{"name": "wg0", "intent": intent,
			"resume": message{"token": requestToken(t, pending, "held"), "serving": base}})
	}
	checkPort := func(file, port string) {
		t.Helper()
		if data, err := os.ReadFile(filepath.Join(simhost.Dir, file)); err != nil || !strings.Contains(string(data), "ListenPort = "+port+"\n") {
			t.Fatalf("expected %s to use port %s: %v", file, port, err)
		}
	}
	// A failed public export must not disturb PostDown's input.
	blocker := filepath.Join(simhost.Dir, "wg0.conf")
	if err := os.Rename(blocker, blocker+".previous"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(blocker, 0700); err != nil {
		t.Fatal(err)
	}
	r = held("restart", r)
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(blocker+".previous", blocker); err != nil {
		t.Fatal(err)
	}
	if !r.Outcome.InspectionHold || !strings.Contains(r.Error, "export held settings") {
		t.Fatalf("expected failed export: %+v", r)
	}
	checkPort(".wg-easy/down-configs/wg0.conf", "51820")
	checkPort("wg0.conf", "51820")
	held("save", call("tunnel.reconcile", message{"name": "wg0", "intent": "save"}))
	checkPort("wg0.conf", "51901")
	held("restart", call("tunnel.reconcile", message{"name": "wg0", "intent": "restart"}))
	checkPort("post-down", "51820")
}

func TestRevocationReassignsMaskedSiteWithoutApplyingTransport(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	base := servingSettings()
	retired := base["clients"].([]message)[0]
	const endpoint = "198.51.100.1:51820"
	const masked = "10.8.0.42/32"
	remaining := message{
		"id": 2, "publicKey": "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"ipv4Address": "10.8.0.3", "ipv6Address": "fd08::3",
		"serverAllowedIps": []string{masked}, "serverEndpoint": endpoint,
	}
	base["clients"] = []message{retired, remaining}
	base["routingTable"], base["mtu"] = "100", 1400
	base["firewall"] = message{"enabled": true}
	startServing(t, call, base)
	delete(base, "name")
	original, err := simhost.Read()
	if err != nil || original == nil || len(original.Device.Peers) != 2 || len(original.Device.Peers[1].AllowedIPs) != 2 {
		t.Fatalf("expected the assigned host address to mask the site: %v", err)
	}
	// A site synchronization failed. An independent disable must leave
	// that retry scheduled even when its own route cleanup succeeds.
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("read-routes"), 0600); err != nil {
		t.Fatal(err)
	}
	sync := func(intent string) reply {
		token := begin(t, call, intent, "serving")
		return call("tunnel.reconcile", message{"name": "wg0", "intent": intent, "resume": message{"token": token, "serving": base}})
	}
	if r := sync("save"); !strings.Contains(r.Error, "read-routes") || !r.Outcome.SyncPending {
		t.Fatalf("missing route failure: %+v", r)
	}
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	deferred := message{
		"id": 3, "publicKey": "AwAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"ipv4Address": "10.8.0.4", "ipv6Address": "fd08::4",
		"serverEndpoint": "peer.test:51820", "firewallIps": []string{"192.0.2.0/24"},
	}
	base["clients"] = []message{remaining, deferred}
	base["mtu"] = 1300
	base["device"].(message)["privateKey"] = "AgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	remaining["serverEndpoint"] = "198.51.100.2:51820"
	key := retired["publicKey"].(string)
	token := requestToken(t, call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "revokedKeys": []string{key}}), "serving")
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "resume": message{"token": token, "serving": base}})
	if r.Error != "" || !r.Outcome.AccessConfirmed || r.Outcome.Generation != network.Retained || !r.Outcome.SyncPending || r.Outcome.Next != network.Sync {
		t.Fatalf("revocation: %+v", r)
	}
	expectProof(t, r, "removed", key)
	live, err := simhost.Read()
	if err != nil || live == nil || live.Group != original.Group || live.Index != original.Index || live.MTU != original.MTU ||
		live.Device.PrivateKey != original.Device.PrivateKey || len(live.Device.Peers) != 1 {
		t.Fatalf("revocation changed the serving transport or retained the retired peer: %v", err)
	}
	peer := live.Device.Peers[0]
	var unmasked bool
	for _, prefix := range peer.AllowedIPs {
		if prefix.String() == masked {
			unmasked = true
		}
	}
	if peer.PublicKey.String() != remaining["publicKey"] || peer.Endpoint.String() != endpoint ||
		len(peer.AllowedIPs) != 3 || !unmasked {
		t.Fatal("revocation lost the retained endpoint or the newly unmasked site")
	}
	table, err := os.ReadFile(filepath.Join(simhost.Dir, "iptables"))
	if err != nil || !strings.Contains(string(table), "-s "+masked+" -d 10.8.0.0/24 -o wg0 -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT") ||
		strings.Contains(string(table), "-s 10.8.0.4/32") {
		t.Fatalf("firewall must follow verified source ownership: %s (%v)", table, err)
	}
	if err := os.WriteFile(filepath.Join(simhost.Dir, "dns"), []byte("198.51.100.3"), 0600); err != nil {
		t.Fatal(err)
	}
	if r := sync("maintain"); r.Error != "" || r.Outcome.SyncPending {
		t.Fatalf("pending live sync: %+v", r)
	}
	live, err = simhost.Read()
	if err != nil || live == nil || live.MTU != 1300 || len(live.Device.Peers) != 2 || live.Device.Peers[0].Endpoint.String() != remaining["serverEndpoint"] ||
		live.Device.Peers[1].PublicKey.String() != deferred["publicKey"] || live.Device.Peers[1].Endpoint.String() != "198.51.100.3:51820" {
		t.Fatalf("maintenance did not apply pending settings: %v", err)
	}
}

func TestCheckCannotChangeServingPeers(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	base := servingSettings()
	startServing(t, call, base)
	original, err := simhost.Read()
	if err != nil || original == nil || len(original.Device.Peers) != 1 {
		t.Fatalf("missing original peer: %v", err)
	}
	if err := os.WriteFile(filepath.Join(simhost.Dir, "occupied"), []byte("51901"), 0600); err != nil {
		t.Fatal(err)
	}
	base["clients"] = []message{}
	base["device"].(message)["listenPort"] = 51901
	for _, params := range []message{
		base,
		{"name": "wg0", "addressPlan": "other"},
		{"name": "wg0", "addressChanges": []message{}},
		{"name": "wg0", "routingTable": "off"},
		{"name": "wg0", "device": message{"listenPort": 51901}},
		{"name": "wg0", "clients": []message{{"ipv4Address": "10.8.0.5"}}},
	} {
		if r := call("tunnel.check", params); r.Error == "" {
			t.Error("check accepted fields outside a save probe")
		}
		if current, err := simhost.Read(); err != nil || !reflect.DeepEqual(current, original) {
			t.Fatalf("check changed the serving generation or peer grants: %v", err)
		}
	}
	for _, params := range []message{
		{"name": "wg0", "filterTables": true, "disableIpv6": false},
		{"name": "wg0", "filterTables": true, "disableIpv6": true},
	} {
		if r := call("tunnel.check", params); r.Error != "" || string(r.Result) != "true" {
			t.Fatalf("rejected save probe: %+v", r)
		}
	}
}

// A read failure must never bypass a pending removal. Cross each entry
// point with both outcomes of the independent grant read.
func TestServingReadFailureContainsRetiredPeer(t *testing.T) {
	for _, intent := range []string{"revoke", "maintain"} {
		for _, fallback := range []string{"grants", "failure"} {
			t.Run(intent+"-"+fallback, func(t *testing.T) {
				call, _ := session(t, simulatedManager(t))
				base := servingSettings()
				startServing(t, call, base)
				key := base["clients"].([]message)[0]["publicKey"].(string)
				delete(base, "name")
				base["clients"] = []message{}
				r := call("tunnel.reconcile", message{"name": "wg0", "intent": intent, "revokedKeys": []string{key}})
				resume := func(data message) reply {
					return call("tunnel.reconcile", message{"name": "wg0", "intent": intent, "resume": data})
				}
				r = resume(message{"token": requestToken(t, r, "serving"), "failure": "read failed"})
				if r.Outcome.Terminal != nil {
					t.Fatalf("skipped fallback after failed serving read: %+v", r.Outcome)
				}
				data := message{"token": requestToken(t, r, "grants")}
				if fallback == "grants" {
					data["grants"] = base
				} else {
					data["failure"] = "grants unavailable"
				}
				r = resume(data)
				link, err := simhost.Read()
				if err != nil || link == nil || !strings.Contains(r.Error, "read failed") || !r.Outcome.SyncPending || r.Outcome.Terminal == nil {
					t.Fatalf("lost failure or retry: %+v (%v)", r, err)
				}
				if fallback == "grants" {
					expectProof(t, r, "removed", key)
					if !link.Up || len(link.Device.Peers) != 0 || !r.Outcome.AccessConfirmed {
						t.Fatal("expected a verified removal on the serving link")
					}
				} else if link.Up || r.Outcome.AccessProof != nil || r.Outcome.AccessConfirmed || r.Outcome.Ready || !strings.Contains(r.Error, "grants unavailable") {
					t.Fatalf("suspension must contain access without confirming removal: %+v", r)
				}
			})
		}
	}
}
