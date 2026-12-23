//go:build !simhost

package network_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jipok/wgctrl-go"
	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"golang.org/x/sys/unix"
)

func runCommand(t *testing.T, command string, args ...string) string {
	t.Helper()
	out, err := exec.Command(command, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %s (%v)", command, args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func TestAutomaticMTUFollowsPeerEndpoints(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "mtu", "1350", "up")
	runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
	m := testManager(t, t.TempDir())
	const name = "wg-auto-mtu"
	s := testStartup(t)
	s.DisableIPv6 = true
	key := testKey(t)
	s.Clients = testClients(key)
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	checkMTU := func(want int) {
		t.Helper()
		if err := m.ApplySettings(name, s); err != nil {
			t.Fatal(err)
		}
		if live, err := m.Status(name); err != nil || live == nil || live.MTU != want || live.Index != link.Index {
			t.Fatalf("live link = %+v (%v), want original index and MTU %d", live, err, want)
		}
	}
	s.Clients[0].ServerEndpoint = new("192.0.2.2:51820")
	checkMTU(1290)
	runCommand(t, "ip", "link", "set", "wan", "mtu", "1300")
	s.Clients[0].Name = "Renamed peer"
	checkMTU(1290)
	s.Clients[0].ServerEndpoint = new("192.0.2.3:51820")
	checkMTU(1240)
	s.Clients = s.Clients[:0]
	checkMTU(link.MTU)
	if peers := runCommand(t, "wg", "show", name, "peers"); peers != "" {
		t.Fatalf("empty snapshot left peers on the device: %s", peers)
	}
}

func TestMaintenanceMTUAfterRoaming(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		mtu                   int
		postUp                string
		beforeRoam, afterRoam int
	}{
		{"automatic", 0, "", 1440, 1420},
		{"explicit", 1400, "", 1400, 1400},
		{"hook override", 0, "ip link set dev {{interface}} mtu 1360", 1360, 1360},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "mtu", "1500", "up")
			runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
			runCommand(t, "ip", "-6", "addr", "add", "2001:db8::1/64", "dev", "wan", "nodad")

			const name = "wg-roam-mtu"
			m := testManager(t, t.TempDir())
			s := testStartup(t) // Table=off also needs automatic MTU maintenance.
			s.MTU, s.Hooks.PostUp = tc.mtu, tc.postUp
			s.Clients = testClients(testKey(t))
			s.Clients[0].ServerEndpoint = new("192.0.2.2:51820")
			link, err := m.StartTunnel(name, "wireguard", s)
			if err != nil || link.MTU != tc.beforeRoam {
				t.Fatalf("initial link = %+v (%v), want MTU %d", link, err, tc.beforeRoam)
			}
			runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", "[2001:db8::2]:51820")
			if err := m.MaintainRoutes(name); err != nil {
				t.Fatal(err)
			}
			if live, err := m.Status(name); err != nil || live == nil || live.Index != link.Index || live.MTU != tc.afterRoam {
				t.Fatalf("roamed link = %+v (%v), want original index and MTU %d", live, err, tc.afterRoam)
			}
		})
	}
}

func TestColdMTUWithNumericSite(t *testing.T) {
	const name, endpoint = "wg-numeric-mtu", "198.51.100.77"
	for _, tc := range []struct {
		name, rule    string
		tableHost     bool
		captured      bool
		narrowDefault bool
	}{
		{"unselected table", "", false, false, false},
		{"rule for another port", "pref 100 dport 9999", false, false, false},
		{"lookup after main", "pref 40000", false, false, false},
		{"earlier lookup gains site", "pref 100 dport 51821", false, true, false},
		{"captured socket uses narrow default", "pref 100 dport 51821", false, true, true},
		{"earlier lookup keeps host", "pref 100 dport 51821", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
			if tc.narrowDefault {
				runCommand(t, "ip", "route", "add", "default", "dev", "wan", "mtu", "100")
				runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
			} else {
				runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan", "mtu", "100")
			}
			if tc.rule != "" {
				args := append([]string{"rule", "add", "table", "600", "ipproto", "udp"}, strings.Fields(tc.rule)...)
				runCommand(t, "ip", args...)
			}
			if tc.tableHost {
				runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan", "mtu", "100", "table", "600")
			}
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.DisableIPv6, s.RoutingTable = true, "600"
			s.Clients = testClients(testKey(t), "198.51.100.0/24")
			s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
			check := m.CheckStart(name, "wireguard", s)
			link, start := m.StartTunnel(name, "wireguard", s)
			if tc.captured && !tc.narrowDefault {
				if check != nil || start != nil || link.MTU != 1440 {
					t.Fatalf("check = %v, start = %+v (%v), want IPv4 fallback MTU 1440", check, link, start)
				}
			} else if !errors.Is(check, network.ErrAutomaticMTU) || !errors.Is(start, network.ErrAutomaticMTU) {
				t.Fatalf("check = %v, start = %v, want automatic MTU error", check, start)
			}
		})
	}
}

