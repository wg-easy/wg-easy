//go:build !simhost

package network_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
)

func TestRestartRechecksRoutedReplies(t *testing.T) {
	for _, tc := range []struct {
		when, repair, family string
		unfiltered, oldSite  bool
	}{
		{when: "after prepare", family: "IPv4"},
		{when: "PreDown", family: "IPv6"},
		{when: "PostDown", family: "IPv4"},
		{when: "PostDown", family: "IPv4", oldSite: true},
		{when: "PreDown", repair: "PostDown", family: "IPv6"},
		{when: "PostDown", repair: "PreUp", family: "IPv4"},
		{when: "PostDown", repair: "PostUp", family: "IPv4"},
		{when: "PostDown", family: "IPv4", unfiltered: true},
	} {
		t.Run(fmt.Sprintf("%s/%s/%s/oldSite=%t/unfiltered=%t", tc.when, tc.family, tc.repair, tc.oldSite, tc.unfiltered), func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-ct"
			private, module := privateXtablesModule(t, "libxt_conntrack.so")
			t.Setenv("WG_TEST_MODULE", module)
			t.Setenv("WG_TEST_PRIVATE", private)
			remove := `unlink "$WG_TEST_PRIVATE"`
			restore := `ln -sf "$WG_TEST_MODULE" "$WG_TEST_PRIVATE"`
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.Firewall.Enabled = new(!tc.unfiltered)
			// Renumbering turns this peer's own host address into a routed site.
			site, tool := "10.8.0.2/32", "iptables"
			if tc.family == "IPv6" {
				site, tool = "fd08::2/128", "ip6tables"
			}
			if tc.oldSite {
				site = "192.0.2.0/24"
			}
			s.Clients = testClients(testKey(t), site)
			switch tc.when {
			case "PreDown":
				s.Hooks.PreDown = remove
			case "PostDown":
				s.Hooks.PostDown = remove
			}
			if tc.repair == "PostDown" {
				s.Hooks.PostDown = restore
			}
			serving, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			s.Hooks = hooks.Commands{}
			switch tc.repair {
			case "PreUp":
				s.Hooks.PreUp = restore
			case "PostUp":
				s.Hooks.PostUp = restore
			}
			pool := *s.Network
			pool.IPv4CIDR, pool.IPv6CIDR = "10.19.0.0/24", "fd19::/64"
			s.Network = &pool
			s.ReplacementClients = append([]network.ClientSettings(nil), s.Clients...)
			s.ReplacementClients[0].IPv4Address, s.ReplacementClients[0].IPv6Address = "10.19.0.2", "fd19::2"
			var families []string
			if !tc.unfiltered {
				families = []string{tc.family}
			}
			proposal, err := m.PrepareRestart(name, families, s)
			if err != nil || proposal == nil {
				t.Fatalf("missing prepared restart: %v", err)
			}
			if tc.when == "after prepare" {
				if err := os.Remove(private); err != nil {
					t.Fatal(err)
				}
			}
			err = m.Recover(name, true)
			wantReject := !tc.unfiltered && tc.repair != "PreUp" && tc.repair != "PostDown"
			if err == nil {
				_, startErr := m.Activate(name, "wireguard", proposal.Ticket)
				if wantReject || startErr != nil {
					t.Fatalf("recovery accepted replacement; start returned %v", startErr)
				}
				if !tc.unfiltered && !strings.Contains(runCommand(t, tool, "-S", "WG_CLIENTS_"+name), "--ctdir REPLY") {
					t.Fatal("replacement filter lacks routed replies")
				}
				return
			}
			if !wantReject || !errors.Is(err, network.ErrRoutedReply) || errors.Is(err, network.ErrRestartRejected) == tc.oldSite {
				t.Fatalf("recovery with missing %s conntrack: %v", tc.family, err)
			}
			live, err := m.Status(name)
			if err != nil || tc.oldSite != (live == nil) {
				t.Fatalf("previous tunnel: %+v (%v)", live, err)
			}
			if live == nil {
				return
			}
			if !live.Up || (live.Index == serving.Index) != (tc.when != "PostDown") || m.Ready(t.Context(), name) != (tc.when != "PreDown") {
				t.Fatalf("previous generation after rejected restart: %+v", live)
			}
			peers := runCommand(t, "wg", "show", name, "allowed-ips")
			if !strings.HasPrefix(peers, s.Clients[0].PublicKey) || !strings.Contains(peers, "10.8.0.2/32") ||
				!strings.Contains(peers, "fd08::2/128") || strings.Contains(peers, "10.19.0.2/32") {
				t.Fatal("previous peer after rejected restart:", peers)
			}
		})
	}
}

