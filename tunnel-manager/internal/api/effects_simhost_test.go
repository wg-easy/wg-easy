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

	read := func(t *testing.T, name string) []string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(simhost.Dir, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return strings.FieldsFunc(string(data), func(r rune) bool { return r == '\n' })
	}
	start := func(t *testing.T, call func(string, message) reply) {
		t.Helper()
		startServing(t, call, base)
		link, err := simhost.Read()
		if err != nil || link == nil || !link.Up || link.Device.ListenPort != 51820 || link.MTU != 1300 ||
			link.Defaults[netip.MustParsePrefix("0.0.0.0/0")] != 600 ||
			len(link.Device.Peers) != 1 || link.Device.Peers[0].PublicKey.String() != peer["publicKey"] {
			t.Fatalf("incorrect serving generation after startup: %v", err)
		}
		for _, table := range []string{"iptables", "ip6tables"} {
			rules := read(t, table)
			for _, chain := range []string{"INPUT", "FORWARD"} {
				if !slices.Contains(rules, "-A "+chain+" -i wg0 -j WG_CLIENTS_wg0") {
					t.Fatalf("missing %s %s filter after startup", table, chain)
				}
			}
		}
	}
	// Run the control even when selecting a single fault with go test -run.
	m := simulatedManager(t)
	control, closeControl := session(t, m)
	start(t, control)
	writes := read(t, "effects")
	if !slices.Equal(writes, read(t, "attempts")) {
		t.Fatalf("incomplete startup trace: %v", writes)
	}
	// A direct write would disappear from both traces. Keep the essential
	// operations covered without prescribing their order or total count.
	for _, required := range []string{
		"create wg0", "configure wg0 1", "address 10.8.0.1/24", "address fd08::1/64",
		"bind raise 51820", "default-route 0.0.0.0/0 600", "mtu 1300",
		"iptables-new-chain commit", "ip6tables-new-chain commit", "iptables commit", "ip6tables commit",
	} {
		if !slices.Contains(writes, required) {
			t.Fatalf("missing %q in successful startup trace: %v", required, writes)
		}
	}
	closeControl()
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	for i, write := range writes {
		resource, _, _ := strings.Cut(write, " ")
		for _, when := range []string{"before", "after"} {
			fault := fmt.Sprintf("%s:%s@%d", when, resource, i+1)
			t.Run(fault, func(t *testing.T) {
				call, _ := session(t, simulatedManager(t))
				path := filepath.Join(simhost.Dir, "fault")
				if err := os.WriteFile(path, []byte(fault), 0600); err != nil {
					t.Fatal(err)
				}
				r := proposeStart(t, call, base)
				if !strings.Contains(r.Error, fault) || r.Outcome.Terminal == nil || r.Outcome.Ready || r.Outcome.AccessProof != nil {
					t.Fatalf("expected unconfirmed startup at %s: %+v (%s)", fault, r.Outcome, r.Error)
				}
				n := i
				if when == "after" {
					n++
				}
				effects := read(t, "effects")
				attempts := read(t, "attempts")
				if len(attempts) <= i || !slices.Equal(attempts[:i+1], writes[:i+1]) ||
					len(effects) <= n || effects[n] != "fault "+fault || !slices.Equal(effects[:n], writes[:n]) {
					t.Fatalf("unexpected startup attempts %v or effects %v", attempts, effects)
				}
				if link, err := simhost.Read(); err != nil || link != nil || len(read(t, "iptables"))+len(read(t, "ip6tables")) != 0 {
					t.Fatalf("unpublished generation left a link or firewall rules: %v", err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				start(t, call)
			})
		}
	}
}
