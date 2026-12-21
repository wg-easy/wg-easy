//go:build !simhost

package network_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
)

func TestReplacementGatewayAfterDownHooks(t *testing.T) {
	for _, gateway := range []struct {
		name, table, site, occupy, free string
		conflict                        error
	}{
		{"numeric default", "600", "0.0.0.0/0", "ip route add default dev lo table 600", "ip route del default dev lo table 600", network.ErrRouteConflict},
		{"automatic priority", "auto", "::/0", "ip -6 rule add pref 32765 lookup 600", "ip -6 rule del pref 32765 lookup 600", policy.ErrPriorities},
		{"automatic tables", "auto", "::/0", `touch "$WG_TEST_BLOCK_MANGLE"`, `unlink "$WG_TEST_BLOCK_MANGLE"`, nil},
		{"gateway match", "auto", "::/0", `unlink "$WG_TEST_GATEWAY_MATCH"`, `ln -s "$WG_TEST_MATCH_SOURCE" "$WG_TEST_GATEWAY_MATCH"`, nil},
	} {
		for _, phase := range []string{"PreDown", "PostDown"} {
			for _, repair := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/PreUp=%t", gateway.name, phase, repair), func(t *testing.T) {
					enterNetworkNamespace(t)
					const name = "wg-stage-gw"
					runCommand(t, "ip", "link", "set", "lo", "up")
					dir := t.TempDir()
					log := filepath.Join(dir, "hook-runs")
					output := hookPath(t, "HOOK_LOG", log)
					if gateway.name == "gateway match" {
						path, source := privateXtablesModule(t, "libxt_addrtype.so")
						t.Setenv("WG_TEST_GATEWAY_MATCH", path)
						t.Setenv("WG_TEST_MATCH_SOURCE", source)
					}
					if gateway.name == "automatic tables" {
						binary, err := exec.LookPath("ip6tables")
						if err != nil {
							t.Fatal(err)
						}
						script := "#!/bin/sh\nif [ -e \"$WG_TEST_BLOCK_MANGLE\" ] && [ \"$3 $4\" = '-t mangle' ]; then exit 3; fi\nexec \"$REAL_IP6TABLES\" \"$@\"\n"
						if err := os.WriteFile(filepath.Join(dir, "ip6tables"), []byte(script), 0700); err != nil {
							t.Fatal(err)
						}
						t.Setenv("REAL_IP6TABLES", binary)
						t.Setenv("WG_TEST_BLOCK_MANGLE", filepath.Join(dir, "blocked"))
						t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
					}
					m := testManager(t, dir)
					s := testStartup(t)
					s.RoutingTable = gateway.table
					moveTable := gateway.table == "600" && phase == "PostDown"
					if moveTable {
						s.RoutingTable = "off"
					}
					key := testKey(t)
					s.Clients = testClients(key)
					down := gateway.occupy + " && echo ran >> " + output
					if phase == "PreDown" {
						s.Hooks.PreDown = down
					} else {
						s.Hooks.PostDown = down
					}
					original, err := m.StartTunnel(name, "wireguard", s)
					if err != nil {
						t.Fatal(err)
					}
					if moveTable {
						// A live table change leaves the original down hook's
						// environment intact, but rollback must restore table 500.
						s.RoutingTable = "500"
						if err := m.ApplySettings(name, s); err != nil {
							t.Fatal(err)
						}
						s.RoutingTable = gateway.table
					}
					s.Hooks = hooks.Commands{}
					if repair {
						s.Hooks.PreUp = gateway.free
					}
					pool := *s.Network
					pool.IPv4CIDR = "10.19.0.0/24"
					s.Network = &pool
					s.Clients = testClients(key, gateway.site)
					s.ReplacementClients = testClients(key, gateway.site)
					s.ReplacementClients[0].IPv4Address = "10.19.0.2"
					prepare := func() {
						t.Helper()
						if _, err := m.PrepareRestart(name, nil, s); err != nil {
							t.Fatal(err)
						}
					}
					prepare()
					err = m.Recover(name, true)
					if !repair {
						if !errors.Is(err, network.ErrRestartRejected) ||
							(gateway.conflict != nil && !errors.Is(err, gateway.conflict)) ||
							(gateway.name == "automatic tables" && !strings.Contains(err.Error(), "-t mangle")) ||
							(gateway.name == "gateway match" && !strings.Contains(err.Error(), "addrtype")) {
							t.Fatalf("recovery after %s occupied the gateway: %v", phase, err)
						}
						live, statusErr := m.Status(name)
						if statusErr != nil || live == nil || !live.Up || (phase == "PreDown" && live.Index != original.Index) || m.Ready(t.Context(), name) != (phase == "PostDown") {
							t.Fatalf("previous serving generation: %+v (%v)", live, statusErr)
						}
						if runCommand(t, "wg", "show", name, "peers") != s.Clients[0].PublicKey ||
							!strings.Contains(runCommand(t, "ip", "-4", "addr", "show", "dev", name), "10.8.0.1/24") {
							t.Fatal("previous peer or pool missing")
						}
						if moveTable {
							if got := runCommand(t, "ip", "-4", "route", "show", "table", "500"); !strings.Contains(got, "10.8.0.2 dev "+name) {
								t.Fatal("rollback lost the serving routing table:", got)
							}
						}
						// No hook remains to release the resource. Recheck before
						// touching either the retained or the restored generation.
						if _, err := m.PrepareStart(name, "wireguard", true, true, nil, s); err == nil ||
							(gateway.conflict != nil && !errors.Is(err, gateway.conflict)) {
							t.Fatalf("second gateway rejection: %v", err)
						}
						again, statusErr := m.Status(name)
						if statusErr != nil || again == nil || !again.Owned || !again.Up || again.Index != live.Index ||
							m.Outcome(name).Generation != network.Retained || m.Ready(t.Context(), name) != (phase == "PostDown") {
							t.Fatalf("second rejection changed the serving generation: %+v (%v)", again, statusErr)
						}
						grants := strings.Fields(runCommand(t, "wg", "show", name, "allowed-ips"))
						if len(grants) != 3 || grants[0] != s.Clients[0].PublicKey ||
							!slices.Contains(grants, "10.8.0.2/32") || !slices.Contains(grants, "fd08::2/128") {
							t.Fatalf("wrong serving grants after second rejection: %v", grants)
						}
						runCommand(t, "bash", "-ec", gateway.free)
						prepare()
						err = m.Recover(name, true)
					}
					if err != nil {
						t.Fatal(err)
					}
					s.Clients = s.ReplacementClients
					if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
						t.Fatal(err)
					}
					if got := runCommand(t, "ip", "-4", "addr", "show", "dev", name); !strings.Contains(got, "10.19.0.1/24") {
						t.Fatal("missing replacement pool:", got)
					}
					if gateway.table == "auto" {
						if got := runCommand(t, "ip", "-6", "route", "get", "2001:db8:1::1"); !strings.Contains(got, "dev "+name) {
							t.Fatal("missing automatic gateway:", got)
						}
					} else if got := runCommand(t, "ip", "-4", "route", "show", "table", gateway.table, "default"); !strings.Contains(got, "default dev "+name) {
						t.Fatal("missing numeric gateway:", got)
					}
					if data, err := os.ReadFile(log); err != nil || string(data) != "ran\n" {
						t.Fatalf("completed %s log = %q (%v)", phase, data, err)
					}
				})
			}
		}
	}
}