func TestColdMTUBeforePoolPostUp(t *testing.T) {
	enterNetworkNamespace(t)
	const name, endpoint = "wg-pool-mtu", "10.8.0.77"
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
	runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan", "mtu", "100")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.DisableIPv6 = true
	s.Clients = testClients(testKey(t))
	s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
	s.Hooks.PostUp = "ip route replace " + endpoint + "/32 dev wan"
	check := m.CheckStart(name, "wireguard", s)
	_, start := m.StartTunnel(name, "wireguard", s)
	if !errors.Is(check, network.ErrAutomaticMTU) || !errors.Is(start, network.ErrAutomaticMTU) {
		t.Fatalf("host route survives pool assignment: check = %v, start = %v", check, start)
	}
	runCommand(t, "ip", "route", "del", endpoint+"/32")
	runCommand(t, "ip", "route", "add", "10.8.0.0/16", "dev", "wan", "mtu", "100")
	if err := m.CheckStart(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil || link.MTU != 1440 {
		t.Fatalf("pool temporarily captures endpoint until PostUp: link = %+v (%v)", link, err)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "route", "del", endpoint+"/32")
	runCommand(t, "ip", "route", "replace", "10.8.0.0/16", "dev", "wan")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan", "mtu", "100")
	check = m.CheckStart(name, "wireguard", s)
	_, start = m.StartTunnel(name, "wireguard", s)
	if !errors.Is(check, network.ErrAutomaticMTU) || !errors.Is(start, network.ErrAutomaticMTU) {
		t.Fatalf("pool captures the wide route before PostUp: check = %v, start = %v", check, start)
	}
	runCommand(t, "ip", "route", "add", "10.8.0.0/24", "dev", "wan", "metric", "1")
	check = m.CheckStart(name, "wireguard", s)
	_, start = m.StartTunnel(name, "wireguard", s)
	if !errors.Is(check, network.ErrAutomaticMTU) || !errors.Is(start, network.ErrAutomaticMTU) {
		t.Errorf("connected pool displaces the exact route before PostUp: check = %v, start = %v", check, start)
	}
	runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
	if err := m.CheckStart(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	link, err = m.StartTunnel(name, "wireguard", s)
	if err != nil || link.MTU != 1440 {
		t.Fatalf("protected endpoint bypasses narrow default: link = %+v (%v)", link, err)
	}
}

func TestAutomaticMTUMultipathDefault(t *testing.T) {
	enterNetworkNamespace(t)
	for _, link := range []struct{ name, mtu, address string }{
		{"wan1", "1350", "192.0.2.1/24"},
		{"wan2", "1300", "198.51.100.1/24"},
	} {
		runCommand(t, "ip", "link", "add", link.name, "type", "dummy")
		runCommand(t, "ip", "link", "set", link.name, "mtu", link.mtu, "up")
		runCommand(t, "ip", "addr", "add", link.address, "dev", link.name)
	}
	s := testStartup(t)
	s.DisableIPv6 = true
	key := testKey(t)
	s.Clients = testClients(key) // A roaming peer uses the default-route fallback.
	m := testManager(t, t.TempDir())
	for _, tc := range []struct {
		table  string
		metric []string
		want   int
	}{
		{"1000", nil, 1420}, // No lookup rule selects this table yet.
		{"1000", nil, 1220},
		{"main", []string{"mtu", "1250"}, 1170},
	} {
		args := append([]string{"route", "replace", "default", "table", tc.table}, tc.metric...)
		args = append(args, "nexthop", "via", "192.0.2.2", "dev", "wan1",
			"nexthop", "via", "198.51.100.2", "dev", "wan2")
		runCommand(t, "ip", args...)
		link, err := m.StartTunnel("wg-ecmp", "wireguard", s)
		if err != nil {
			t.Fatal(err)
		}
		if link.MTU != tc.want {
			t.Errorf("automatic MTU with route metric %v = %d, want %d", tc.metric, link.MTU, tc.want)
		}
		if err := m.Stop("wg-ecmp"); err != nil {
			t.Fatal(err)
		}
		if tc.want == 1420 {
			runCommand(t, "ip", "rule", "add", "priority", "100", "table", "1000")
		}
	}
}

func TestAutomaticMTUUsesUDPPolicyTables(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "mtu", "1500", "up")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan", "table", "1000", "mtu", "1300")
	runCommand(t, "ip", "rule", "add", "pref", "100", "table", "1000", "ipproto", "tcp")
	s := testStartup(t)
	s.DisableIPv6 = true
	s.Clients = testClients(testKey(t))
	m := testManager(t, t.TempDir())
	for _, tc := range []struct {
		mark     string
		selector []string
		wantMTU  int
	}{
		{"", nil, 1420}, // Only the TCP rule selects this table.
		{"", []string{"ipproto", "udp", "sport", "51821-51822"}, 1420},
		{"", []string{"ipproto", "udp", "sport", "51819-51820"}, 1220},
		{"", []string{"not", "ipproto", "udp", "sport", "51820"}, 1420},
		{"", []string{"not", "ipproto", "udp"}, 1420},
		{"", []string{"not", "ipproto", "udp", "suppress_ifgroup", "42"}, 1420},
		{"", []string{"not", "ipproto", "udp", "realms", "42"}, 1420},
		{"", []string{"not", "ipproto", "udp", "fwmark", "1/0"}, 1420},
		{"", []string{"not", "ipproto", "udp", "fwmark", "1/1"}, 1220},
		{"", []string{"fwmark", "0x99"}, 1420},
		{"", []string{"fwmark", "0x10/0xf"}, 1220},
		{"", []string{"not", "fwmark", "0x10/0xf"}, 1420},
		{"", []string{"not", "fwmark", "0", "to", "192.0.2.0/24"}, 1220},
		{"", []string{"not", "fwmark", "0", "ipproto", "udp"}, 1420},
		{"", []string{"not", "ipproto", "tcp"}, 1220},
		{"", []string{"ipproto", "udp", "dport", "51820"}, 1220},
		{"", []string{"not", "ipproto", "udp", "to", "192.0.2.0/24"}, 1220},
		{"", []string{"to", "192.0.2.0/24"}, 1220},
		{"0x99", []string{"fwmark", "0x90/0xf0"}, 1220},
		{"0x99", []string{"fwmark", "0x80/0xf0"}, 1420},
	} {
		if tc.mark != "" {
			s.Hooks.PreUp = "wg set %i fwmark " + tc.mark
		}
		if tc.selector != nil {
			args := append([]string{"rule", "add", "pref", "101", "table", "1000"}, tc.selector...)
			runCommand(t, "ip", args...)
		}
		link, err := m.StartTunnel("wg-udp-mtu", "wireguard", s)
		if err != nil {
			t.Fatal(err)
		}
		if link.MTU != tc.wantMTU {
			t.Errorf("mark %q, selector %v: got MTU %d, want %d", tc.mark, tc.selector, link.MTU, tc.wantMTU)
		}
		if err := m.Stop("wg-udp-mtu"); err != nil {
			t.Fatal(err)
		}
		if tc.selector != nil {
			runCommand(t, "ip", "rule", "del", "pref", "101")
		}
	}
}

func TestAutomaticMTUFallbackNexthops(t *testing.T) {
	for _, mode := range []string{"single", "multipath", "compact"} {
		t.Run(mode, func(t *testing.T) {
			enterNetworkNamespace(t)
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "mtu", "1500", "up")
			runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
			runCommand(t, "ip", "link", "add", "backup", "type", "veth", "peer", "name", "carrier")
			runCommand(t, "ip", "link", "set", "backup", "mtu", "1300", "up")
			runCommand(t, "ip", "addr", "add", "198.51.100.1/24", "dev", "backup")
			switch mode {
			case "single":
				runCommand(t, "ip", "route", "add", "default", "dev", "wan")
				runCommand(t, "ip", "route", "add", "default", "metric", "200", "dev", "backup")
			case "multipath":
				runCommand(t, "ip", "route", "add", "default", "nexthop", "via", "192.0.2.2", "dev", "wan", "nexthop", "via", "198.51.100.2", "dev", "backup")
			case "compact":
				setNamespaceSysctl(t, "sys/net/ipv4/nexthop_compat_mode", "0")
				// Nexthop objects require carrier at creation.
				runCommand(t, "ip", "link", "set", "dev", "carrier", "up")
				runCommand(t, "ip", "nexthop", "add", "id", "1", "dev", "wan")
				runCommand(t, "ip", "nexthop", "add", "id", "2", "dev", "backup")
				runCommand(t, "ip", "nexthop", "add", "id", "3", "group", "1/2")
				runCommand(t, "ip", "route", "add", "default", "nhid", "3")
			}
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.DisableIPv6 = true
			s.Clients = testClients(testKey(t))
			for _, tc := range []struct {
				ignore string
				want   int
			}{{"0", 1220}, {"1", 1420}} {
				if mode == "compact" && tc.ignore == "1" {
					// Taking the carrier down removes this nexthop object from the group.
					runCommand(t, "ip", "link", "set", "dev", "carrier", "down")
				}
				setNamespaceSysctl(t, "sys/net/ipv4/conf/backup/ignore_routes_with_linkdown", tc.ignore)
				link, err := m.StartTunnel("wg-fallback", "wireguard", s)
				if err != nil {
					t.Fatal(err)
				}
				if link.MTU != tc.want {
					t.Errorf("ignore linkdown %s: got MTU %d, want %d", tc.ignore, link.MTU, tc.want)
				}
				if err := m.Stop("wg-fallback"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestManualMTURestoredAfterLostWriteAck(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-manual-mtu"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.MTU = 1340
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	s.MTU = 1280
	network.LoseNextMTUAck(m, func(int) error { return nil })
	if err := m.ApplySettings(name, s); !errors.Is(err, unix.EIO) {
		t.Fatalf("lost acknowledgement: %v", err)
	}
	check := func(step string) {
		t.Helper()
		if got, err := m.Status(name); err != nil || got == nil || got.Index != original.Index || got.MTU != 1340 {
			t.Fatalf("link after %s: %+v (%v)", step, got, err)
		}
	}
	check("rollback")
	s.MTU = 1340
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	check("corrective save")
}

func TestManualMTUAfterPostUp(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-manual-hook"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.MTU = 1400
	s.Hooks.PostUp = "ip link set dev {{interface}} mtu 1300"
	network.BeforeNextMTUWrite(m, func(int) error {
		network.FailNextMTUWrite(m)
		return nil
	})
	if _, err := m.StartTunnel(name, "wireguard", s); !errors.Is(err, unix.EINVAL) || m.Ready(t.Context(), name) {
		t.Fatalf("failed post-hook write: %v", err)
	}
	if got, err := m.StartTunnel(name, "wireguard", s); err != nil || got.MTU != s.MTU {
		t.Fatalf("link after PostUp: %+v (%v)", got, err)
	}
}

func TestAutomaticMTUAfterPostUp(t *testing.T) {
	for _, tc := range []struct {
		name, extraHook string
		want            int
	}{
		{"policy route", "", 1290},
		{"hook overrides MTU and mark", " && wg set {{interface}} fwmark 42 && ip link set dev {{interface}} mtu 1230", 1230},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "mtu", "1500", "up")
			runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
			runCommand(t, "ip", "route", "add", "192.0.2.2/32", "dev", "wan", "mtu", "1350", "table", "100")

			s := testStartup(t)
			s.DisableIPv6 = true
			key := testKey(t)
			s.Clients = testClients(key)
			s.Clients[0].ServerEndpoint = new("192.0.2.2:51820")
			s.Hooks.PostUp = `ip link show dev {{interface}} | grep "mtu 1440 " >/dev/null && ip rule add pref 100 to 192.0.2.2 table 100` + tc.extraHook

			m := testManager(t, t.TempDir())
			const name = "wg-postup-mtu"
			link, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			if link.MTU != tc.want {
				t.Errorf("MTU after PostUp = %d, want %d", link.MTU, tc.want)
			}
			if tc.extraHook != "" {
				s.Clients[0].ServerEndpoint = new("192.0.2.3:51820")
			}
			s.Clients[0].Name = "Renamed peer"
			if err := m.ApplySettings(name, s); err != nil {
				t.Fatal(err)
			}
			live, err := m.Status(name)
			if err != nil || live == nil || live.Index != link.Index || live.MTU != tc.want {
				t.Errorf("link after an unrelated apply = %+v (%v), want original index and MTU %d", live, err, tc.want)
			}
		})
	}
}

func TestAutomaticMTUUsesStartupSocketMark(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wide", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wide", "mtu", "1500", "up")
	runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wide")
	runCommand(t, "ip", "link", "add", "narrow", "type", "dummy")
	runCommand(t, "ip", "link", "set", "narrow", "mtu", "1400", "up")
	runCommand(t, "ip", "addr", "add", "198.51.100.1/24", "dev", "narrow")
	runCommand(t, "ip", "route", "add", "default", "dev", "wide", "table", "100")
	// Unmarked sockets use the wide path. The gateway allocates a mark
	// outside this mask, sending its encrypted packets over narrow.
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "0/1", "table", "100")

	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	key := testKey(t)
	s.Clients = testClients(key, "::/0")
	s.Clients[0].ServerEndpoint = new("198.51.100.2:51820")
	s.Hooks.PostUp = `ip link show dev {{interface}} | grep "mtu 1340 " >/dev/null`
	const name = "wg-mark-mtu"
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	if link, err := m.Status(name); err != nil || link == nil || link.MTU != 1340 {
		t.Fatalf("marked endpoint path after apply: %+v (%v)", link, err)
	}
}

func TestStagedPortHookConfig(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	const name = "wg-staged"
	m := testManager(t, dir)
	s := testStartup(t)
	s.DisableIPv6 = true
	s.RoutingTable = "100"
	s.MTU = 1420
	s.Hooks.PreUp = `grep -Fxq "ListenPort = {{port}}" "$CONFIG_FILE" && grep -Fxq "MTU = $MTU" "$CONFIG_FILE" # mtu={{mtu}}`
	s.Hooks.PreDown = `grep -Fxq "ListenPort = {{port}}" "$CONFIG_FILE" && [[ $(wg show "$INTERFACE" listen-port) == {{port}} ]] && grep -q "198.51.100.0/24" "$CONFIG_FILE" && grep -Fxq "MTU = $MTU" "$CONFIG_FILE" && grep -q "^PreUp = .* # mtu=$MTU$" "$CONFIG_FILE"`
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	key := testKey(t)
	s.Device.ListenPort = 51830
	s.MTU = 1400
	s.Clients = testClients(key, "192.0.2.0/24")
	saved := func() {
		t.Helper()
		if err := m.ApplySettings(name, s); err != nil {
			t.Fatal(err)
		}
		file, err := os.ReadFile(filepath.Join(dir, name+".conf"))
		if err != nil || !strings.Contains(string(file), "ListenPort = 51830\n") || !strings.Contains(string(file), "MTU = 1400\n") {
			t.Fatalf("missing saved port or MTU in public export (%v)", err)
		}
	}
	saved()
	s.Clients[0].ServerAllowedIPs = []string{"198.51.100.0/24"}
	saved()
	// The down hook must see the serving port even with a pending default.
	s.Clients[0].ServerAllowedIPs = append(s.Clients[0].ServerAllowedIPs, "0.0.0.0/0")
	m.ExpectStagedSave(t, name, s, network.ErrPendingDefaultRoutes)
	if port := runCommand(t, "wg", "show", name, "listen-port"); port != "51820" {
		t.Fatalf("listen port on replacement generation: %s", port)
	}
	if link, err := m.Status(name); err != nil || link == nil || link.MTU != 1400 {
		t.Fatalf("MTU on replacement generation: %+v (%v)", link, err)
	}
	if err := m.Recover(name, true); err != nil {
		t.Fatal(err)
	}
}

func TestDownHookAutomaticMTU(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-down-mtu"
	s := testStartup(t)
	s.Hooks.PreUp = `true # mtu={{mtu}}`
	s.Hooks.PreDown = `[[ -z "$MTU" ]] && ! grep -q "^MTU = " "$CONFIG_FILE" && grep -Fxq "PreUp = true # mtu=" "$CONFIG_FILE"`
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	s.MTU = 1400
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile(filepath.Join(dir, name+".conf"))
	if err != nil || !strings.Contains(string(file), "MTU = 1400\n") || !strings.Contains(string(file), "PreUp = true # mtu=1400\n") {
		t.Fatalf("saved MTU missing from public export (%v)", err)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
}

func TestRejectedLiveDeviceAppliesRetainedPeerAccess(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-live-access"
	s := testStartup(t)
	s.DisableIPv6 = true
	s.Hooks.PostDown = "true"
	s.Clients = testClients(testKey(t), "192.0.2.0/24")
	s.Clients[0].PreSharedKey = new(testKey(t).String())
	s.Clients[0].ServerEndpoint = new("198.51.100.1:51820")
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}

	s.Clients[0].PreSharedKey = new(testKey(t).String())
	s.Clients[0].ServerAllowedIPs = []string{"192.0.2.0/25"}
	s.Clients[0].ServerEndpoint = new("198.51.100.2:51820")
	next := testClients(testKey(t))[0]
	next.ID, next.IPv4Address = 2, "10.8.0.3"
	s.Clients = append(s.Clients, next)
	private := s.Device.PrivateKey
	s.Device.PrivateKey = "invalid"
	for range 2 {
		if err := m.ApplySettings(name, s); err == nil || !strings.Contains(err.Error(), "invalid WireGuard private key") {
			t.Fatalf("apply with invalid device settings: %v", err)
		}
		if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index {
			t.Fatalf("serving generation after rejected update: %+v (%v)", got, err)
		}
		peer := s.Clients[0]
		if got := runCommand(t, "wg", "show", name, "preshared-keys"); got != peer.PublicKey+"\t"+*peer.PreSharedKey {
			t.Fatal("expected only the retained peer with its rotated preshared key")
		}
		if got := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(got, "192.0.2.0/25") || strings.Contains(got, "192.0.2.0/24") {
			t.Fatalf("retained peer routes after rejected update: %s", got)
		}
		if got := runCommand(t, "wg", "show", name, "endpoints"); got != peer.PublicKey+"\t198.51.100.1:51820" {
			t.Fatalf("serving endpoint after rejected update: %s", got)
		}
	}
	privateConfig := filepath.Join(dir, ".wg-easy", "down-configs", name+".conf")
	contents, err := os.ReadFile(privateConfig)
	if err != nil || bytes.Contains(contents, []byte(next.PublicKey)) || bytes.Contains(contents, []byte("192.0.2.0/24")) {
		t.Fatalf("down-hook snapshot included a missing peer or a withdrawn site: %v", err)
	}
	for _, line := range []string{"PrivateKey = " + private, "Endpoint = 198.51.100.1:51820", "PresharedKey = " + *s.Clients[0].PreSharedKey, "AllowedIPs = 10.8.0.2/32, 192.0.2.0/25"} {
		if !bytes.Contains(contents, []byte("\n"+line+"\n")) {
			t.Errorf("down-hook snapshot has the wrong %s", strings.SplitN(line, " ", 2)[0])
		}
	}
	s.Device.PrivateKey = private
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "wg", "show", name, "peers"); !strings.Contains(got, next.PublicKey) {
		t.Fatal("corrected save did not add the new peer")
	}
}

