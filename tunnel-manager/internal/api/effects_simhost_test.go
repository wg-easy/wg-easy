//go:build simhost

package api_test

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

// Discover the actual host writes, including repeated firewall changes.
// Fail on both sides of each write through the same RPC as the application.
func TestStartupEffects(t *testing.T) {
	base := servingSettings()
	base["firewall"] = message{"enabled": true}
	base["routingTable"], base["mtu"] = "600", 1300
	peer := base["clients"].([]message)[0]
	peer["serverAllowedIps"] = []string{"0.0.0.0/0"}

	start := func(t *testing.T, call rpcCall) {
		t.Helper()
		startServing(t, call, base)
		link, err := simhost.Read()
		if err != nil || link == nil || !link.Up || link.Device.ListenPort != 51820 || link.MTU != 1300 ||
			link.Defaults[netip.MustParsePrefix("0.0.0.0/0")] != 600 ||
			len(link.Device.Peers) != 1 || link.Device.Peers[0].PublicKey.String() != peer["publicKey"] {
			t.Fatalf("incorrect serving generation after startup: %v", err)
		}
		for _, table := range []string{"iptables", "ip6tables"} {
			rules := hostLines(t, table)
			if strings.Contains(strings.Join(rules, "\n"), "WG_CT_") {
				t.Fatalf("left a probe in %s after successful startup: %v", table, rules)
			}
			for _, chain := range []string{"INPUT", "FORWARD"} {
				if !slices.Contains(rules, "-A "+chain+" -i wg0 -j WG_CLIENTS_wg0") {
					t.Fatalf("missing %s %s filter after startup", table, chain)
				}
			}
		}
	}
	required := []string{
		"create wg0", "configure wg0 1", "address 10.8.0.1/24", "address fd08::1/64",
		"bind raise 51820", "default-route 0.0.0.0/0 600", "mtu 1300",
		"iptables-new-chain commit", "ip6tables-new-chain commit", "iptables commit", "ip6tables commit",
	}
	writes := controlWrites(t, required, func(call rpcCall) {
		start(t, call)
	})
	prepare := func(t *testing.T, call rpcCall) func() reply {
		return func() reply {
			r, _ := proposeStart(t, call, base)
			return r
		}
	}
	sweepWrites(t, writes, prepare, func(t *testing.T, call rpcCall, r reply) {
		if r.Outcome.Ready || r.Outcome.AccessProof != nil {
			t.Fatalf("confirmed failed startup: %+v", r.Outcome)
		}
		if link, err := simhost.Read(); err != nil || link != nil {
			t.Fatalf("unpublished generation left a link: %v", err)
		}
		for _, table := range []string{"iptables", "ip6tables"} {
			rules := hostLines(t, table)
			if len(rules) == 0 {
				continue
			}
			// A failed probe deletion may leave only its isolated chain.
			// The next start must recover it before installing any policy.
			chain, probe := strings.CutPrefix(rules[0], "-N WG_CT_")
			if !strings.Contains(r.Error, "before:"+table+"-probe-delete") || !probe || len(rules) != 2 ||
				rules[1] != "-A WG_CT_"+chain+" -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT" {
				t.Fatalf("unpublished generation left %s rules: %v", table, rules)
			}
		}
		start(t, call)
	})
}