func TestAutomaticDefaultConflictAfterPostUp(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "set", "lo", "up")
	const name = "wg-conflict"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	key := testKey(t)
	s.Clients = testClients(key, "::/0", "192.0.2.0/24")
	s.Hooks.PreUp = "ip route add 192.0.2.0/24 dev lo"
	s.Hooks.PostUp = "ip -6 route replace default dev lo table 51820 metric 1024"

	err := replace(m, name, "wireguard", s)
	if !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), "::/0") {
		t.Fatalf("expected a fatal automatic default conflict after PostUp, got %v", err)
	}
	if link, err := m.Status(name); err != nil || link != nil {
		t.Fatalf("incomplete tunnel survived: %+v (%v)", link, err)
	}
	if got := runCommand(t, "ip", "-6", "rule"); strings.Contains(got, "51820") || strings.Contains(got, "suppress_prefixlength") {
		t.Fatal("gateway rules survived teardown:", got)
	}
	if got := runCommand(t, "ip", "-6", "route", "show", "table", "51820"); !strings.Contains(got, "default dev lo") {
		t.Fatal("teardown disturbed the host default:", got)
	}

	s.Hooks = hooks.Commands{}
	s.Clients[0].ServerAllowedIPs = []string{"::/0"}
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal("retry with corrected settings:", err)
	}
	if got := runCommand(t, "ip", "-6", "route", "get", "2001:db8::1"); !strings.Contains(got, "dev "+name) {
		t.Fatal("missing automatic default after retry:", got)
	}
}