func TestPartialSiteMoveExportsVerifiedServingConfiguration(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-live-site"
	const installed, blocked = "192.0.2.0/24", "203.0.113.0/24"
	s := testStartup(t)
	s.DisableIPv6, s.RoutingTable, s.MTU = true, "100", 1400
	s.Clients = testClients(testKey(t))
	captured := filepath.Join(dir, "postdown.conf")
	t.Setenv("WG_TEST_DOWN_CONFIG", captured)
	s.Hooks.PostDown = `[[ "$TABLE" == 100 && "$MTU" == 1400 ]] && cp "$CONFIG_FILE" "$WG_TEST_DOWN_CONFIG"`
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "link", "set", "lo", "up")
	runCommand(t, "ip", "route", "add", blocked, "dev", "lo", "table", "200")
	s.Device.ListenPort, s.RoutingTable, s.MTU = 51901, "200", 1300
	s.Clients = testClients(testKey(t), installed, blocked)
	s.Clients[0].ServerEndpoint = new("198.51.100.1:51820")
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("partial route update: %v", err)
	}
	if link, err := m.Status(name); err != nil || link == nil || link.Index != original.Index || link.MTU != 1300 {
		t.Fatalf("live link after partial apply: %+v (%v)", link, err)
	}
	if routes := runCommand(t, "ip", "route", "show", "table", "200"); !strings.Contains(routes, installed+" dev "+name) || !strings.Contains(routes, blocked+" dev lo") {
		t.Fatalf("partial routes: %s", routes)
	}
	key := s.Clients[0].PublicKey
	if got := runCommand(t, "wg", "show", name, "endpoints"); got != key+"\t198.51.100.1:51820" {
		t.Fatal("serving peer and endpoint:", got)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	// The cleanup command still targets the original table and MTU. Its
	// peer list must use only the routes verified on the live table.
	for _, file := range []struct{ path, port, table, mtu, sites string }{
		{captured, "51820", "100", "1400", installed},
		{filepath.Join(dir, name+".conf"), "51901", "200", "1300", installed + ", " + blocked},
	} {
		data, err := os.ReadFile(file.path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range []string{"Table = " + file.table, "MTU = " + file.mtu, "ListenPort = " + file.port, "PublicKey = " + key, "Endpoint = 198.51.100.1:51820", "AllowedIPs = 10.8.0.2/32, " + file.sites} {
			if !bytes.Contains(data, []byte("\n"+line+"\n")) {
				t.Errorf("%s has the wrong %s", filepath.Base(file.path), strings.SplitN(line, " ", 2)[0])
			}
		}
	}
}

func TestPartialPeerRoutes(t *testing.T) {
	resolver := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("DNS unavailable")
	}}
	defer func() { net.DefaultResolver = resolver }()
	for _, filtering := range []bool{false, true} {
		t.Run(fmt.Sprintf("filtering=%t", filtering), func(t *testing.T) {
			enterNetworkNamespace(t)
			dir := t.TempDir()
			m := testManager(t, dir)
			const name = "wg-partial"
			const old, next, unresolved = "192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24"
			s := testStartup(t)
			s.RoutingTable, s.DisableIPv6, s.Firewall.Enabled = "100", true, &filtering
			key := testKey(t)
			s.Hooks.PostDown = "true"
			s.Clients = testClients(key, old, "0.0.0.0/0")
			s.Clients[0].ServerEndpoint = new("192.0.2.1:51820")
			revoked := testClients(testKey(t))[0]
			revoked.ID, revoked.IPv4Address, revoked.IPv6Address = 7, "10.8.0.8", "fd08::8"
			s.Clients = append(s.Clients, revoked)
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			s.Clients = s.Clients[:1]
			keys := []string{revoked.PublicKey, testKey(t).PublicKey().String()}
			key = testKey(t)
			bad := testClients(key, unresolved)[0]
			bad.ID, bad.IPv4Address, bad.ServerEndpoint = 2, "10.8.0.3", new("unavailable.invalid:51820")
			s.Clients = append(s.Clients, bad)
			for i := 3; i <= 6; i++ {
				key := testKey(t)
				c := testClients(key)[0]
				c.ID, c.IPv4Address = i, fmt.Sprintf("10.8.0.%d", i+1)
				c.ServerEndpoint = new(fmt.Sprintf("peer%d.invalid:51820", i))
				s.Clients = append(s.Clients, c)
			}
			s.Clients[0].ServerAllowedIPs = []string{next, "0.0.0.0/0"}
			s.Clients[0].ServerEndpoint = new("retained.invalid:51820")
			for _, table := range []string{"100", "200"} {
				s.RoutingTable = table
				err := m.Maintain(name, s, keys...)
				if err == nil || !strings.Contains(err.Error(), "resolve endpoint") {
					t.Fatalf("expected a peer DNS failure: %v", err)
				}
				if o := m.Outcome(name); !o.AccessConfirmed || !o.SyncPending || o.Generation != network.Retained {
					t.Fatalf("revocation during partial apply: %+v", o)
				}
				if got := runCommand(t, "wg", "show", name, "peers"); got != s.Clients[0].PublicKey {
					t.Fatal("expected only the retained peer after revocation")
				}
				if table == "100" {
					for path, endpoint := range map[string]string{
						filepath.Join(dir, name+".conf"):                             "retained.invalid:51820",
						filepath.Join(dir, ".wg-easy", "down-configs", name+".conf"): "192.0.2.1:51820",
					} {
						data, err := os.ReadFile(path)
						if err != nil || !bytes.Contains(data, []byte("Endpoint = "+endpoint+"\n")) || !bytes.Contains(data, []byte(next)) {
							t.Fatalf("incorrect peer snapshot in %s: %v", path, err)
						}
					}
				}
				if !m.Ready(t.Context(), name) {
					t.Fatal("partial peer update left the serving tunnel unready")
				}
				message := err.Error()
				for _, c := range s.Clients[1:] {
					marker := "peer " + c.PublicKey + ": resolve endpoint"
					var found bool
					_, message, found = strings.Cut(message, marker)
					if !found || strings.Contains(message, marker) {
						t.Fatalf("DNS errors differ from saved peer order: %v", err)
					}
				}
				slices.Reverse(s.Clients[1:])
				if errors.Is(err, network.ErrPendingDefaultRoutes) != (table == "200") {
					t.Fatalf("unexpected default route status for table %s: %v", table, err)
				}
				routes := runCommand(t, "ip", "-4", "route", "show", "table", "100")
				if !strings.Contains(routes, next) || !strings.Contains(routes, "default dev "+name) ||
					strings.Contains(routes, old) || strings.Contains(routes, unresolved) {
					t.Fatalf("unexpected verified routes: %s", routes)
				}
				if all := runCommand(t, "ip", "-4", "route", "show", "table", "all"); strings.Contains(all, "table 200") {
					t.Fatal("started the pending route table during a partial apply:", all)
				}
			}
			s.Clients = s.Clients[:1]
			s.Clients[0].ServerEndpoint = new("192.0.2.1:51820")
			if err := replace(m, name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			if got := runCommand(t, "ip", "-4", "route", "show", "table", "200"); !strings.Contains(got, "default dev "+name) || !strings.Contains(got, next) {
				t.Fatal("retry did not move the default and site routes:", got)
			}
			// A saved hostname is required on a fresh link, even when this
			// generation still knows the peer's previous endpoint.
			s.Clients[0].ServerEndpoint = new("192.0.2.1:51820")
			if err := m.Maintain(name, s, keys...); err != nil {
				t.Fatal(err)
			}
			before, err := m.Status(name)
			if err != nil || before == nil || !before.Up {
				t.Fatalf("serving generation: %+v (%v)", before, err)
			}
			s.Clients[0].ServerEndpoint = bad.ServerEndpoint
			for _, mtu := range []int{0, 1400} {
				s.MTU = mtu
				if _, err := m.PrepareRestart(name, s); err == nil || !strings.Contains(err.Error(), "unavailable.invalid") {
					t.Fatalf("restart preflight for MTU %d: %v", mtu, err)
				}
			}
			after, err := m.Status(name)
			if err != nil || after == nil || !after.Up || before.Index != after.Index {
				t.Fatalf("preflight lost serving generation: %+v (%v)", after, err)
			}
			s.Clients[0].ServerEndpoint = nil
			if _, err := m.PrepareRestart(name, s); err != nil {
				t.Fatalf("restart preflight for roaming peer: %v", err)
			}
		})
	}
}

