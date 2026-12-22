//go:build simhost

package api_test

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func TestPreparedSnapshot(t *testing.T) {
	t.Run("confirmed", func(t *testing.T) { preparedSnapshot(t, false) })
	t.Run("lost reply", func(t *testing.T) { preparedSnapshot(t, true) })
}

func preparedSnapshot(t *testing.T, loseReply bool) {
	m := simulatedManager(t)
	call, closeSession := session(t, m)
	id := strings.Repeat("a", 64)
	published := strings.Repeat("b", 64)
	proposal := message{"kind": "wireguard",
		"device":       message{"privateKey": "Hx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8=", "listenPort": 51901},
		"network":      message{"ipv4Cidr": "10.91.0.0/24", "ipv6Cidr": "fd08::/64"},
		"routingTable": "off", "firewall": message{"enabled": false},
		"clients":     []message{{"id": 1, "publicKey": "Hh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4=", "ipv4Address": "10.91.0.2", "ipv6Address": "fd08::2"}},
		"fingerprint": id, "publishedFingerprint": published,
	}
	wait := func() string {
		t.Helper()
		r := call("tunnel.reconcile", message{"name": "wg0", "intent": "boot", "resume": message{"token": begin(t, call, "boot", "cold"), "cold": proposal}})
		var data struct{ Kind, Token string }
		if err := json.Unmarshal(r.Result, &data); err != nil || data.Kind != "snapshot" || data.Token == "" {
			t.Fatalf("expected a fresh snapshot request, got %s (%s)", r.Result, r.Error)
		}
		return data.Token
	}
	resume := func(token, fingerprint string) reply {
		return call("tunnel.reconcile", message{"name": "wg0", "intent": "boot", "resume": message{"token": token, "operation": "activate", "snapshot": fingerprint}})
	}
	proposal["name"] = "wg0"
	delete(proposal, "fingerprint")
	if r := call("tunnel.prepare", proposal); r.Error == "" {
		t.Fatal("legacy preparation returned an unbound activation ticket")
	}
	delete(proposal, "name")
	proposal["fingerprint"] = id
	previousSession := wait()
	closeSession()
	call, closeActivation := session(t, m)
	token := wait()
	if r := resume(previousSession, id); r.Error == "" {
		t.Fatal("accepted a snapshot from a previous session")
	}
	if r := resume(token, strings.Repeat("b", 64)); !strings.Contains(r.Error, "settings changed") || r.Outcome.Generation != network.Absent || r.Outcome.Ready || r.Outcome.Operation != "activate" {
		t.Fatalf("stale snapshot: %+v", r)
	}
	if r := resume(token, id); r.Error == "" {
		t.Fatal("accepted a spent snapshot request")
	}
	if l, err := simhost.Read(); err != nil || l != nil {
		t.Fatalf("stale replacement started: %v, %v", l != nil, err)
	}

	token = wait()
	update := maps.Clone(proposal)
	delete(update, "fingerprint")
	delete(update, "publishedFingerprint")

	answer := message{"token": token, "operation": "activate", "snapshot": id}
	for _, bad := range []message{
		{"name": "wg1", "intent": "boot", "resume": answer},
		{"name": "wg0", "intent": "restart", "resume": answer},
		{"name": "wg0", "intent": "boot", "serving": update, "resume": answer},
		{"name": "wg0", "intent": "boot", "resume": message{"token": token, "operation": "start", "snapshot": id}},
		{"name": "wg0", "intent": "boot", "resume": message{"token": token, "operation": "activate", "serving": update}},
		{"name": "wg0", "intent": "boot", "resume": message{"token": token, "operation": "activate", "snapshot": strings.ToUpper(id)}},
	} {
		if r := call("tunnel.reconcile", bad); r.Error != network.ErrInvalidReconcile.Error() {
			t.Fatalf("malformed or unrelated reply consumed the snapshot request: %+v", r)
		}
	}
	verified := resume(token, id)
	if verified.Outcome.Terminal != nil || verified.Outcome.AccessProof != nil {
		t.Fatalf("unpublished activation confirmed peer changes: %+v", verified.Outcome)
	}
	health := func(want string) {
		t.Helper()
		if got := call("tunnel.ready", message{"name": "wg0"}); string(got.Result) != want {
			t.Fatalf("public readiness = %s, want %s (%s)", got.Result, want, got.Error)
		}
	}
	health("false")
	var link struct {
		Request struct{ Kind, Token, AddressPlan string }
	}
	if err := json.Unmarshal(verified.Result, &link); err != nil || link.Request.Kind != "publish" || link.Request.Token == "" || link.Request.Token == token || link.Request.AddressPlan != id || !verified.Outcome.AccessConfirmed {
		t.Fatalf("expected publication of verified activation, got %s (%s)", verified.Result, verified.Error)
	}
	var fields message
	if err := json.Unmarshal(verified.Result, &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"index", "mtu"} {
		if _, ok := fields[field]; ok {
			t.Errorf("published internal device field %s in %s", field, verified.Result)
		}
	}
	verify := func(token string) {
		t.Helper()
		r := call("tunnel.verifyPublication", message{"name": "wg0", "token": token})
		var got string
		if err := json.Unmarshal(r.Result, &got); err != nil || got != id {
			t.Fatalf("publication check: %s (%s)", r.Result, r.Error)
		}
	}
	for _, params := range []message{
		{"name": "wg0", "token": token},
		{"name": "other", "token": link.Request.Token},
		{"name": "wg0", "token": link.Request.Token, "addressPlan": id},
	} {
		if r := call("tunnel.verifyPublication", params); r.Error == "" {
			t.Fatal("accepted a mismatched publication check")
		}
	}
	verify(link.Request.Token)
	health("false")
	if r := resume(token, id); r.Error == "" {
		t.Fatal("spent activation token accepted")
	}
	if r := resume(link.Request.Token, id); r.Error == "" {
		t.Fatal("snapshot accepted instead of publication")
	}
	publish := func(plan string) reply {
		return call("tunnel.reconcile", message{"name": "wg0", "intent": "boot", "resume": message{"token": link.Request.Token, "operation": "activate", "publication": message{"addressPlan": plan, "status": "committed"}}})
	}
	if r := call("tunnel.reconcile", message{"name": "wg0", "serving": update}); r.Error == "" {
		t.Fatal("serving update changed grants during publication")
	}
	if r := publish(strings.Repeat("b", 64)); r.Error == "" {
		t.Fatal("accepted publication of another allocation")
	}
	if loseReply {
		// Lose the activation reply before updating SQLite. Session state cannot
		// grant a new publication, but a fresh proof of the same generation can.
		before, err := simhost.Read()
		if err != nil || before == nil {
			t.Fatalf("activated link: %v", err)
		}
		closeActivation()
		call, _ = session(t, m)
		recover := func() reply {
			return call("tunnel.reconcile", message{"name": "wg0", "intent": "boot"})
		}
		recovered := recover()
		var request struct{ Kind, Token, AddressPlan, PublishedFingerprint string }
		if err := json.Unmarshal(recovered.Result, &request); err != nil || request.Kind != "publish" ||
			request.AddressPlan != id || request.PublishedFingerprint != published || request.Token == "" || request.Token == link.Request.Token ||
			recovered.Outcome.Operation != "recover" || recovered.Outcome.Ready || recovered.Outcome.Generation != network.Retained {
			t.Fatalf("recovery did not request verified publication: %s (%+v)", recovered.Result, recovered)
		}
		if r := call("tunnel.verifyPublication", message{"name": "wg0", "token": link.Request.Token}); r.Error == "" {
			t.Fatal("accepted a publication token from a previous session")
		}
		verify(request.Token)
		if r := publish(id); r.Error == "" {
			t.Fatal("accepted a publication token from another session")
		}
		finish := func(plan string) reply {
			return call("tunnel.reconcile", message{"name": "wg0", "intent": "boot", "resume": message{"operation": "recover", "token": request.Token, "publication": message{"addressPlan": plan, "status": "committed"}}})
		}
		if r := finish(strings.Repeat("b", 64)); r.Error == "" {
			t.Fatal("accepted a different recovered plan")
		}
		r := finish(id)
		if r.Error != "" || r.Outcome.Generation != network.Retained || r.Outcome.Next != network.Sync || r.Outcome.RestartRequired {
			t.Fatalf("recovered allocation: %+v", r)
		}
		if r := finish(id); r.Error == "" {
			t.Fatal("accepted duplicate publication")
		}
		sync := requestToken(t, r, "serving")
		health("false")
		r = call("tunnel.reconcile", message{"name": "wg0", "intent": "boot", "resume": message{"token": sync, "serving": update}})
		if r.Error != "" || !r.Outcome.Ready || !r.Outcome.AccessConfirmed || r.Outcome.Terminal == nil || r.Outcome.Terminal.State != "published" {
			t.Fatalf("sync: %+v", r)
		}
		if after, err := simhost.Read(); err != nil || after == nil || after.Group != before.Group || after.Index != before.Index {
			t.Fatalf("recovery replaced the managed link: %v", err)
		}

	} else {
		r := publish(id)
		if r.Error != "" || !r.Outcome.Ready || !r.Outcome.AccessConfirmed || r.Outcome.Generation != network.Started || r.Outcome.RestartRequired {
			t.Fatalf("publication: %+v", r)
		}
		expectProof(t, r, "peers", proposal["clients"].([]message)[0]["publicKey"].(string))
		if r := publish(id); r.Error == "" {
			t.Fatal("accepted duplicate publication")
		}

	}
	health("true")
	// A warm allocation must explicitly account for active address changes,
	// even when only inactive clients move.
	if r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": begin(t, call, "restart", "replacement"), "replacement": proposal}}); r.Error == "" {
		t.Fatal("warm renumber accepted without address changes")
	}
	if l, err := simhost.Read(); err != nil || l == nil || !l.Up || len(l.Device.Peers) != 1 {
		t.Fatalf("incomplete proposal affected the verified generation: %v", err)
	}
}