func TestPostUpChangesAutomaticGateway(t *testing.T) {
	for _, change := range []struct{ kind, command string }{
		{"mark", "wg set %i fwmark 606"},
		{"table", "ip -6 rule add pref 100 from fd08::/64 lookup 51820"},
		{"blocks UDP mark", "ip -4 rule add pref 100 fwmark 51820 prohibit"},
		{"priority", "ip -6 rule del pref 32765 && ip -6 rule add pref 32765 lookup 600"},
	} {
		t.Run(change.kind, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-post-gw"
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.RoutingTable = "auto"
			s.Clients = testClients(testKey(t), "::/0")
			s.Hooks.PostUp = change.command
			if _, err := m.StartTunnel(name, "wireguard", s); err == nil || !strings.Contains(err.Error(), change.kind) {
				t.Fatalf("changed gateway %s: %v", change.kind, err)
			}
			if link, err := m.Status(name); err != nil || link != nil || m.Ready(t.Context(), name) {
				t.Fatalf("incomplete gateway survived: %+v (%v)", link, err)
			}
			if change.kind == "table" {
				if got := runCommand(t, "ip", "-6", "rule"); !strings.Contains(got, "from fd08::/64 lookup 51820") {
					t.Fatal("lost operator lookup:", got)
				}
			}
			if change.kind == "priority" {
				if got := runCommand(t, "ip", "-6", "rule"); !strings.Contains(got, "lookup 600") {
					t.Fatal("lost operator rule:", got)
				}
				runCommand(t, "ip", "-6", "rule", "del", "pref", "32765", "lookup", "600")
			}
			s.Hooks = hooks.Commands{}
			if err := replace(m, name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAutomaticGatewayChecksTablesBeforeRestart(t *testing.T) {
	t.Run("enable", func(t *testing.T) { testGatewayRestartTables(t, false) })
	t.Run("withdraw", func(t *testing.T) { testGatewayRestartTables(t, true) })
}

func TestAutomaticGatewayChecksExtensions(t *testing.T) {
	for _, module := range []string{"addrtype", "udp", "mark", "connmark", "comment", "CONNMARK"} {
		t.Run(module, func(t *testing.T) { testGatewayExtension(t, module, "::/0") })
	}
}

func testGatewayExtension(t *testing.T, module, site string) {
	t.Helper()
	enterNetworkNamespace(t)
	if module == "MARK" {
		setNamespaceSysctl(t, "sys/net/ipv4/conf/all/src_valid_mark", "1")
	}
	const name = "wg-gw-ext"
	private, _ := privateXtablesModule(t, "libxt_"+module+".so")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Clients = testClients(testKey(t))
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(private); err != nil {
		t.Fatal(err)
	}
	s.Clients[0].ServerAllowedIPs = []string{site}
	err = replace(m, name, "wireguard", s)
	live, statusErr := m.Status(name)
	if err == nil || !strings.Contains(err.Error(), " -C ") || statusErr != nil || live == nil || !live.Up || live.Index != original.Index || !m.Ready(t.Context(), name) {
		t.Fatalf("applying a gateway without %s: %v; original index %d, serving %+v (%v)", module, err, original.Index, live, statusErr)
	}
	if got := runCommand(t, "wg", "show", name, "peers"); got != s.Clients[0].PublicKey {
		t.Fatal("serving peer missing:", got)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	if err := m.CheckStart(name, "wireguard", nil, s); err == nil || !strings.Contains(err.Error(), " -C ") {
		t.Fatalf("cold gateway without %s: %v", module, err)
	}
	if module == "MARK" {
		// Only the IPv4 gateway marks unsolicited listener traffic.
		s.Clients[0].ServerAllowedIPs = []string{"::/0"}
		if err := m.CheckStart(name, "wireguard", nil, s); err != nil {
			t.Fatal("IPv6 gateway without the IPv4 listener target:", err)
		}
		if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWithdrawPreviouslyRemovedGatewayRule(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-gw-withdraw"
	private, source := privateXtablesModule(t, "libxt_connmark.so")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Clients = testClients(testKey(t), "::/0")
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	s.Clients[0].ServerAllowedIPs = nil
	if err := os.Remove(private); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), "connmark") {
		t.Fatalf("withdrawing a live rule without its match: %v", err)
	}
	if live, err := m.Status(name); err != nil || live == nil || live.Index != original.Index || !m.Ready(t.Context(), name) {
		t.Fatalf("failed withdrawal disrupted the serving gateway: %+v (%v)", live, err)
	}
	if err := os.Symlink(source, private); err != nil {
		t.Fatal(err)
	}
	rules := runCommand(t, "ip6tables", "-t", "mangle", "-S", "PREROUTING")
	position := 0
	for line := range strings.SplitSeq(rules, "\n") {
		if !strings.HasPrefix(line, "-A PREROUTING ") {
			continue
		}
		position++
		if strings.Contains(line, " -m connmark ") {
			runCommand(t, "ip6tables", "-t", "mangle", "-D", "PREROUTING", strconv.Itoa(position))
			break
		}
	}
	if !strings.Contains(rules, " -m connmark ") {
		t.Fatal("gateway restore rule missing:", rules)
	}
	if err := os.Remove(private); err != nil {
		t.Fatal(err)
	}
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal("withdrawing an already absent rule:", err)
	}
	if !m.Ready(t.Context(), name) || runCommand(t, "wg", "show", name, "peers") != s.Clients[0].PublicKey {
		t.Fatal("replacement without gateway is not serving")
	}
	if rules := runCommand(t, "ip6tables", "-t", "mangle", "-S"); strings.Contains(rules, "wg-easy-") {
		t.Fatal("gateway rule survived withdrawal:", rules)
	}
}

func TestGatewayPreDownRestoresCleanupExtension(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-gw-repair"
	private, source := privateXtablesModule(t, "libxt_connmark.so")
	restore := "ln -s " + hookPath(t, "MODULE", source) + " " + hookPath(t, "LINK", private)
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Hooks.PreDown = restore
	s.Clients = testClients(testKey(t), "::/0")
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(private); err != nil {
		t.Fatal(err)
	}
	s.Hooks = hooks.Commands{}
	s.Clients[0].ServerAllowedIPs = nil
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal("PreDown can restore the old rule's match before cleanup:", err)
	}
	if !m.Ready(t.Context(), name) || runCommand(t, "wg", "show", name, "peers") != s.Clients[0].PublicKey {
		t.Fatal("replacement after PreDown repair is not serving")
	}
}

func TestRestartChecksGatewaySourceMark(t *testing.T) {
	t.Run("IPv4 listener target", func(t *testing.T) { testGatewayExtension(t, "MARK", "0.0.0.0/0") })
	t.Run("down operator link", func(t *testing.T) {
		enterNetworkNamespace(t)
		setNamespaceSysctl(t, "sys/net/ipv4/conf/all/src_valid_mark", "1")
		const name = "wg-down"
		m := testManager(t, t.TempDir())
		s := testStartup(t)
		s.Clients = testClients(testKey(t))
		if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
			t.Fatal(err)
		}
		runCommand(t, "ip", "link", "set", name, "down")
		s.RoutingTable = "auto"
		s.Clients[0].ServerAllowedIPs = []string{"0.0.0.0/0"}
		if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRebuildRequired) {
			t.Fatalf("live update on down link: %v", err)
		}
		if err := replace(m, name, "wireguard", s); err != nil {
			t.Fatal(err)
		}
		if got := runCommand(t, "ip", "route", "get", "192.0.2.1"); !strings.Contains(got, "dev "+name) {
			t.Fatal("automatic default missing:", got)
		}
	})
	enterNetworkNamespace(t)
	const knob = "sys/net/ipv4/conf/all/src_valid_mark"
	setNamespaceSysctl(t, knob, "0")
	if f, err := os.OpenFile(filepath.Join("/proc", knob), os.O_WRONLY, 0); err == nil {
		closeTestResource(t, f)
		t.Skip("requires a read-only /proc/sys")
	}
	const name = "wg-mark-check"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Clients = testClients(testKey(t), "0.0.0.0/0")
	if err := m.CheckStart(name, "wireguard", nil, s); err == nil || !strings.Contains(err.Error(), "src_valid_mark") {
		t.Fatalf("cold IPv4 gateway preflight with a read-only source mark: %v", err)
	}
	s.Clients[0].ServerAllowedIPs = []string{"::/0"}
	if err := m.CheckStart(name, "wireguard", nil, s); err != nil {
		t.Fatalf("cold IPv6 gateway needed the IPv4 source mark: %v", err)
	}
	s.Clients[0].ServerAllowedIPs = nil
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	s.Clients[0].ServerAllowedIPs = []string{"::/0"}
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("IPv6 gateway needed the IPv4 source mark: %v", err)
	}
	s.Clients[0].ServerAllowedIPs = []string{"0.0.0.0/0"}
	if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), "src_valid_mark") {
		t.Fatalf("IPv4 gateway preflight with a read-only source mark: %v", err)
	}
	if serving, err := m.Status(name); err != nil || serving == nil || serving.Index != link.Index || !m.Ready(t.Context(), name) {
		t.Fatalf("preflight disrupted the serving tunnel: %+v (%v)", serving, err)
	}
}