func TestApplyTunnelMovesSite(t *testing.T) {
	enterNetworkNamespace(t)
	serverNS, err := netns.Get()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, &serverNS)
	use := func(ns netns.NsHandle) {
		t.Helper()
		if err := netns.Set(ns); err != nil {
			t.Fatal(err)
		}
	}
	runCommand(t, "ip", "link", "set", "lo", "up")
	dir := t.TempDir()
	m := network.NewManager(dir)
	defer func() {
		use(serverNS)
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	}()
	const name = "wg-site"
	const site = "192.0.2.0/24"
	const target = "192.0.2.10"
	s := testStartup(t)
	s.RoutingTable, s.DisableIPv6 = "auto", true
	s.Firewall = &firewall.Config{Enabled: new(true), DefaultAllowedIPs: []string{"10.8.0.1"}}
	serverKey, err := wgtypes.ParseKey(s.Device.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	var clients []netns.NsHandle
	var receivers []net.PacketConn
	for i := range 3 {
		host := fmt.Sprintf("10.8.0.%d", i+2)
		key := testKey(t)
		path := filepath.Join(dir, fmt.Sprintf("key%d", i))
		if err := os.WriteFile(path, []byte(key.String()), 0600); err != nil {
			t.Fatal(err)
		}
		// The UDP socket stays in the server namespace after the client
		// link moves, so encrypted packets can use loopback as the uplink.
		link := &netlink.GenericLink{Name: "client", LinkType: "wireguard"}
		if err := netlink.LinkAdd(link); err != nil {
			if errors.Is(err, unix.EOPNOTSUPP) {
				t.Skip("moving client links between namespaces requires kernel WireGuard")
			}
			t.Fatal(err)
		}
		runCommand(t, "wg", "set", "client", "private-key", path, "peer", serverKey.PublicKey().String(),
			"endpoint", "127.0.0.1:51820", "allowed-ips", "10.8.0.1/32")
		ns, err := netns.New()
		if err != nil {
			t.Fatal(err)
		}
		defer closeTestResource(t, &ns)
		clients = append(clients, ns)
		use(serverNS)
		if err := netlink.LinkSetNsFd(link, int(ns)); err != nil {
			t.Fatal(err)
		}
		use(ns)
		runCommand(t, "ip", "link", "set", "lo", "up")
		runCommand(t, "ip", "address", "add", host+"/24", "dev", "client")
		runCommand(t, "ip", "link", "set", "client", "up")
		if i < 2 {
			runCommand(t, "ip", "address", "add", target+"/32", "dev", "lo")
			receiver, err := net.ListenPacket("udp4", target+":19000")
			if err != nil {
				t.Fatal(err)
			}
			defer closeTestResource(t, receiver)
			receivers = append(receivers, receiver)
		}
		use(serverNS)
		s.Clients = append(s.Clients, network.ClientSettings{
			ID: i + 1, PublicKey: key.PublicKey().String(), IPv4Address: host, IPv6Address: fmt.Sprintf("fd08::%d", i+2),
		})
	}
	s.Clients[0].ServerAllowedIPs = []string{site}
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	for _, ns := range clients {
		use(ns)
		runCommand(t, "ping", "-c1", "-W5", "10.8.0.1")
	}
	use(serverNS)
	send := func(to int, message string) {
		t.Helper()
		conn, err := net.Dial("udp4", target+":19000")
		if err != nil {
			t.Fatal(err)
		}
		defer closeTestResource(t, conn)
		if _, err := conn.Write([]byte(message)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 32)
		receiver := receivers[to]
		if err := receiver.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		n, _, err := receiver.ReadFrom(buf)
		if err != nil || string(buf[:n]) != message {
			t.Fatalf("peer %d received %q (%v)", to, buf[:n], err)
		}
	}
	send(0, "before")
	reader, err := wgctrl.New()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, reader)
	livePeer := func(i int) wgtypes.Peer {
		t.Helper()
		device, err := reader.Device(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, peer := range device.Peers {
			if peer.PublicKey.String() == s.Clients[i].PublicKey {
				return peer
			}
		}
		t.Fatalf("missing peer %d", i)
		return wgtypes.Peer{}
	}
	checkOwner := func(owner int) {
		t.Helper()
		file, err := os.ReadFile(filepath.Join(dir, name+".conf"))
		if err != nil {
			t.Fatal(err)
		}
		sections := strings.Split(string(file), "[Peer]\n")[1:]
		if len(sections) != len(s.Clients) {
			t.Fatalf("exported %d peers, want %d", len(sections), len(s.Clients))
		}
		for i, client := range s.Clients {
			// Peers are exported in the same order as the snapshot.
			if !strings.HasPrefix(sections[i], "PublicKey = "+client.PublicKey+"\n") {
				t.Fatalf("wrong public key in exported peer %d", i)
			}
			_, ips, _ := strings.Cut(sections[i], "\nAllowedIPs = ")
			ips, _, _ = strings.Cut(ips, "\n")
			if slices.Contains(strings.Split(ips, ", "), site) != (i == owner) {
				t.Fatalf("unexpected exported site ownership for peer %d: %s", i, ips)
			}
			live := livePeer(i)
			if slices.ContainsFunc(live.AllowedIPs, func(ip net.IPNet) bool { return ip.String() == site }) != (i == owner) {
				t.Fatalf("unexpected live site ownership for peer %d: %v", i, live.AllowedIPs)
			}
		}
	}
	checkOwner(0)
	before := livePeer(2)
	if before.LastHandshakeTime.IsZero() {
		t.Fatal("expected an active session on the unrelated peer")
	}
	// The host takes over the very route being moved. Other prefixes and
	// peer permissions must still converge on this first apply.
	runCommand(t, "ip", "route", "replace", site, "dev", "lo")
	s.Clients[0].ServerAllowedIPs = nil
	s.Clients[1].ServerAllowedIPs = []string{site, "198.18.0.0/24"}
	s.Network = &network.NetworkSettings{IPv4CIDR: "10.9.0.1/24", IPv6CIDR: "fd09::/64"} // staged for restart
	if err := m.ApplySettings(name, s); err == nil || !strings.Contains(err.Error(), "Could not install "+site) {
		t.Fatalf("expected the host route conflict: %v", err)
	}
	if got := runCommand(t, "ip", "route", "get", "198.18.0.1"); !strings.Contains(got, "dev "+name) {
		t.Fatal("independent route was lost:", got)
	}
	checkOwner(1)
	if got := runCommand(t, "iptables", "-S", "WG_CLIENTS_"+name); !strings.Contains(got, "-s "+site+" -d 10.8.0.0/24") {
		t.Fatal("missing routed reply rule for the running subnet:", got)
	}
	use(clients[2])
	runCommand(t, "ping", "-c1", "-W2", "10.8.0.1")
	use(serverNS)
	runCommand(t, "ip", "route", "del", site, "dev", "lo")
	s.Clients[1].ServerAllowedIPs = []string{site}
	for range 2 {
		if err := m.ApplySettings(name, s); err != nil {
			t.Fatal(err)
		}
	}
	if got := runCommand(t, "ip", "route", "show", "198.18.0.0/24"); got != "" {
		t.Fatal("retry replayed an obsolete prefix:", got)
	}
	send(1, "after")
	if current, err := m.Status(name); err != nil || current == nil || current.Index != link.Index {
		t.Fatalf("site move disturbed the running tunnel: %+v (%v)", current, err)
	}
	if after := livePeer(2); !after.LastHandshakeTime.Equal(before.LastHandshakeTime) || after.ReceiveBytes <= before.ReceiveBytes {
		t.Fatal("the unrelated peer failed to carry traffic on its existing session")
	}
	checkOwner(1)
}