func TestColdAddressAssignment(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	base := servingSettings()
	delete(base, "name")
	base["fingerprint"] = strings.Repeat("c", 64)
	base["publishedFingerprint"] = strings.Repeat("d", 64)
	base["clients"].([]message)[0]["ipv4Address"] = "10.8.0.1"
	token := begin(t, call, "boot", "cold")
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "boot", "resume": message{"token": token, "cold": base}})
	if r.Error != network.ErrInvalidReconcile.Error() {
		t.Fatalf("accepted gateway as client address: %s (%s)", r.Result, r.Error)
	}
}

func TestWarmAddressChanges(t *testing.T) {
	m := simulatedManager(t)
	call, _ := session(t, m)
	base := servingSettings()
	startServing(t, call, base)
	delete(base, "name")
	base["fingerprint"] = strings.Repeat("c", 64)
	base["publishedFingerprint"] = strings.Repeat("d", 64)
	token := begin(t, call, "restart", "replacement")
	send := func(proposal message) reply {
		return call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": token, "replacement": proposal}})
	}
	change := message{"id": 1, "ipv4Address": "10.8.0.3"}
	current := base["clients"].([]message)[0]
	other := message{"id": 2, "publicKey": "ICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICA=", "ipv4Address": "10.8.0.3", "ipv6Address": "fd08::3"}
	for _, addr := range []string{"10.9.0.2", "10.8.0.1", "10.8.0.0", "10.8.0.255"} {
		proposal, peer := maps.Clone(base), maps.Clone(current)
		delete(proposal, "publishedFingerprint")
		peer["ipv4Address"] = addr
		proposal["clients"] = []message{peer}
		if r := send(proposal); r.Error != network.ErrInvalidReconcile.Error() {
			t.Fatalf("accepted unchanged address %s: %s (%s)", addr, r.Result, r.Error)
		}
	}
	for _, bad := range []message{
		{"addressChanges": []message{{"id": 2, "ipv4Address": "10.8.0.3"}}},
		{"addressChanges": []message{change, change}},
		{"addressChanges": []message{{"id": 1}}},
		{"addressChanges": []message{{"id": 1, "ipv4Address": "10.8.0.3", "publicKey": "other"}}},
		{"addressChanges": []message{change}, "publishedFingerprint": ""},
		{"addressChanges": []message{change}, "replacementClients": base["clients"]},
		{"addressChanges": []message{change}, "clients": []message{current, current}},
		{"addressChanges": []message{change}, "clients": []message{current, other}},
		{"addressChanges": []message{{"id": 1, "ipv4Address": "10.8.0.42"}}},
		{"addressChanges": []message{{"id": 1, "ipv4Address": "10.8.0.0"}}},
		{"addressChanges": []message{{"id": 1, "ipv4Address": "10.8.0.1"}}},
		{"addressChanges": []message{{"id": 1, "ipv4Address": "10.8.0.255"}}},
		{"addressChanges": []message{{"id": 1, "ipv4Address": "10.9.0.42"}}},
		{"addressChanges": []message{{"id": 1, "ipv4Address": "fd08::3"}}},
		{"addressChanges": []message{{"id": 1, "ipv4Address": ""}}},
		{"addressChanges": []message{{"id": 1, "ipv6Address": "fd08::02"}}},
		{"addressChanges": []message{{"id": 1, "ipv6Address": "fd08::3%eth0"}}, "disableIpv6": true},
	} {
		proposal := maps.Clone(base)
		maps.Copy(proposal, bad)
		if r := send(proposal); r.Error != network.ErrInvalidReconcile.Error() {
			t.Fatalf("accepted malformed changes %v: %s (%s)", bad, r.Result, r.Error)
		}
	}
	if l, err := simhost.Read(); err != nil || l == nil || !l.Up || len(l.Device.Peers) != 1 || l.Device.Peers[0].AllowedIPs[0].String() != "10.8.0.42/32" {
		t.Fatalf("malformed proposal affected serving access: %v", err)
	}
	base["addressChanges"] = []message{change}
	requestToken(t, send(base), "snapshot")
}