func testGatewayRestartTables(t *testing.T, withdraw bool) {
	enterNetworkNamespace(t)
	const name = "wg-gw-check"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Clients = testClients(testKey(t))
	if withdraw {
		s.Clients[0].ServerAllowedIPs = []string{"::/0"}
	}
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$3 $4\" = '-t mangle' ]; then exit 3; fi\nexec \"$REAL_IP6TABLES\" \"$@\"\n"
	binary, err := exec.LookPath("ip6tables")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ip6tables"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_IP6TABLES", binary)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	if withdraw {
		s.Clients[0].ServerAllowedIPs = nil
	} else {
		s.Clients[0].ServerAllowedIPs = []string{"::/0"}
	}
	if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), "-t mangle") {
		t.Fatalf("preflight with missing IPv6 mangle table: %v", err)
	}
	if err := replace(m, name, "wireguard", s); err == nil || !strings.Contains(err.Error(), "-t mangle") {
		t.Fatalf("apply with missing IPv6 mangle table: %v", err)
	}
	if serving, err := m.Status(name); err != nil || serving == nil || serving.Index != link.Index || !serving.Up {
		t.Fatalf("gateway preflight disrupted the serving interface: %+v (%v)", serving, err)
	}
	if !withdraw {
		if err := m.Stop(name); err != nil {
			t.Fatal(err)
		}
		if err := m.CheckStart(name, "wireguard", nil, s); err == nil || !strings.Contains(err.Error(), "-t mangle") {
			t.Fatalf("cold gateway preflight with missing IPv6 mangle table: %v", err)
		}
	}
}

func TestColdGatewayPriorities(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Clients = testClients(testKey(t), "::/0")
	s.RoutingTable = "auto"
	const name = "wg-cold-gw"
	// Installing a rule at an unresolved goto target would make Linux
	// skip the operator's policy between the jump and the new rule.
	for _, target := range []string{"32764", "32765"} {
		runCommand(t, "ip", "-6", "rule", "add", "pref", "100", "goto", target)
		if err := m.CheckStart(name, "wireguard", nil, s); !errors.Is(err, policy.ErrPriorities) || !strings.Contains(err.Error(), target) {
			t.Errorf("cold gateway accepted a jump to %s: %v", target, err)
		}
		runCommand(t, "ip", "-6", "rule", "del", "pref", "100")
	}
	runCommand(t, "ip", "-6", "rule", "add", "pref", "32765", "lookup", "100")
	if err := m.CheckStart(name, "wireguard", nil, s); err == nil || !strings.Contains(err.Error(), "priorit") {
		t.Fatalf("cold gateway accepted an occupied priority: %v", err)
	}
	s.Hooks.PreUp = "ip -6 rule del pref 32765"
	if err := m.CheckStart(name, "wireguard", nil, s); err != nil {
		t.Fatal("PreUp can free the gateway priority:", err)
	}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
}