func privateXtablesModule(t *testing.T, extension string) (private, module string) {
	t.Helper()
	dir := t.TempDir()
	// Each subtest can withdraw a single extension from its own xtables processes.
	libDir := os.Getenv("XTABLES_LIBDIR")
	if libDir == "" {
		libDir = "/usr/lib/xtables" // Packaged image.
	}
	libDir, err := filepath.Abs(libDir)
	if err != nil {
		t.Fatal(err)
	}
	module = filepath.Join(libDir, extension)
	if _, err := os.Stat(module); os.IsNotExist(err) {
		t.Skipf("requires the xtables module at %s", module)
	}
	entries, err := os.ReadDir(libDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if err := os.Symlink(filepath.Join(libDir, entry.Name()), filepath.Join(dir, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XTABLES_LIBDIR", dir)
	private = filepath.Join(dir, extension)
	return private, module
}

func TestStagedGatewayRechecksRoutedReplies(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-live-ct"
	private, module := privateXtablesModule(t, "libxt_conntrack.so")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	s.RoutingTable = "600"
	s.Clients = testClients(testKey(t), "192.0.2.0/24")
	// A hook restores the host filter snapshot, then removes the userspace
	// match. Listings still work because the snapshot predates the tunnel.
	snapshot := filepath.Join(t.TempDir(), "host.rules")
	saved, err := exec.Command("iptables-save", "-t", "filter").Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapshot, saved, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WG_TEST_SNAPSHOT", snapshot)
	t.Setenv("WG_TEST_PRIVATE", private)
	s.Hooks.PreDown = `iptables-restore < "$WG_TEST_SNAPSHOT" && unlink "$WG_TEST_PRIVATE"`
	serving, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	if rules := runCommand(t, "iptables", "-S", "WG_CLIENTS_"+name); !strings.Contains(rules, "--ctdir REPLY") {
		t.Fatal("serving filter lacks the routed reply:", rules)
	}
	// The save stages the gateway. Only the explicit restart runs PreDown.
	s.Clients[0].ServerAllowedIPs = append(s.Clients[0].ServerAllowedIPs, "0.0.0.0/0")
	s.Hooks = hooks.Commands{}
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrPendingDefaultRoutes) {
		t.Fatal(err)
	}
	err = replace(m, name, "wireguard", s, "IPv4")
	live, statusErr := m.Status(name)
	if !errors.Is(err, network.ErrRoutedReply) || !errors.Is(err, network.ErrRestartRejected) ||
		statusErr != nil || live == nil || !live.Up || live.Index != serving.Index || m.Ready(t.Context(), name) {
		t.Fatalf("explicit restart lost its serving generation (index %d): %+v (%v), apply: %v", serving.Index, live, statusErr, err)
	}
	if peers := runCommand(t, "wg", "show", name, "peers"); peers != s.Clients[0].PublicKey {
		t.Fatal("previous peer missing:", peers)
	}
	rules := runCommand(t, "iptables", "-S", "FORWARD")
	for _, direction := range []string{"-i", "-o"} {
		guard := fmt.Sprintf("-A FORWARD %s %s -m comment --comment \"wg-easy rebuild %s\" -j DROP", direction, name, name)
		if !strings.Contains(rules, guard) {
			t.Fatalf("missing guard %q after PreDown: %s", guard, rules)
		}
	}
	if err := os.Symlink(module, private); err != nil {
		t.Fatal(err)
	}
	if err := replace(m, name, "wireguard", s, "IPv4"); err != nil {
		t.Fatal("explicit restart retry after restoring conntrack:", err)
	}
	live, err = m.Status(name)
	if err != nil || live == nil || !live.Up || live.Index == serving.Index || !m.Ready(t.Context(), name) {
		t.Fatalf("corrected replacement: %+v (%v)", live, err)
	}
	if rules := runCommand(t, "iptables", "-S", "WG_CLIENTS_"+name); !strings.Contains(rules, "--ctdir REPLY") {
		t.Fatal("replacement filter lacks routed replies:", rules)
	}
	if route := runCommand(t, "ip", "-4", "route", "show", "table", s.RoutingTable, "default"); !strings.Contains(route, "default dev "+name) {
		t.Fatal("replacement gateway missing:", route)
	}
}

func TestRoutedReplyHandoff(t *testing.T) {
	for _, phase := range []string{"PreDown", "PostDown", "PreUp", "cold PreUp", "no routed site"} {
		t.Run(phase, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-ct-repair"
			private, module := privateXtablesModule(t, "libxt_conntrack.so")
			t.Setenv("WG_TEST_MODULE", module)
			t.Setenv("WG_TEST_PRIVATE", private)
			repair := `ln -s "$WG_TEST_MODULE" "$WG_TEST_PRIVATE"`
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.Firewall.Enabled = new(true)
			key := testKey(t)
			s.Clients = testClients(key)
			switch phase {
			case "PreDown":
				s.Hooks.PreDown = repair
			case "PostDown":
				s.Hooks.PostDown = repair
			}
			cold := phase == "cold PreUp"
			if !cold {
				if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
					t.Fatal(err)
				}
			}
			s.Hooks = hooks.Commands{}
			if phase == "PreUp" || cold {
				s.Hooks.PreUp = repair
			}
			if err := os.Remove(private); err != nil {
				t.Fatal(err)
			}
			var families []string
			if phase != "no routed site" {
				s.Clients = testClients(key, "2001:db8:20::/64")
				families = []string{"IPv6"}
			}
			ticket, err := m.PrepareStart(name, "wireguard", !cold, true, families, s)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.Activate(name, "wireguard", ticket); err != nil {
				t.Fatal(err)
			}
			rules := runCommand(t, "ip6tables", "-S", "WG_CLIENTS_"+name)
			if strings.Contains(rules, "--ctdir REPLY") != (len(families) > 0) || !m.Ready(t.Context(), name) {
				t.Fatalf("unexpected replacement filter: %s", rules)
			}
		})
	}
}

func TestRoutedReplyChangedAfterPreparation(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-ct-late"
	private, module := privateXtablesModule(t, "libxt_conntrack.so")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	// The caller includes sites that are masked by active peers and can
	// become effective on expiry. The installed policy alone omits them.
	s.Clients = testClients(testKey(t))
	ticket, err := m.PrepareStart(name, "wireguard", false, false, []string{"IPv6"}, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(private); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Activate(name, "wireguard", ticket); !errors.Is(err, network.ErrRoutedReply) {
		t.Fatalf("installed a policy without IPv6 routed replies: %v", err)
	}
	if live, err := m.Status(name); err != nil || live != nil || m.Ready(t.Context(), name) {
		t.Fatalf("unverified filter left a serving link: %+v (%v)", live, err)
	}
	if err := os.Symlink(module, private); err != nil {
		t.Fatal(err)
	}
	if err := replace(m, name, "wireguard", s, "IPv6"); err != nil {
		t.Fatal(err)
	}
}