func TestLiveExportDuringFirewallAndWriteFailures(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	const name = "wg-export"
	path := filepath.Join(dir, name+".conf")
	m := testManager(t, dir)
	s := testStartup(t)
	s.DisableIPv6 = true
	s.Firewall = &firewall.Config{Enabled: new(true)}
	var keys []string
	for i := range 3 {
		key := testKey(t)
		keys = append(keys, key.PublicKey().String())
		s.Clients = append(s.Clients, network.ClientSettings{
			ID: i + 1, PublicKey: keys[i], IPv4Address: fmt.Sprintf("10.8.0.%d", i+2), IPv6Address: fmt.Sprintf("fd08::%d", i+2),
		})
	}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	checkExport := func(want []string) {
		t.Helper()
		file, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for line := range strings.SplitSeq(string(file), "\n") {
			if key, ok := strings.CutPrefix(line, "PublicKey = "); ok {
				got = append(got, key)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("exported peers = %v, want %v", got, want)
		}
	}
	s.Clients = s.Clients[:2]
	s.Clients[0].FirewallIPs = []string{"bad-destination"}
	if err := m.ApplySettings(name, s); err == nil || !strings.Contains(err.Error(), "invalid firewall destination") {
		t.Fatalf("expected firewall error: %v", err)
	}
	checkExport(keys[:2])

	// A directory at the destination makes atomic rename fail even under root.
	if err := os.Rename(path, path+".previous"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	s.Clients = s.Clients[:1]
	err := m.ApplySettings(name, s)
	writeErr, ok := errors.AsType[*os.LinkError](err)
	if !ok || writeErr.Op != "rename" || filepath.Base(writeErr.New) != name+".conf" {
		t.Fatalf("expected an export error: %v", err)
	}
	if !strings.Contains(err.Error(), "invalid firewall destination") {
		t.Fatalf("export error hid the firewall failure: %v", err)
	}
	if got := runCommand(t, "wg", "show", name, "peers"); got != keys[0] {
		t.Fatal("write failure blocked a live revocation:", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	s.Clients[0].FirewallIPs = nil
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	checkExport(keys[:1])
}

func TestApplyTunnelRetriesDefaultChange(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-default-edit"
	s := testStartup(t)
	s.RoutingTable = "auto"
	key := testKey(t)
	s.Clients = testClients(key, "192.0.2.0/24")
	s.Hooks.PostUp = `grep "^PublicKey = " "$CONFIG_FILE" >> "$CONFIG_FILE.log" || true`
	first, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	next := testKey(t)
	s.Clients = testClients(next, "::/0", "198.51.100.0/24")
	runCommand(t, "ip", "-6", "rule", "add", "pref", "32765", "lookup", "600")
	routes := func() string { return runCommand(t, "ip", "-4", "route", "show", "dev", name) }
	for range 2 {
		if err := replace(m, name, "wireguard", s); !errors.Is(err, policy.ErrPriorities) {
			t.Fatalf("expected priority conflict: %v", err)
		}
		if got := routes(); !strings.Contains(got, "192.0.2.0/24") || strings.Contains(got, "198.51.100.0/24") {
			t.Fatal("blocked restart changed site routes:", got)
		}
	}
	if got := runCommand(t, "wg", "show", name, "peers"); got != next.PublicKey().String() {
		t.Fatal("priority conflict blocked peer revocation:", got)
	}
	if link, err := m.Status(name); err != nil || link == nil || link.Index != first.Index {
		t.Fatalf("priority conflict replaced the link: %+v (%v)", link, err)
	}
	if err := m.Maintain(name, s); err != nil {
		t.Fatal(err)
	}
	if got := routes(); strings.Contains(got, "192.0.2.0/24") || !strings.Contains(got, "198.51.100.0/24") {
		t.Fatal("maintenance left stale site routes:", got)
	}
	runCommand(t, "ip", "-6", "rule", "del", "pref", "32765", "lookup", "600")
	runCommand(t, "ip", "link", "set", "lo", "up")
	s.Clients[0].ServerAllowedIPs = append(s.Clients[0].ServerAllowedIPs, "2001:db8:1::/64")
	runCommand(t, "ip", "-6", "route", "add", "2001:db8:1::/64", "dev", "lo")
	if err := replace(m, name, "wireguard", s); !errors.Is(err, network.ErrRouteConflict) || strings.Count(err.Error(), "conflicting route") != 1 {
		t.Fatalf("expected a single startup route conflict: %v", err)
	}
	gateway, err := m.Status(name)
	if err != nil || gateway == nil || !gateway.Up || gateway.Index == first.Index {
		t.Fatalf("expected the new gateway to be running: %+v (%v)", gateway, err)
	}
	if got := runCommand(t, "ip", "-6", "route", "get", "2001:db8:2::1"); !strings.Contains(got, "dev "+name) {
		t.Fatal("default route missing during site conflict:", got)
	}
	s.Clients[0].ServerAllowedIPs = []string{"::/0"}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "wg", "show", name, "listen-port"); got != "51820" {
		t.Fatal("unexpected listen port:", got)
	}
	if link, err := m.Status(name); err != nil || link == nil || link.Index != gateway.Index {
		t.Fatalf("withdrawing the pending site restarted the gateway: %+v (%v)", link, err)
	}
	s.Clients = []network.ClientSettings{}
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "ip", "-6", "rule", "show"); strings.Contains(got, "suppress_prefixlength") {
		t.Fatal("default rule survived removal:", got)
	}
	seen, err := os.ReadFile(hookConfigPath(dir, name) + ".log")
	if err != nil || string(seen) != "PublicKey = "+key.PublicKey().String()+"\nPublicKey = "+next.PublicKey().String()+"\n" {
		t.Fatalf("unexpected configurations seen by PostUp: %q (%v)", seen, err)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplySettings(name, s); err == nil {
		t.Fatal("live update restarted an explicitly stopped tunnel")
	}
}

func TestEquivalentDefaultTablesKeepServingGeneration(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	const name = "wg-table-alias"
	s := testStartup(t)
	s.RoutingTable = "100"
	log := filepath.Join(dir, "hooks.log")
	t.Setenv("WG_TEST_HOOK_LOG", log)
	m := testManager(t, dir)
	s.Hooks.PostUp = `echo "up {{table}}" >> "$WG_TEST_HOOK_LOG"`
	s.Hooks.PostDown = `grep -E '^(Table|PublicKey) = ' "$CONFIG_FILE" >> "$WG_TEST_HOOK_LOG"; echo "down {{table}}" >> "$WG_TEST_HOOK_LOG"`
	key := testKey(t)
	s.Clients = testClients(key, "0.0.0.0/0", "::/0")
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	s.RoutingTable = "0144"
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	next := testKey(t)
	s.Clients = testClients(next, "0.0.0.0/0", "::/0")
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	if got, err := m.Status(name); err != nil || got == nil || got.Index != link.Index {
		t.Fatalf("equivalent table replaced the serving link: %+v (%v)", got, err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, name+".conf")); err != nil || !strings.Contains(string(data), "\nTable = 0144\n") {
		t.Fatalf("public export lost the saved table spelling: %v", err)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "cat", log); got != "up 100\nTable = 100\nPublicKey = "+next.PublicKey().String()+"\ndown 100" {
		t.Fatal("down hook did not receive the running table and peer:", got)
	}
}

func TestNumericDefaultConflictKeepsRunningTunnel(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	const name = "wg-table"
	s := testStartup(t)
	s.RoutingTable = "100"
	log := filepath.Join(dir, "hooks.log")
	t.Setenv("WG_TEST_HOOK_LOG", log)
	m := testManager(t, dir)
	s.Hooks.PostUp = `echo "up {{table}}" >> "$WG_TEST_HOOK_LOG"`
	key := testKey(t)
	s.Clients = testClients(key, "0.0.0.0/0")
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "link", "set", "lo", "up")
	runCommand(t, "ip", "-4", "route", "add", "default", "dev", "lo", "table", "200")
	s.RoutingTable = "200"
	if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("explicit restart allowed a numeric default conflict: %v", err)
	}
	m.ExpectStagedSave(t, name, s, network.ErrPendingDefaultRoutes)
	if live, err := m.Status(name); err != nil || live == nil || live.Index != link.Index || !live.Up {
		t.Fatalf("lost serving generation: %+v (%v)", live, err)
	}
	if got := runCommand(t, "ip", "-4", "route", "show", "table", "100", "exact", "default"); !strings.Contains(got, "dev "+name) {
		t.Fatal("lost the running default route:", got)
	}
	if got := runCommand(t, "cat", log); got != "up 100" {
		t.Fatal("replayed hooks while waiting for a route:", got)
	}
	runCommand(t, "ip", "-4", "route", "del", "default", "dev", "lo", "table", "200")
	// A route installed by an operator or hook on the old link will disappear
	// during teardown even when it has a gateway and is not manager-owned.
	runCommand(t, "ip", "-4", "route", "add", "default", "via", "10.8.0.2", "dev", name, "table", "200")
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "cat", log); got != "up 100\nup 200" {
		t.Fatal("expected PostUp after the default became available:", got)
	}
}