func TestAutomaticGatewayRecovery(t *testing.T) {
	const name = "wg-gateway"
	if dir := os.Getenv("WG_TEST_GATEWAY_DIR"); dir != "" {
		runtime.LockOSThread()
		m := network.NewManager(dir)
		s := testStartup(t)
		s.RoutingTable = "auto"
		key := testKey(t)
		s.Clients = testClients(key, "::/0")
		s.Hooks = hooks.Commands{PreUp: "wg set %i fwmark 600"}
		link, err := m.StartTunnel(name, "wireguard", s)
		if err != nil {
			t.Fatal(err)
		}
		s.Clients[0].ServerAllowedIPs = append(s.Clients[0].ServerAllowedIPs, "0.0.0.0/0")
		// With no proposed PreUp hook, priorities must be free now.
		s.Hooks.PreUp = ""
		if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), "priorities") {
			t.Fatalf("expected a priority conflict: %v", err)
		}
		if current, err := m.Status(name); err != nil || current == nil || current.Index != link.Index {
			t.Fatalf("restart disturbed the working link: %+v (%v)", current, err)
		}
		if got := runCommand(t, "ip", "-6", "route", "show", "table", "602"); !strings.Contains(got, "default dev "+name) {
			t.Fatal("missing gateway default:", got)
		}
		t.Fatal(syscall.Kill(os.Getpid(), syscall.SIGKILL))
	}

	enterNetworkNamespace(t)
	for _, bin := range []string{"ip", "wg", "ip6tables", "bash"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("requires %s", bin)
		}
	}
	runCommand(t, "ip", "link", "set", "lo", "up")
	runCommand(t, "ip", "-4", "rule", "add", "pref", "32765", "lookup", "600")
	runCommand(t, "ip", "-6", "route", "add", "2001:db8:1::/64", "dev", "lo", "table", "601")
	dir := t.TempDir()
	child := exec.Command(os.Args[0], "-test.run=^TestAutomaticGatewayRecovery$")
	child.Env = append(os.Environ(), "WG_TEST_GATEWAY_DIR="+dir)
	out, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected manager SIGKILL: %s (%v)", out, err)
	}
	for _, table := range []string{"raw", "mangle"} {
		if got := runCommand(t, "ip6tables", "-t", table, "-S"); !strings.Contains(got, "wg-easy-") {
			t.Fatal("missing gateway filter:", got)
		}
	}
	// An older journal identifies the original UDP-wide restore by its kind.
	// Recover that exact rule alongside the current generation's narrower one.
	withTestJournal(t, dir, func(journal *state.HookJournal) {
		record, err := journal.Read(name)
		if err != nil {
			t.Fatal(err)
		}
		runCommand(t, "ip6tables", "-t", "mangle", "-A", "PREROUTING", "-p", "udp", "-m", "comment", "--comment", record.Gateway.Tag, "-j", "CONNMARK", "--restore-mark")
		record.Gateway.Filters = append(record.Gateway.Filters, firewall.GatewayRule{Kind: "restore-mark", IPv6: true})
		if err := journal.Save(record, record.Phase); err != nil {
			t.Fatal(err)
		}
	})
	// Keep protocol, table, mark, priority and inversion. Adding just one
	// selector makes this a host rule that must survive recovery.
	selector := []string{"pref", "32765", "not", "fwmark", "600", "lookup", "602", "protocol", "242"}
	runCommand(t, "ip", append([]string{"-6", "rule", "del"}, selector...)...)
	runCommand(t, "ip", append(append([]string{"-6", "rule", "add"}, selector...), "ipproto", "tcp")...)
	// A userspace daemon can already have dropped its TUN on parent death.
	if link, err := netlink.LinkByName(name); err == nil {
		if err := netlink.LinkDel(link); err != nil {
			t.Fatal(err)
		}
	} else if _, missing := errors.AsType[netlink.LinkNotFoundError](err); !missing {
		t.Fatal(err)
	}
	m := testManager(t, dir)
	if err := m.Recover("wg-new", false); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "ip", "-6", "rule", "list"); strings.Contains(got, "suppress_prefixlength") || !strings.Contains(got, "ipproto tcp") {
		t.Fatal("incorrect routing rules after recovery:", got)
	}
	for _, table := range []string{"raw", "mangle"} {
		if got := runCommand(t, "ip6tables", "-t", table, "-S"); strings.Contains(got, "wg-easy-") {
			t.Fatal("gateway filter survived recovery:", got)
		}
	}
}

func TestPresetMarkRequiresSocketEgress(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan")
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "700", "unreachable")
	const name = "wg-marked"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Hooks.PreUp = "wg set %i fwmark 700"
	s.Clients = testClients(testKey(t), "::/0")
	s.Clients[0].ServerEndpoint = new("198.51.100.1:51821")
	if _, err := m.StartTunnel(name, "wireguard", s); !errors.Is(err, policy.ErrMark) || m.Ready(t.Context(), name) {
		t.Fatalf("terminal mark accepted, ready=%t: %v", m.Ready(t.Context(), name), err)
	}
	// An empty table falls through to the same unreachable rule.
	runCommand(t, "ip", "rule", "add", "pref", "99", "fwmark", "700", "lookup", "600")
	if err := replace(m, name, "wireguard", s); !errors.Is(err, policy.ErrMark) || m.Ready(t.Context(), name) {
		t.Fatalf("empty table hid a blocked mark: %v", err)
	}
	// A definite jump bypasses even a populated table. A TCP-only
	// jump leaves the UDP socket free to use the operator's rule.
	runCommand(t, "ip", "route", "add", "default", "table", "600", "dev", "wan")
	runCommand(t, "ip", "rule", "add", "pref", "98", "goto", "100")
	if err := replace(m, name, "wireguard", s); !errors.Is(err, policy.ErrMark) || m.Ready(t.Context(), name) {
		t.Fatalf("unconditional goto hid a blocked mark: %v", err)
	}
	runCommand(t, "ip", "rule", "del", "pref", "98")
	runCommand(t, "ip", "rule", "add", "pref", "98", "ipproto", "tcp", "goto", "100")
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "ip", "route", "get", "198.51.100.1", "mark", "700", "ipproto", "udp", "sport", "51820", "dport", "51821"); !strings.Contains(got, "dev wan table 600") {
		t.Fatal("lost deliberate mark routing:", got)
	}
}