func hostLines(t *testing.T, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(simhost.Dir, name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.FieldsFunc(string(data), func(r rune) bool { return r == '\n' })
}

func controlWrites(t *testing.T, required []string, run func(rpcCall)) []string {
	t.Helper()
	// Run the control even when selecting a single fault with go test -run.
	m := simulatedManager(t)
	call, closeSession := session(t, m)
	run(call)
	writes := hostLines(t, "effects")
	if !slices.Equal(writes, hostLines(t, "attempts")) {
		t.Fatalf("incomplete host trace: %v", writes)
	}
	for _, effect := range required {
		if !slices.Contains(writes, effect) {
			t.Fatalf("missing %q in successful trace: %v", effect, writes)
		}
	}
	closeSession()
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	return writes
}

type rpcCall = func(string, message) reply

func sweepWrites(t *testing.T, writes []string, prepare func(*testing.T, rpcCall) func() reply, check func(*testing.T, rpcCall, reply)) {
	t.Helper()
	for i, write := range writes {
		resource, _, _ := strings.Cut(write, " ")
		for _, when := range []string{"before", "after"} {
			fault := fmt.Sprintf("%s:%s@%d", when, resource, i+1)
			t.Run(fault, func(t *testing.T) {
				call, _ := session(t, simulatedManager(t))
				action := prepare(t, call)
				path := filepath.Join(simhost.Dir, "fault")
				if err := os.WriteFile(path, []byte(fault), 0600); err != nil {
					t.Fatal(err)
				}
				r := action()
				if !strings.Contains(r.Error, fault) || r.Outcome.Terminal == nil {
					t.Fatalf("expected terminal failure at %s: %+v (%s)", fault, r.Outcome, r.Error)
				}
				n := i
				if when == "after" {
					n++
				}
				effects := hostLines(t, "effects")
				attempts := hostLines(t, "attempts")
				if len(attempts) <= i || !slices.Equal(attempts[:i+1], writes[:i+1]) ||
					len(effects) <= n || effects[n] != "fault "+fault || !slices.Equal(effects[:n], writes[:n]) {
					t.Fatalf("unexpected attempts %v or effects %v", attempts, effects)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				check(t, call, r)
			})
		}
	}
}

// A lost acknowledgement and a failed write are different outcomes. In
// either case the retired key must be absent or contained, even if a filter
// update fails before the peer write. Only observation can prove absence.
func TestRevocationEffects(t *testing.T) {
	base := servingSettings()
	base["firewall"] = message{"enabled": true}
	key := base["clients"].([]message)[0]["publicKey"].(string)
	disabled := servingSettings()
	delete(disabled, "name")
	disabled["clients"] = []message{}
	disabled["firewall"] = base["firewall"]
	prepare := func(t *testing.T, call rpcCall) func() reply {
		t.Helper()
		startServing(t, call, base)
		if l, err := simhost.Read(); err != nil || l == nil || !l.Up || len(l.Device.Peers) != 1 || l.Device.Peers[0].PublicKey.String() != key {
			t.Fatalf("expected a live peer before removal: %v", err)
		}
		for _, file := range []string{"attempts", "effects"} {
			if err := os.Truncate(filepath.Join(simhost.Dir, file), 0); err != nil {
				t.Fatal(err)
			}
		}
		return func() reply {
			start := call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "revokedKeys": []string{key}})
			return call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "resume": message{"token": requestToken(t, start, "serving"), "serving": disabled}})
		}
	}
	writes := controlWrites(t, []string{"peers wg0", "iptables commit", "ip6tables commit"}, func(call rpcCall) {
		r := prepare(t, call)()
		if r.Error != "" || !r.Outcome.Ready {
			t.Fatalf("clean removal: %+v", r)
		}
		expectProof(t, r, "removed", key)
	})
	sweepWrites(t, writes, prepare, func(t *testing.T, call rpcCall, r reply) {
		l, err := simhost.Read()
		if err != nil {
			t.Fatal(err)
		}
		if l != nil && len(l.Device.Peers) > 0 && (l.Up || r.Outcome.AccessConfirmed || r.Outcome.AccessProof != nil) {
			t.Fatalf("retired key still active or incorrectly confirmed: %+v", r.Outcome)
		}
		if r.Outcome.AccessConfirmed {
			expectProof(t, r, "removed", key)
		}
		// Follow the same retry as the caller, preserving an unproven key.
		retry := message{"name": "wg0", "intent": "maintain"}
		if !r.Outcome.AccessConfirmed {
			retry["revokedKeys"] = []string{key}
		}
		rebuild := r.Outcome.Next == network.Rebuild
		kind := "serving"
		if rebuild {
			kind = "rebuild"
		}
		resume := func(request reply, kind, field string) reply {
			t.Helper()
			token := requestToken(t, request, kind)
			return call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain", "resume": message{"token": token, field: disabled}})
		}
		result := resume(call("tunnel.reconcile", retry), kind, "serving")
		if rebuild && result.Outcome.Terminal == nil {
			result = resume(result, "grants", "grants")
		}
		if !r.Outcome.AccessConfirmed {
			expectProof(t, result, "removed", key)
		}
		l, err = simhost.Read()
		if err != nil || l == nil || !l.Up || len(l.Device.Peers) != 0 || !result.Outcome.Ready || result.Error != "" {
			t.Fatalf("retry failed to restore service without the retired peer: %+v (%v)", result, err)
		}
	})
}