func TestBlockedDefaultKeepsServingSiteTable(t *testing.T) {
	enterNetworkNamespace(t)
	const name, site = "wg-sites", "192.0.2.0/24"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "off"
	s.Clients = testClients(testKey(t), site)
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	s.RoutingTable = "100"
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "link", "set", "lo", "up")
	runCommand(t, "ip", "route", "add", "default", "dev", "lo", "table", "200")
	s.RoutingTable = "200"
	s.Clients[0].ServerAllowedIPs = []string{site, "0.0.0.0/0"}
	if err := replace(m, name, "wireguard", s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("expected blocked restart: %v", err)
	}
	if got := runCommand(t, "ip", "route", "show", "table", "100", "exact", site); !strings.Contains(got, "dev "+name) {
		t.Fatal("serving site disappeared:", got)
	}
	if got := runCommand(t, "ip", "route", "show", "table", "200", "exact", site); got != "" {
		t.Fatal("site moved before restart:", got)
	}
	runCommand(t, "ip", "route", "del", "default", "dev", "lo", "table", "200")
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "ip", "route", "show", "table", "200", "exact", site); !strings.Contains(got, "dev "+name) {
		t.Fatal("replacement site missing:", got)
	}
}

func TestHintWriteFailureInvalidatesCachedObservation(t *testing.T) {
	for _, tc := range []struct {
		retry     string
		migration bool
	}{
		{retry: "apply"},
		{retry: "maintain"},
		{retry: "maintain", migration: true},
		{retry: "shutdown"},
		{retry: "empty"},
	} {
		scenario := tc.retry
		if tc.migration {
			scenario = "migration"
		}
		t.Run(scenario, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name, first, second = "wg-hint-retry", "192.0.2.1:51820", "192.0.2.2:51820"
			dir := t.TempDir()
			m := testManager(t, dir)
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			roam := func(endpoint string) {
				runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", endpoint)
			}
			roam(first)
			if err := m.MaintainRoutes(name); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, ".wg-easy", "go-learned-"+name)
			original, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(original, []byte(first)) {
				t.Fatalf("first observation: %s (%v)", original, err)
			}
			former := filepath.Join(dir, ".wg-easy", "go-learned-wg-old")
			if tc.migration {
				then := time.Unix(1, 0)
				if err := os.Chtimes(path, then, then); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(former, bytes.ReplaceAll(original, []byte(first), []byte("192.0.2.3:51820")), 0600); err != nil {
					t.Fatal(err)
				}
			}
			roam(second)
			// Leave the snapshot readable so the failure reaches the atomic
			// write. This pass only writes the new endpoint observation.
			var limit unix.Rlimit
			if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &limit); err != nil {
				t.Fatal(err)
			}
			short := limit
			short.Cur = uint64(len(original) - 1)
			if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &short); err != nil {
				t.Fatal(err)
			}
			err = m.MaintainRoutes(name)
			if restore := unix.Setrlimit(unix.RLIMIT_FSIZE, &limit); restore != nil {
				t.Fatal(restore)
			}
			if !errors.Is(err, unix.EFBIG) {
				t.Fatalf("failed hint write: %v", err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
				t.Fatalf("failed write changed the previous snapshot: %s (%v)", got, err)
			}
			// Model an error after rename, when the new value is already visible.
			if err := os.WriteFile(path, bytes.ReplaceAll(original, []byte(first), []byte(second)), 0600); err != nil {
				t.Fatal(err)
			}
			roam(first)
			switch tc.retry {
			case "empty":
				s.Clients = s.Clients[:0]
				if err := m.ApplySettings(name, s); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("retry kept a removed peer's hint: %v", err)
				}
				return
			case "apply":
				err = m.ApplySettings(name, s)
			case "maintain":
				err = m.MaintainRoutes(name)
			case "shutdown":
				err = m.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
				t.Fatalf("retry left %s (%v), want %s", got, err, original)
			}
			if tc.migration {
				if _, err := os.Stat(former); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("maintenance left the former snapshot: %v", err)
				}
				if err := m.Close(); err != nil {
					t.Fatal(err)
				}
				m = testManager(t, dir)
				s.Network.IPv4CIDR = "192.0.2.0/24"
				s.Clients[0].IPv4Address = "192.0.2.4"
				if _, err := m.StartTunnel(name, "wireguard", s); !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), "192.0.2.1") {
					t.Fatalf("reopened volume lost the live endpoint: %v", err)
				}
			}
		})
	}
}