// Mark allocation must work even when a pending hook could free rule priorities.
func occupySocketMarks(t *testing.T) {
	t.Helper()
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "0/1", "table", "600")
	runCommand(t, "ip", "rule", "add", "pref", "101", "fwmark", "1/1", "table", "601")
}

func TestRestartPreflightsAutomaticMark(t *testing.T) {
	for _, tc := range []struct{ name, table, preUp string }{
		{"manager mark", "auto", "true"},
		{"changed hook table", "100", `if [[ $TABLE == 100 ]]; then wg set %i fwmark 700; fi`},
		{"hook mark", "auto", "true # comment\n" + `if [[ $TABLE == auto && -z $MTU ]] && grep -q "AllowedIPs = .*::/0$" "$CONFIG_FILE"; then wg set %i fwmark 700; fi`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			m := testManager(t, t.TempDir())
			const name = "wg-mark-check"
			s := testStartup(t)
			s.RoutingTable, s.Hooks.PreUp = tc.table, tc.preUp
			key := testKey(t)
			s.Clients = testClients(key)
			if tc.name == "hook mark" {
				s.Clients[0].ServerAllowedIPs = []string{"::/0"}
			}
			link, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			// An IPv6 gateway needs a socket mark compatible with IPv4 rules too.
			occupySocketMarks(t)
			s.RoutingTable = "auto"
			s.Clients[0].ServerAllowedIPs = []string{"::/0"}
			if tc.name != "hook mark" {
				if err := replace(m, name, "wireguard", s); !errors.Is(err, policy.ErrMark) {
					t.Fatalf("restart = %v, want mark conflict", err)
				}
				if live, err := m.Status(name); err != nil || live == nil || !live.Up || live.Index != link.Index {
					t.Fatalf("blocked restart disrupted the serving interface: %+v (%v)", live, err)
				}
				runCommand(t, "ip", "rule", "del", "pref", "101")
			} else {
				changed := s
				changed.Hooks.PreUp = strings.ReplaceAll(s.Hooks.PreUp, "\n", " ")
				if _, err := m.PrepareRestart(name, nil, changed); !errors.Is(err, policy.ErrMark) {
					t.Fatalf("reused old PreUp mark after a command became a comment: %v", err)
				}
				changed = s
				changed.MTU = 1400
				if _, err := m.PrepareRestart(name, nil, changed); !errors.Is(err, policy.ErrMark) {
					t.Fatalf("reused old PreUp mark with different MTU: %v", err)
				}
				// The same hook text and environment can choose a different mark
				// after reading a changed peer list in $CONFIG_FILE.
				changed = s
				changed.Clients = testClients(key, "::/0", "2001:db8:9::/64")
				if _, err := m.PrepareRestart(name, nil, changed); !errors.Is(err, policy.ErrMark) {
					t.Fatalf("reused old PreUp mark with different config file: %v", err)
				}
			}
			if err := replace(m, name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			mark := runCommand(t, "wg", "show", name, "fwmark")
			n, err := strconv.ParseUint(mark, 0, 32)
			if err != nil || (tc.name != "hook mark" && n&1 != 1) || (tc.name == "hook mark" && n != 700) {
				t.Fatalf("unexpected socket mark %s (%v)", mark, err)
			}
			// An old, manager-installed 'not fwmark' rule must not pin the
			// next generation to a mark a new host rule now occupies.
			runCommand(t, "ip", "rule", "add", "pref", "99", "fwmark", mark, "table", "602")
			if _, err := m.PrepareRestart(name, nil, s); err != nil {
				t.Fatalf("check against the old generation's rules: %v", err)
			}
		})
	}
}

