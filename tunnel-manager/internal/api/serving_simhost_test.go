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
	for field, value := range (message{
		"ticket": "x", "token": "x", "addressPlan": "x", "replacementClients": []message{},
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
		{"name": "wg0", "replacementClients": []message{}},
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
		{"name": "wg0", "replyFamilies": []string{"IPv4", "IPv6"}},
	} {
		if r := call("tunnel.check", params); r.Error != "" || string(r.Result) != "true" {
			t.Fatalf("rejected save probe: %+v", r)
		}
	}
}