func TestBlockedDefaultAfterHintReadFailure(t *testing.T) {
	enterNetworkNamespace(t)
	const name, site = "wg-sites", "192.0.2.0/24"
	dir := t.TempDir()
	m := testManager(t, dir)
	s := testStartup(t)
	s.RoutingTable = "100"
	s.Clients = testClients(testKey(t), site)
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "link", "set", "lo", "up")
	runCommand(t, "ip", "route", "add", "10.8.0.99/32", "dev", "lo")
	runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", "10.8.0.99:51821")
	path := filepath.Join(dir, ".wg-easy", "go-learned-"+name)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	s.RoutingTable = "200"
	if err := m.ApplySettings(name, s); err == nil || !strings.Contains(err.Error(), "read endpoint snapshot for "+name) {
		t.Fatalf("expected the unsafe snapshot to block the hint read: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "route", "add", "default", "dev", "lo", "table", "300")
	s.RoutingTable = "300"
	s.Clients[0].ServerAllowedIPs = []string{site, "0.0.0.0/0"}
	if err := replace(m, name, "wireguard", s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("expected blocked restart: %v", err)
	}
	if got := runCommand(t, "ip", "route", "show", "table", "200", "exact", site); !strings.Contains(got, "dev "+name) {
		t.Fatal("lost the site in the serving table:", got)
	}
	if err := m.Maintain(name, s); err != nil {
		t.Fatal(err)
	}
	if hints, err := os.ReadFile(path); err != nil || !bytes.Contains(hints, []byte("10.8.0.99:51821")) {
		t.Fatalf("missing live endpoint after snapshot read failure: %s (%v)", hints, err)
	}
}

func TestNumericIPv6DefaultChecksReplacementMetric(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-table6"
	s := testStartup(t)
	s.RoutingTable = "100"
	key := testKey(t)
	s.Clients = testClients(key, "::/0")
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	s.RoutingTable = "200"
	runCommand(t, "ip", "link", "set", "lo", "up")
	runCommand(t, "ip", "-6", "route", "add", "default", "dev", "lo", "table", "200", "metric", "2048")
	runCommand(t, "ip", "-6", "route", "add", "default", "dev", "lo", "table", "200", "metric", "1024")
	if err := replace(m, name, "wireguard", s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("accepted an equally preferred default: %v", err)
	}
	runCommand(t, "ip", "-6", "route", "del", "default", "dev", "lo", "table", "200", "metric", "1024")
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "ip", "-6", "route", "show", "table", "200", "exact", "default"); !strings.Contains(got, "dev "+name) || !strings.Contains(got, "metric 2048") {
		t.Fatal("missing tunnel default or host backup:", got)
	}
}

func TestReconcileAccessExportsServingPeersToDownHook(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-access-file"
	const endpoint = "192.0.2.1:51820"
	const servedSite, stagedSite = "198.51.100.0/24", "203.0.113.0/24"
	s := testStartup(t)
	s.RoutingTable, s.MTU, s.DisableIPv6 = "100", 1400, true
	captured := filepath.Join(dir, "postdown.conf")
	t.Setenv("WG_TEST_DOWN_CONFIG", captured)
	s.Hooks.PostDown = `cp "$CONFIG_FILE" "$WG_TEST_DOWN_CONFIG"`
	s.Hooks.PreUp = "true # original"
	s.Clients = testClients(testKey(t), servedSite)
	s.Clients[0].ServerEndpoint = new(endpoint)
	oldPSK, newPSK := testKey(t).String(), testKey(t).String()
	s.Clients[0].PreSharedKey = &oldPSK
	revoked := testClients(testKey(t))[0]
	revoked.ID, revoked.IPv4Address, revoked.IPv6Address = 2, "10.8.0.3", "fd08::3"
	s.Clients = append(s.Clients, revoked)
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}

	oldPrivate := s.Device.PrivateKey
	s.Device.PrivateKey, s.Device.ListenPort = testKey(t).String(), 51830
	s.Hooks.PreUp = "true # staged"
	s.RoutingTable, s.MTU = "200", 1300
	s.Clients = s.Clients[:1]
	const stagedEndpoint = "192.0.2.2:51820"
	s.Clients[0].PreSharedKey, s.Clients[0].ServerEndpoint = &newPSK, new(stagedEndpoint)
	s.Clients[0].ServerAllowedIPs = []string{servedSite, stagedSite}
	if err := m.ReconcileAccess(name, s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "wg", "show", name, "preshared-keys"); got != s.Clients[0].PublicKey+"\t"+newPSK {
		t.Fatal("serving peer set or preshared key differs after access reconciliation")
	}
	if err := m.Recover(name, false); err != nil {
		t.Fatal(err)
	}
	for _, file := range []struct {
		path, key, port, mtu, table, preUp, endpoint, allowed string
	}{
		{captured, oldPrivate, "51820", "1400", "100", "true # original", endpoint, "10.8.0.2/32, " + servedSite},
		{filepath.Join(dir, name+".conf"), s.Device.PrivateKey, "51830", "1300", "200", "true # staged", stagedEndpoint, "10.8.0.2/32, " + servedSite + ", " + stagedSite},
	} {
		data, err := os.ReadFile(file.path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Count(data, []byte("\n[Peer]\n")) != 1 || bytes.Contains(data, []byte(revoked.PublicKey)) || bytes.Contains(data, []byte(oldPSK)) {
			t.Errorf("%s retained a revoked peer or the previous preshared key", filepath.Base(file.path))
		}
		for field, want := range map[string]string{
			"PrivateKey": file.key, "ListenPort": file.port, "MTU": file.mtu, "Table": file.table, "PreUp": file.preUp,
			"PublicKey": s.Clients[0].PublicKey, "PresharedKey": newPSK, "Endpoint": file.endpoint, "AllowedIPs": file.allowed,
		} {
			if !bytes.Contains(data, []byte("\n"+field+" = "+want+"\n")) {
				t.Errorf("%s has the wrong %s", filepath.Base(file.path), field)
			}
		}
	}
}