func TestGatewayResourceHandoff(t *testing.T) {
	for _, gateway := range []struct{ table, site, occupy, release string }{
		{"600", "0.0.0.0/0", "ip route add default dev lo table 600", "ip route del default dev lo table 600"},
		{"auto", "::/0", "ip -6 rule add pref 32765 lookup 600", "ip -6 rule del pref 32765 lookup 600"},
	} {
		for _, phase := range []string{"PreDown", "PostDown", "PreUp", "PreDown then PostDown"} {
			t.Run(gateway.table+"/"+phase, func(t *testing.T) {
				enterNetworkNamespace(t)
				runCommand(t, "ip", "link", "set", "lo", "up")
				const name = "wg-handoff"
				m := testManager(t, t.TempDir())
				s := testStartup(t)
				s.RoutingTable = gateway.table
				s.Clients = testClients(testKey(t))
				switch phase {
				case "PreDown":
					s.Hooks.PreDown = gateway.release
				case "PostDown":
					s.Hooks.PostDown = gateway.release
				case "PreDown then PostDown":
					s.Hooks.PreDown = gateway.occupy
					s.Hooks.PostDown = gateway.release
				}
				if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
					t.Fatal(err)
				}
				if phase != "PreDown then PostDown" {
					runCommand(t, "bash", "-ec", gateway.occupy)
				}
				s.Hooks = hooks.Commands{}
				if phase == "PreUp" {
					s.Hooks.PreUp = gateway.release
				}
				s.Clients[0].ServerAllowedIPs = []string{gateway.site}
				if err := replace(m, name, "wireguard", s); err != nil {
					t.Fatal(err)
				}
				if !m.Ready(t.Context(), name) || runCommand(t, "wg", "show", name, "peers") != s.Clients[0].PublicKey {
					t.Fatal("gateway peer not serving")
				}
				if gateway.table == "auto" {
					if got := runCommand(t, "ip", "-6", "route", "get", "2001:db8:20::1"); !strings.Contains(got, "dev "+name) {
						t.Fatal("automatic default:", got)
					}
				} else if got := runCommand(t, "ip", "route", "show", "table", gateway.table, "default"); !strings.Contains(got, "default dev "+name) {
					t.Fatal("numeric default:", got)
				}
			})
		}
	}
}

func TestGatewayInstallAfterPreparation(t *testing.T) {
	for _, fault := range []string{"insertion refused", "missing rule"} {
		t.Run(fault, func(t *testing.T) {
			testGatewayInstallAfterPreparation(t, fault)
		})
	}
}

func TestAutomaticGatewayReservesEmptyVRF(t *testing.T) {
	enterNetworkNamespace(t)
	blue := &netlink.Vrf{LinkAttrs: netlink.LinkAttrs{Name: "blue"}, Table: 51820}
	if err := netlink.LinkAdd(blue); err != nil {
		if errors.Is(err, syscall.EOPNOTSUPP) {
			t.Skip("requires kernel VRF support")
		}
		t.Fatal(err)
	}
	for _, mark := range []uint32{0, blue.Table} {
		g, _, err := (policy.Families{IPv6: true}).Prepare(t.Context(), mark, false, nil, 0)
		if err != nil || g.Table != 51821 || mark != 0 && g.Mark != mark {
			t.Fatalf("automatic gateway with mark %d: %+v (%v)", mark, g, err)
		}
	}
}

func TestGatewayInstallRechecksRouting(t *testing.T) {
	for _, fault := range []string{"priority", "extra route", "replaced default", "canceled"} {
		t.Run(fault, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-rule-pair"
			runCommand(t, "ip", "link", "add", name, "type", "dummy")
			runCommand(t, "ip", "link", "set", name, "up")
			link, err := netlink.LinkByName(name)
			if err != nil {
				t.Fatal(err)
			}
			g, rules, err := (policy.Families{IPv6: true}).Prepare(t.Context(), 0, false, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			table := strconv.Itoa(int(g.Table))
			runCommand(t, "ip", "-6", "route", "add", "default", "table", table, "dev", name, "proto", "242")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before := runCommand(t, "ip", "-6", "rule")
			fired := false
			var journal []policy.RoutingRule
			save := func() error {
				journal = slices.Clone(g.Rules)
				if len(g.Rules) == 2 && !fired {
					fired = true
					switch fault {
					case "canceled":
						cancel()
					case "priority":
						runCommand(t, "ip", "-6", "rule", "del", "pref", strconv.Itoa(int(rules[0].Priority)))
					case "extra route":
						runCommand(t, "ip", "-6", "route", "add", "2001:db8:1::/64", "table", table, "dev", "lo")
					case "replaced default":
						runCommand(t, "ip", "-6", "route", "replace", "default", "table", table, "dev", "lo", "proto", "242")
					}
				}
				return nil
			}
			runCommand(t, "ip", "link", "set", "lo", "up")
			err = g.Install(ctx, name, link.Attrs().Index, 51820, rules, nil, save)
			if !fired || err == nil {
				t.Fatalf("fault fired=%t, install: %v", fired, err)
			}
			switch fault {
			case "canceled":
				got := runCommand(t, "ip", "-6", "rule")
				if !errors.Is(err, context.Canceled) || !slices.Equal(journal, rules[:1]) || strings.Contains(got, "lookup "+table) {
					t.Fatalf("canceled before second rule: %v, journal %+v, live %s", err, journal, got)
				}
			case "priority":
				if !strings.Contains(err.Error(), fault) {
					t.Fatal(err)
				}
			default:
				if !errors.Is(err, network.ErrRouteConflict) {
					t.Fatal(err)
				}
			}
			if err := g.Remove(t.Context(), name, save); err != nil {
				t.Fatal(err)
			}
			if got := runCommand(t, "ip", "-6", "rule"); got != before || len(journal) != 0 {
				t.Fatalf("gateway rules survived rollback: journal %+v, live %s", journal, got)
			}
		})
	}
}

