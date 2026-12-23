//go:build simhost

package api_test

import (
	"bufio"
	"encoding/json"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/api"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func TestMain(m *testing.M) {
	hooks.MaybeRunSupervisor()
	os.Exit(m.Run())
}

type message = map[string]any

type reply struct {
	Result  json.RawMessage
	Error   string
	Outcome network.Outcome
}

func simulatedManager(t *testing.T) *network.Manager {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("WG_TEST_HOST", dir)
	previous := simhost.Dir
	simhost.Dir = dir
	t.Cleanup(func() { simhost.Dir = previous })
	return managerOnCurrentHost(t)
}

func managerOnCurrentHost(t *testing.T) *network.Manager {
	t.Helper()
	m := network.NewManager(simhost.Dir)
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return m
}

// Interrupt shutdown before it can touch the peers and recover the same link.
func managerAfterCrash(t *testing.T, m *network.Manager) *network.Manager {
	t.Helper()
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("lookup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err == nil || !strings.Contains(err.Error(), "lookup") {
		t.Fatalf("expected interrupted teardown: %v", err)
	}
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	return managerOnCurrentHost(t)
}

func session(t *testing.T, m *network.Manager) (func(string, message) reply, func()) {
	t.Helper()
	server, client := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- api.Serve(server, server, m) }()
	closeSession := func() {
		if client != nil {
			client.Close()
			client = nil
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(closeSession)
	return rpc(t, client, client), closeSession
}

func rpc(t *testing.T, requests io.Writer, replies io.Reader) rpcCall {
	t.Helper()
	enc, reader := json.NewEncoder(requests), bufio.NewReader(replies)
	return func(method string, params message) reply {
		t.Helper()
		// Reusing the RPC id must not grant authority to resume a different request.
		if err := enc.Encode(message{"id": 1, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var r reply
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
}

func requestToken(t *testing.T, r reply, kind string) string {
	t.Helper()
	var d struct{ Kind, Token string }
	if json.Unmarshal(r.Result, &d) != nil || d.Kind != kind || d.Token == "" || r.Error != "" {
		t.Fatalf("expected %s, got %s (%s)", kind, r.Result, r.Error)
	}
	return d.Token
}

func begin(t *testing.T, call func(string, message) reply, intent, kind string) string {
	t.Helper()
	return requestToken(t, call("tunnel.reconcile", message{"name": "wg0", "intent": intent}), kind)
}

func proposeStart(t *testing.T, call func(string, message) reply, base message) (reply, string) {
	t.Helper()
	proposal := maps.Clone(base)
	delete(proposal, "name")
	proposal["fingerprint"] = strings.Repeat("a", 64)
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "boot", "resume": message{"token": begin(t, call, "boot", "cold"), "cold": proposal}})
	var request struct{ Kind, Token string }
	if json.Unmarshal(r.Result, &request) == nil && request.Kind == "snapshot" {
		r = call("tunnel.reconcile", message{"name": "wg0", "intent": "boot", "resume": message{"token": request.Token, "operation": "activate", "snapshot": proposal["fingerprint"]}})
		return r, "activate"
	}
	return r, "start"
}

func startServing(t *testing.T, call func(string, message) reply, base message) {
	t.Helper()
	r, operation := proposeStart(t, call, base)
	var link struct{ Request struct{ Kind, Token string } }
	if err := json.Unmarshal(r.Result, &link); err != nil || link.Request.Kind != "confirm" || link.Request.Token == "" {
		t.Fatalf("startup: %s (%s)", r.Result, r.Error)
	}
	r = call("tunnel.reconcile", message{"name": "wg0", "intent": "boot", "resume": message{"token": link.Request.Token, "operation": operation, "snapshot": strings.Repeat("a", 64)}})
	if r.Error != "" || !r.Outcome.Ready || !r.Outcome.AccessConfirmed {
		t.Fatalf("startup: %+v", r)
	}
}

func TestRestartWaitsForCurrentGrants(t *testing.T) {
	m := simulatedManager(t)
	call, _ := session(t, m)
	base := message{"name": "wg0", "kind": "wireguard",
		"device":       message{"privateKey": "Hx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8=", "listenPort": 51820},
		"network":      message{"ipv4Cidr": "10.8.0.0/24", "ipv6Cidr": "fd08::/64"},
		"routingTable": "off", "firewall": message{"enabled": false},
		"clients": []message{{"id": 1, "publicKey": "Hh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4=", "ipv4Address": "10.8.0.42", "ipv6Address": "fd08::2"}},
		"hooks":   message{"preDown": `echo 51901 > "$WG_TEST_HOST/occupied"`},
	}
	startServing(t, call, base)
	delete(base, "hooks")
	base["device"].(message)["listenPort"] = 51901
	base["warm"] = true
	if r := call("tunnel.prepare", base); r.Error == "" {
		t.Fatal("legacy preparation bypassed the resumable restart")
	}
	delete(base, "warm")
	delete(base, "name")
	restart := maps.Clone(base)
	restart["fingerprint"] = strings.Repeat("a", 64)
	start := message{"name": "wg0", "intent": "restart"}
	wait := func() string {
		t.Helper()
		restart["clients"] = base["clients"]
		r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": begin(t, call, "restart", "replacement"), "replacement": restart}})
		var data struct{ Kind, Token string }
		if err := json.Unmarshal(r.Result, &data); err != nil || data.Kind != "grants" || data.Token == "" || r.Outcome.Ready || r.Outcome.AccessConfirmed {
			t.Fatalf("expected a grant request before reporting access: %+v (%s)", r, r.Result)
		}
		return data.Token
	}
	checkPeers := func(want int) {
		t.Helper()
		link, err := simhost.Read()
		if err != nil || link == nil || !link.Up || link.Device.ListenPort != 51820 || len(link.Device.Peers) != want {
			t.Fatalf("expected original listener and %d peers (%v)", want, err)
		}
	}
	resume := func(name, token string, grants message) message {
		return message{"name": name, "intent": "restart", "resume": message{"token": token, "grants": grants}}
	}
	// The old peer remains on this unfiltered device during a failed read.
	// Keep both directions closed until a new grant snapshot is available.
	failed := wait()
	checkGrantGuards(t, true)
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": failed, "failure": "read failed"}})
	if !strings.Contains(r.Error, "read failed") || !strings.Contains(r.Error, "listen port") || r.Outcome.AccessConfirmed || !r.Outcome.SyncPending || r.Outcome.Next != network.Sync {
		t.Fatalf("read failure lost original rejection or pending access: %+v", r)
	}
	checkPeers(1)
	checkGrantGuards(t, true)
	token := wait()
	checkPeers(1)
	if r := call("tunnel.ready", message{"name": "wg0"}); string(r.Result) != "false" {
		t.Fatalf("probe during grant request: %+v", r)
	}
	current := base["clients"]
	base["clients"] = []message{}
	for _, bad := range []message{start, resume("wg1", token, base), resume("wg0", "stale", base)} {
		if r := call("tunnel.reconcile", bad); r.Error == "" {
			t.Fatal("accepted unrelated request")
		}
		checkPeers(1)
	}
	// Even a matching token must not consume the pending grant request
	// or remove the peer when the surrounding command is malformed.
	malformed := resume("wg0", token, base)
	malformed["clients"] = false
	want := network.Outcome{Operation: "reconcile", Intent: "restart", Generation: network.Unknown, RestartRequired: true, Next: network.Recover}
	if r := call("tunnel.reconcile", malformed); r.Error == "" || r.Outcome != want {
		t.Fatalf("malformed grant response: %+v", r)
	}
	checkPeers(1)
	for _, field := range []string{"addressPlan", "ticket", "addressChanges"} {
		base[field] = "unexpected"
		if r := call("tunnel.reconcile", resume("wg0", token, base)); r.Error == "" {
			t.Fatalf("accepted %s in grants", field)
		}
		delete(base, field)
		checkPeers(1)
	}
	if r := call("tunnel.reconcile", message{"name": "wg0", "intent": "boot"}); r.Error == "" {
		t.Fatal("accepted recovery while suspended")
	}
	checkPeers(1)
	r = call("tunnel.reconcile", resume("wg0", token, base))
	o := r.Outcome
	if report := o.Terminal; report == nil || report.Scope != "startup" || report.State != "previous" || report.Network == nil || report.Network.Port != 51820 {
		t.Fatalf("grant refresh lost the original operation or serving settings: %+v", report)
	}
	if !strings.Contains(r.Error, "listen port") || o.Operation != "prepare" || o.Generation != network.Retained || !o.AccessConfirmed || !o.RestartRequired || o.Ready {
		t.Fatalf("lost rejection or access proof: %+v", r)
	}
	checkPeers(0)
	checkGrantGuards(t, false)
	base["clients"] = current
	if r := call("tunnel.reconcile", resume("wg0", token, base)); r.Error == "" {
		t.Fatal("accepted duplicate")
	}
	checkPeers(0)
	base["clients"] = []message{}
	next := wait()
	if next == token {
		t.Fatal("reused token")
	}
	// The listener can change between the request and its answer. The
	// previous observation must not authorize writes to an unverified link.
	link, err := simhost.Read()
	if err != nil {
		t.Fatal(err)
	}
	link.Device.ListenPort = 51903
	if err := link.Write(); err != nil {
		t.Fatal(err)
	}
	base["clients"] = current
	r = call("tunnel.reconcile", resume("wg0", next, base))
	if !strings.Contains(r.Error, "listen port") || strings.Contains(r.Error, "retaining") || r.Outcome.Generation != network.Unknown || r.Outcome.Ready || r.Outcome.AccessConfirmed || r.Outcome.Next != network.Recover {
		t.Fatalf("unverified listener reported retained: %+v", r)
	}
	link, err = simhost.Read()
	if err != nil || link == nil || link.Device.ListenPort != 51903 || len(link.Device.Peers) > 0 {
		t.Fatalf("applied stale grants to a changed listener (%v)", err)
	}
}

func checkGrantGuards(t *testing.T, want bool) {
	t.Helper()
	for _, table := range []string{"iptables", "ip6tables"} {
		rules := hostLines(t, table)
		for _, match := range []string{"INPUT -i", "FORWARD -i", "FORWARD -o", "OUTPUT -o"} {
			guard := "-A " + match + ` wg0 -m comment --comment "wg-easy rebuild wg0" -j DROP`
			if slices.Contains(rules, guard) != want {
				t.Fatalf("%s guard %s, want present=%t: %v", table, match, want, rules)
			}
		}
	}
}