func TestRejectedRecoveryExportsServingPeersToPostDown(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-reject-down"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	retained := s.Clients[0].PublicKey
	expired := network.ClientSettings{ID: 2, PublicKey: testKey(t).PublicKey().String(), IPv4Address: "10.8.0.3", IPv6Address: "fd08::3"}
	s.Clients = append(s.Clients, expired)
	t.Setenv("WG_TEST_DOWN_CONFIG", filepath.Join(dir, "postdown.conf"))
	s.Hooks.PreDown = "wg set %i peer " + retained + ` endpoint 198.51.100.99:51821 && echo ran >> "$WG_TEST_DOWN_CONFIG.runs"`
	s.Hooks.PostDown = `cp "$CONFIG_FILE" "$WG_TEST_DOWN_CONFIG"`
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}

	// The application omits a client that expired since the last save.
	s.Clients = s.Clients[:1]
	s.Network = new(*s.Network)
	s.Network.IPv4CIDR = "198.51.100.0/24"
	s.AddressChanges = []network.AddressChange{{ID: 1, IPv4Address: new("198.51.100.2")}}
	s.Device.ListenPort = 51830
	if _, err := m.RestartTunnel(name, "wireguard", s); !errors.Is(err, network.ErrRestartRejected) || !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("recovery after peer roamed into the staged pool: %v", err)
	}
	if link, err := m.Status(name); err != nil || link == nil || !link.Up || link.Index != original.Index {
		t.Fatalf("serving link after rejection: %+v (%v)", link, err)
	}
	if peers := runCommand(t, "wg", "show", name, "peers"); peers != retained {
		t.Fatalf("serving peers = %q, want only the retained key", peers)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	if runs := runCommand(t, "cat", os.Getenv("WG_TEST_DOWN_CONFIG")+".runs"); runs != "ran" {
		t.Fatalf("PreDown ran more than once: %q", runs)
	}
	for _, file := range []struct{ path, port string }{
		{os.Getenv("WG_TEST_DOWN_CONFIG"), "51820"},
		{filepath.Join(dir, name+".conf"), "51830"},
	} {
		data, err := os.ReadFile(file.path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(data, []byte("\nPublicKey = "+retained+"\n")) || bytes.Contains(data, []byte(expired.PublicKey)) {
			t.Errorf("%s does not match the serving peer set", filepath.Base(file.path))
		}
		if !bytes.Contains(data, []byte("\nListenPort = "+file.port+"\n")) {
			t.Errorf("%s did not record port %s", filepath.Base(file.path), file.port)
		}
	}
}

func TestReconcileAccessKeepsRecreatedPeerPassive(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-passive"
	s := testStartup(t)
	captured := filepath.Join(dir, "postdown.conf")
	t.Setenv("WG_TEST_DOWN_CONFIG", captured)
	s.Hooks.PostDown = `cp "$CONFIG_FILE" "$WG_TEST_DOWN_CONFIG"`
	clients := testClients(testKey(t))
	clients[0].ServerEndpoint = new("192.0.2.1:51820")
	s.Clients = clients
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	s.Clients = []network.ClientSettings{}
	if err := m.ReconcileAccess(name, s); err != nil {
		t.Fatal(err)
	}
	s.Clients = clients
	if err := m.ReconcileAccess(name, s); err != nil {
		t.Fatal(err)
	}
	// Access reconciliation recreated the peer without configuring an endpoint.
	if got := runCommand(t, "wg", "show", name, "endpoints"); got != clients[0].PublicKey+"\t(none)" {
		t.Fatalf("recreated peer endpoint: %s", got)
	}
	// Model an observed roaming address before the next retry.
	runCommand(t, "wg", "set", name, "peer", clients[0].PublicKey, "endpoint", "192.0.2.2:51820")
	if err := m.ReconcileAccess(name, s); err != nil {
		t.Fatal(err)
	}
	if err := m.Recover(name, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(captured)
	if err != nil || !bytes.Contains(data, []byte("\nPublicKey = "+clients[0].PublicKey+"\n")) || bytes.Contains(data, []byte("\nEndpoint = ")) {
		t.Fatalf("recreated peer lost its passive configuration in PostDown: %v", err)
	}
}

func TestCheckRevokesPeerDuringBlockedRestart(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-preflight"
	s := testStartup(t)
	t.Setenv("WG_TEST_TEARDOWN", filepath.Join(dir, "teardown"))
	s.Hooks.PostDown = `cat "$CONFIG_FILE" > "$WG_TEST_TEARDOWN"; echo "$CONFIG_FILE" > "$WG_TEST_TEARDOWN.path"; [[ $(stat -c %a "$CONFIG_FILE") == 600 ]]`
	s.RoutingTable = "auto"
	for i := range 2 {
		key := testKey(t)
		s.Clients = append(s.Clients, network.ClientSettings{
			ID: i + 1, PublicKey: key.PublicKey().String(),
			IPv4Address: fmt.Sprintf("10.8.0.%d", i+2), IPv6Address: fmt.Sprintf("fd08::%d", i+2),
		})
	}
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	// Only the remaining peer's usable sites reach access reconciliation.
	access := s
	access.Clients = slices.Clone(s.Clients[1:])
	access.Clients[0].ServerAllowedIPs = []string{"192.0.2.0/24"}
	for _, table := range []string{"auto", "off"} {
		if err := m.ApplySettings(name, s); err != nil {
			t.Fatal(err)
		}
		access.RoutingTable = table
		if err := m.ReconcileAccess(name, access); err != nil {
			t.Fatalf("reconciling access with table %s: %v", table, err)
		}
		if got := runCommand(t, "wg", "show", name, "peers"); got != access.Clients[0].PublicKey {
			t.Fatalf("unexpected peers after revocation with table %s: %s", table, got)
		}
		file, err := os.ReadFile(filepath.Join(dir, name+".conf"))
		if err != nil || strings.Contains(string(file), s.Clients[0].PublicKey) || !strings.Contains(string(file), access.Clients[0].PublicKey) || !bytes.Contains(file, []byte("AllowedIPs = 10.8.0.3/32, fd08::3/128, 192.0.2.0/24\n")) {
			t.Fatalf("restart with table %s did not export the saved peer list: %v", table, err)
		}
	}
	// Withdraw the rejected save and make a live edit before the next restart.
	s.Clients[0].ServerAllowedIPs = []string{"192.0.2.0/24"}
	s.Clients[1].ServerAllowedIPs = []string{"198.18.0.0/24"}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name+".conf")
	removedKey := s.Clients[0].PublicKey
	occupySocketMarks(t)
	s.Clients = s.Clients[1:]
	runCommand(t, "ip", "link", "set", "lo", "up")
	runCommand(t, "ip", "route", "add", "198.51.100.0/24", "dev", "lo")
	s.Clients[0].ServerAllowedIPs = []string{"::/0", "198.18.0.0/24", "198.51.100.0/24", "203.0.113.0/24"}
	if _, err := m.PrepareRestart(name, s); !errors.Is(err, policy.ErrMark) {
		t.Fatalf("restart preflight missed the mark conflict: %v", err)
	}
	if got := runCommand(t, "wg", "show", name, "peers"); got != s.Clients[0].PublicKey {
		t.Fatal("restart preflight left a revoked peer:", got)
	}
	if current, err := m.Status(name); err != nil || current == nil || current.Index != link.Index {
		t.Fatalf("restart preflight replaced the link: %+v (%v)", current, err)
	}
	saved, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(saved, []byte("::/0")) {
		t.Fatal("missing pending default in saved export:", err)
	}
	if err := m.Recover(name, false); err != nil {
		t.Fatal(err)
	}
	if seen, err := os.ReadFile(os.Getenv("WG_TEST_TEARDOWN")); err != nil || !bytes.Contains(seen, []byte("AllowedIPs = 10.8.0.3/32, fd08::3/128, 198.18.0.0/24\n")) || strings.Contains(string(seen), removedKey) || !strings.Contains(string(seen), s.Clients[0].PublicKey) {
		t.Fatal("recovered PostDown did not see just the verified serving routes:", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, saved) {
		t.Fatal("teardown changed the saved export:", err)
	}
	snapshot := runCommand(t, "cat", os.Getenv("WG_TEST_TEARDOWN")+".path")
	if filepath.Base(snapshot) != name+".conf" {
		t.Fatal("down hook lost the interface filename:", snapshot)
	}
	if _, err := os.Stat(snapshot); !os.IsNotExist(err) {
		t.Fatal("private configuration survived teardown:", err)
	}
}

func TestCancelStagedPortRefreshesDownConfigBeforePublish(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-stage"
	s := testStartup(t)
	s.Hooks.PostDown = "true"
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	s.Device.ListenPort = 51830
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	public := filepath.Join(dir, name+".conf")
	private := filepath.Join(dir, ".wg-easy", "down-configs", name+".conf")
	first := s.Clients[0].PublicKey
	if cfg, err := os.ReadFile(private); err != nil || !strings.Contains(string(cfg), first) {
		t.Fatalf("no staged down config: %v", err)
	}
	// Block the public rename after the serving peers have changed.
	if err := os.Rename(public, public+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(public, 0700); err != nil {
		t.Fatal(err)
	}
	s.Device.ListenPort = 51820
	s.Clients = testClients(testKey(t))
	if err := m.ApplySettings(name, s); !errors.Is(err, unix.EEXIST) && !errors.Is(err, unix.EISDIR) {
		t.Fatalf("expected publication failure: %v", err)
	}
	cfg, err := os.ReadFile(private)
	if err != nil || strings.Contains(string(cfg), first) || !strings.Contains(string(cfg), s.Clients[0].PublicKey) {
		t.Fatalf("down config missed the live peer replacement: %v", err)
	}
	if err := os.Remove(public); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(private); err != nil || !bytes.Equal(after, cfg) {
		t.Fatalf("matching public export displaced the live hook input: %v", err)
	}
}

func TestNumericDefaultMultipathRestart(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, family, old1, old2, other string
		group, mixed, survives                  bool
	}{
		{"IPv4/inline", "0.0.0.0/0", "-4", "10.8.0.2", "10.8.0.3", "192.0.2.2", false, true, false},
		{"IPv6/inline", "::/0", "-6", "fd08::2", "fd08::3", "fd99::2", false, false, false},
		{"IPv6/mixed", "::/0", "-6", "fd08::2", "fd08::3", "fd99::2", false, true, true},
		{"IPv4/group", "0.0.0.0/0", "-4", "10.8.0.2", "10.8.0.3", "192.0.2.2", true, false, false},
		{"IPv4/mixed-group", "0.0.0.0/0", "-4", "10.8.0.2", "10.8.0.3", "192.0.2.2", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			m := testManager(t, t.TempDir())
			const name = "wg-multipath"
			s := testStartup(t)
			s.RoutingTable = "100"
			key := testKey(t)
			s.Clients = testClients(key, tc.prefix)
			original, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			addr, link := tc.old2, name
			if tc.mixed {
				runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
				runCommand(t, "ip", "link", "set", "wan", "up")
				runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
				runCommand(t, "ip", "-6", "addr", "add", "fd99::1/64", "nodad", "dev", "wan")
				addr, link = tc.other, "wan"
			}
			if tc.group {
				runCommand(t, "ip", "nexthop", "add", "id", "1", "via", tc.old1, "dev", name)
				runCommand(t, "ip", "nexthop", "add", "id", "2", "via", addr, "dev", link)
				runCommand(t, "ip", "nexthop", "add", "id", "3", "group", "1/2")
				runCommand(t, "ip", tc.family, "route", "add", "default", "nhid", "3", "table", "200")
			} else {
				runCommand(t, "ip", tc.family, "route", "add", "default", "table", "200", "nexthop", "via", tc.old1, "dev", name, "nexthop", "via", addr, "dev", link)
			}
			s.RoutingTable = "200"
			err = replace(m, name, "wireguard", s)
			if tc.survives {
				if !errors.Is(err, network.ErrRouteConflict) {
					t.Fatalf("expected surviving multipath default to block restart, got %v", err)
				}
				if live, err := m.Status(name); err != nil || live == nil || live.Index != original.Index {
					t.Fatalf("lost original tunnel: %+v (%v)", live, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if route := runCommand(t, "ip", tc.family, "route", "show", "table", "200", "exact", "default"); !strings.Contains(route, "dev "+name) || strings.Contains(route, "via") {
				t.Fatalf("expected replacement tunnel default, got %s", route)
			}
		})
	}
}