func testGatewayInstallAfterPreparation(t *testing.T, fault string) {
	enterNetworkNamespace(t)
	const name = "wg-gw-late"
	runCommand(t, "ip", "link", "set", "lo", "up")
	runCommand(t, "ip6tables", "-t", "mangle", "-A", "PREROUTING", "-i", "other0", "-j", "RETURN")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Firewall.Enabled = new(true)
	s.Clients = testClients(testKey(t), "::/0")
	ticket, err := m.PrepareStart(name, "wireguard", false, false, []string{"IPv6"}, s)
	if err != nil {
		t.Fatal(err)
	}
	// Fail just the final insertion after the raw guard and mark save.
	// A helper can also return success without leaving the rule in place.
	tool, err := exec.LookPath("ip6tables")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("REAL_IP6TABLES", tool)
	t.Setenv("INSERT_FAULT", fault)
	const script = `#!/bin/sh
if [ "$3 $4 $5 $6" = "-t mangle -I PREROUTING" ]; then
	if [ "$INSERT_FAULT" = "missing rule" ]; then exit 0; fi
	echo "insertion refused" >&2
	exit 3
fi
exec "$REAL_IP6TABLES" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "ip6tables"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", dir+":"+path)
	if _, err := m.Activate(name, "wireguard", ticket); err == nil || !strings.Contains(err.Error(), fault) {
		t.Fatalf("gateway activation: %v", err)
	}
	if link, err := m.Status(name); err != nil || link != nil || m.Ready(t.Context(), name) {
		t.Fatalf("failed activation left a serving link: %+v (%v)", link, err)
	}
	for _, table := range []string{"raw", "mangle", "filter"} {
		if got := runCommand(t, "ip6tables", "-t", table, "-S"); strings.Contains(got, "wg-easy") || strings.Contains(got, name) {
			t.Fatalf("partial %s policy survived: %s", table, got)
		}
	}
	runCommand(t, "ip6tables", "-t", "mangle", "-C", "PREROUTING", "-i", "other0", "-j", "RETURN")
	t.Setenv("PATH", path)
	if err := replace(m, name, "wireguard", s, "IPv6"); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "ip", "-6", "route", "get", "2001:db8:20::1"); !strings.Contains(got, "dev "+name) {
		t.Fatal("automatic default after correction:", got)
	}
}

func TestGatewayWithdrawalChecksAmbiguousPriorityBeforeDeletion(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-ambiguous"
	const other = "pref 32765 ipproto tcp lookup 600 protocol 242"
	const release = "ip -6 rule del " + other
	log := filepath.Join(t.TempDir(), "runs")
	output := hookPath(t, "HOOK_LOG", log)
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Clients = testClients(testKey(t), "::/0")
	s.Hooks.PreDown = "ip -6 rule add " + other + " && echo pre >> " + output
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	s.Clients[0].ServerAllowedIPs = nil
	s.Hooks = hooks.Commands{PreUp: release}
	for range 2 {
		err := replace(m, name, "wireguard", s)
		if err == nil || !strings.Contains(err.Error(), "ambiguous routing rule") {
			t.Fatalf("withdrawing an ambiguous priority: %v", err)
		}
		if live, err := m.Status(name); err != nil || live == nil || live.Index != original.Index || !live.Up || m.Ready(t.Context(), name) {
			t.Fatalf("previous generation after PreDown: %+v (%v)", live, err)
		}
		if got := runCommand(t, "ip", "-6", "rule"); !strings.Contains(got, "ipproto tcp") || !strings.Contains(got, "not from all fwmark") {
			t.Fatal("operator or gateway rule was removed:", got)
		}
		if got := runCommand(t, "cat", log); got != "pre" {
			t.Fatal("down hooks:", got)
		}
	}
	runCommand(t, "bash", "-ec", release)
	s.Hooks = hooks.Commands{}
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if !m.Ready(t.Context(), name) || runCommand(t, "wg", "show", name, "peers") != s.Clients[0].PublicKey {
		t.Fatal("replacement without gateway is not serving")
	}
}

func TestGatewayWithdrawalCannotWaitForPostDown(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-gw-old"
	private, module := privateXtablesModule(t, "libxt_connmark.so")
	dir := t.TempDir()
	log := filepath.Join(dir, "hooks")
	output := hookPath(t, "HOOK_LOG", log)
	source := hookPath(t, "MODULE", module)
	target := hookPath(t, "LINK", private)
	m := testManager(t, dir)
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Clients = testClients(testKey(t), "::/0")
	s.Hooks.PreDown = "unlink " + target + " && echo pre >> " + output
	s.Hooks.PostDown = "ln -sf " + source + " " + target + " && echo post >> " + output
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	s.Hooks = hooks.Commands{}
	s.Clients[0].ServerAllowedIPs = nil
	for range 2 {
		err := replace(m, name, "wireguard", s)
		if err == nil || !strings.Contains(err.Error(), "connmark") {
			t.Fatalf("withdrew the old gateway without its match: %v", err)
		}
		if live, err := m.Status(name); err != nil || live == nil || live.Index != original.Index || !live.Up || m.Ready(t.Context(), name) {
			t.Fatalf("previous generation after PreDown: %+v (%v)", live, err)
		}
		if got := runCommand(t, "cat", log); got != "pre" {
			t.Fatal("down hooks:", got)
		}
	}
	if err := os.Symlink(module, private); err != nil {
		t.Fatal(err)
	}
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "cat", log); got != "pre\npost" {
		t.Fatal("down hooks after retry:", got)
	}
	if rules := runCommand(t, "ip6tables", "-t", "mangle", "-S"); strings.Contains(rules, "wg-easy-") {
		t.Fatal("old gateway survived withdrawal:", rules)
	}
}
