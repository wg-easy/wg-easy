//go:build !simhost

package network_test

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"golang.org/x/sys/unix"
)

func enterNetworkNamespace(t *testing.T) {
	t.Helper()
	network.EnterNetworkNamespace(t)
}

func TestMaintenanceReplacesWithdrawnOperatorSite(t *testing.T) {
	enterNetworkNamespace(t)
	const name, site = "wg-site", "198.51.100.0/24"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.MTU = 1400
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "route", "add", site, "dev", name, "proto", "99")
	original := runCommand(t, "ip", "route", "show", "exact", site)
	s.Clients[0].ServerAllowedIPs = []string{site}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "ip", "route", "show", "exact", site); got != original {
		t.Fatal("operator route changed:", got)
	}
	runCommand(t, "ip", "route", "del", site, "dev", name)
	if err := m.MaintainRoutes(name); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "ip", "route", "show", "exact", site); !strings.Contains(got, "dev "+name) {
		t.Fatal("missing saved site:", got)
	}
}

func TestMaintenanceFollowsRoamingEndpoints(t *testing.T) {
	for _, table := range []string{"auto", "254"} {
		t.Run(table, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name, site = "wg-roam", "198.51.100.0/24"
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			runCommand(t, "ip", "route", "add", "default", "dev", "wan")
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.RoutingTable = table
			s.Clients = testClients(testKey(t), site)
			// A peer can roam away from a configured endpoint as well.
			if table == "254" {
				s.Clients[0].ServerEndpoint = new("192.0.2.2:51821")
			}
			link, err := m.StartTunnel(name, "wireguard", s)
			if err != nil || link.PendingRoutes != nil {
				t.Fatalf("start site: %+v (%v)", link, err)
			}
			siteRoute := func() string { return runCommand(t, "ip", "route", "show", "exact", site) }
			if got := siteRoute(); !strings.Contains(got, "dev "+name) {
				t.Fatal("missing initial site route:", got)
			}
			runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", "198.51.100.9:51821")
			for range 2 {
				if err := m.MaintainRoutes(name); !errors.Is(err, network.ErrRouteConflict) {
					t.Fatalf("expected a pending site after roaming: %v", err)
				}
				if got := siteRoute(); got != "" {
					t.Fatal("recursive site still installed:", got)
				}
			}
			runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", "203.0.113.9:51821")
			if err := m.MaintainRoutes(name); err != nil {
				t.Fatal(err)
			}
			if got := siteRoute(); !strings.Contains(got, "dev "+name) {
				t.Fatal("site missing after the endpoint moved away:", got)
			}
		})
	}
}

func TestRouteReconciliation(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-route-test"
	s := testStartup(t)
	link, err := m.StartTunnel(name, "wireguard", s)
	if errors.Is(err, unix.EOPNOTSUPP) {
		t.Skip("requires kernel WireGuard")
	}
	if err != nil {
		t.Fatal(err)
	}
	key := testKey(t)
	apply := func(table string, prefixes ...string) error {
		s.RoutingTable = table
		s.Clients = testClients(key, prefixes...)
		return m.ApplySettings(name, s)
	}
	sync := func(table string, prefixes ...string) {
		t.Helper()
		if err := apply(table, prefixes...); err != nil {
			t.Fatal(err)
		}
	}
	routes := func(table int, prefix string) []netlink.Route {
		t.Helper()
		_, dst, err := net.ParseCIDR(prefix)
		if err != nil {
			t.Fatal(err)
		}
		family := netlink.FAMILY_V4
		if len(dst.Mask) == net.IPv6len {
			family = netlink.FAMILY_V6
		}
		result, err := netlink.RouteListFiltered(family, &netlink.Route{Table: table, Dst: dst}, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
		if err != nil && !errors.Is(err, unix.ENOENT) {
			t.Fatal(err)
		}
		return result
	}
	check := func(table int, prefix string, protocol int) {
		t.Helper()
		got := routes(table, prefix)
		if protocol == 0 && len(got) == 0 {
			return
		}
		if len(got) != 1 || int(got[0].Protocol) != protocol {
			t.Fatalf("%s table %d: got %v, want protocol %d", prefix, table, got, protocol)
		}
	}
	const site = "192.0.2.0/24"
	const peer = "192.0.2.7/32"
	const v6 = "2001:db8:1::/64"
	const numeric = 70000

	sync("auto", peer, "192.0.2.77/24", site, v6)
	sync("auto", peer, site, v6)
	check(254, site, 242)
	check(254, peer, 242)
	check(254, "10.8.0.2/32", 0) // The connected pool already routes the client's address.
	check(254, v6, 242)
	sync("auto", "192.0.2.7")
	check(254, site, 0)
	check(254, v6, 0)
	check(254, peer, 242)

	sync("70000", "::ffff:192.0.2.7/128")
	check(numeric, "::ffff:192.0.2.7/128", 242)

	sync("70000", site, peer, v6)
	check(numeric, "::ffff:192.0.2.7/128", 0)
	check(254, peer, 0)
	for _, dst := range []string{site, peer, v6} {
		check(numeric, dst, 242)
	}
	// Preserve an operator replacement even if it retains our protocol and metric.
	replacement := routes(numeric, site)[0]
	replacement.MTU = 1400
	if err := netlink.RouteReplace(&replacement); err != nil {
		t.Fatal(err)
	}
	checkReplacement := func() {
		t.Helper()
		got := routes(numeric, site)
		if len(got) != 1 || got[0].Protocol != 242 || got[0].MTU != 1400 {
			t.Fatalf("operator route changed: %v", got)
		}
	}
	sync("off")
	checkReplacement()
	for _, dst := range []string{peer, v6} {
		check(numeric, dst, 0)
	}
	// A direct route from another owner can satisfy a request without being claimed.
	sync("70000", site)
	sync("off")
	checkReplacement()

	other := &netlink.Dummy{Name: "uplink-test"}
	if err := netlink.LinkAdd(other); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(other); err != nil {
		t.Fatal(err)
	}
	_, dst, _ := net.ParseCIDR(site)
	conflict := netlink.Route{Table: 101, Dst: dst, LinkIndex: other.Index, Scope: netlink.SCOPE_LINK, Protocol: 99}
	if err := netlink.RouteAdd(&conflict); err != nil {
		t.Fatal(err)
	}
	s.MTU = 1350
	err = apply("101", site, v6)
	if err == nil || !strings.Contains(err.Error(), site) {
		t.Fatalf("missing conflict: %v", err)
	}
	if current, err := m.Status(name); err != nil || current == nil || current.MTU != s.MTU {
		t.Fatalf("site conflict blocked live MTU change: %+v (%v)", current, err)
	}
	check(101, site, 99)
	check(101, v6, 242)
	if err := netlink.RouteDel(&conflict); err != nil {
		t.Fatal(err)
	}
	s.MTU = 0
	sync("101", site, v6)
	if current, err := m.Status(name); err != nil || current == nil || current.MTU != link.MTU {
		t.Fatalf("automatic MTU was not restored on retry: %+v (%v), want %d", current, err, link.MTU)
	}
	check(101, site, 242)
	missing := routes(101, v6)[0]
	if err := netlink.RouteDel(&missing); err != nil {
		t.Fatal(err)
	}
	sync("101", site, v6)
	check(101, v6, 242)

	if err := m.Stop(link.Name); err != nil {
		t.Fatal(err)
	}
	check(101, site, 0)
	check(101, v6, 0)
}

func TestNestedSitesKeepTheirRoutes(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	const name = "wg-sites"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Clients = testClients(testKey(t), "10.1.2.0/24", "10.1.0.0/16", "2001:db8::/32", "10.8.0.77/32", "10.8.0.78/32")
	s.Hooks.PostUp = "ip route add 10.8.0.77/32 dev %i"
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}

	checkPath := func(address, device string) {
		t.Helper()
		path := runCommand(t, "ip", "route", "get", address)
		if !strings.Contains(path, "dev "+device+" ") {
			t.Fatalf("route to %s: %s, want device %s", address, path, device)
		}
	}
	// A route learned after startup must not divert traffic for an explicit site.
	runCommand(t, "ip", "route", "add", "10.1.0.0/20", "dev", "wan")
	checkPath("10.1.2.7", name)
	// PostUp owns .77 and the manager installs .78 after the hook.
	runCommand(t, "ip", "route", "add", "10.8.0.64/26", "dev", "wan")
	checkPath("10.8.0.77", name)
	checkPath("10.8.0.78", name)

	// Withdraw the IPv4 site and add an IPv6 site inside an existing tunnel route.
	s.Clients[0].ServerAllowedIPs = []string{"10.1.0.0/16", "2001:db8::/32", "2001:db8:1::/64"}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "-6", "route", "add", "2001:db8::/40", "dev", "wan")
	checkPath("10.1.2.7", "wan")
	checkPath("2001:db8:1::7", name)
	checkPath("10.8.0.77", name)
	checkPath("10.8.0.78", "wan")

	runCommand(t, "ip", "route", "add", "10.2.0.0/16", "dev", name)
	s.Clients[0].ServerAllowedIPs = append(s.Clients[0].ServerAllowedIPs, "10.2.2.0/24")
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "route", "add", "10.2.0.0/20", "dev", "wan")
	checkPath("10.2.2.7", name)
}

func TestAutomaticSiteProtectsPeerEndpoint(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "-6", "address", "add", "2001:db8:1::1/64", "dev", "wan", "nodad")
	runCommand(t, "ip", "-6", "route", "add", "default", "dev", "wan")

	const name, site, endpoint = "wg-endpoint", "2001:db8:500::/64", "2001:db8:500::2"
	key := testKey(t)
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Clients = testClients(key)
	s.Clients[0].ServerEndpoint = new("[" + endpoint + "]:12345")
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}

	checkPath := func() {
		t.Helper()
		mark := runCommand(t, "wg", "show", name, "fwmark")
		if got := runCommand(t, "ip", "-6", "route", "get", endpoint, "mark", mark, "ipproto", "udp", "sport", "51820", "dport", "12345"); !strings.Contains(got, "dev wan") {
			t.Fatalf("encrypted endpoint traffic: %s", got)
		}
		if got := runCommand(t, "ip", "-6", "route", "get", "2001:db8:500::7"); !strings.Contains(got, "dev "+name) {
			t.Fatalf("unmarked tunnel traffic: %s", got)
		}
	}
	siteRoute := func() string { return runCommand(t, "ip", "-6", "route", "show", "exact", site) }
	s.Clients[0].ServerAllowedIPs = []string{site, "::/0"}
	if err := replace(m, name, "wireguard", s); !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), endpoint) {
		t.Fatalf("missing endpoint conflict on default-route restart: %v", err)
	}
	checkPath()
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	if link, err := m.StartTunnel(name, "wireguard", s); err != nil || !errors.Is(link.PendingRoutes, network.ErrRouteConflict) || !strings.Contains(link.PendingRoutes.Error(), endpoint) {
		t.Fatalf("cold start missed pending endpoint conflict: %+v (%v)", link, err)
	}
	if o := m.Outcome(name); o.Generation != network.Started || !o.SyncPending || o.RestartRequired || o.Next != network.Sync {
		t.Fatalf("pending site on new generation: %+v", o)
	}
	// A rejected proposal cannot clear unrelated site work on the serving link.
	s.Device.ListenPort = 51911
	holder, err := net.ListenUDP("udp4", &net.UDPAddr{Port: 51911})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, holder)
	for range 2 {
		if _, err := m.PrepareStart(name, "wireguard", true, true, nil, s); !errors.Is(err, unix.EADDRINUSE) {
			t.Fatal("expected blocked restart:", err)
		}
		if o := m.Outcome(name); o.Generation != network.Retained || !o.SyncPending || !o.RestartRequired || o.Next != network.Sync {
			t.Fatalf("lost pending site after restart rejection: %+v", o)
		}
	}
	checkPath()

	// A more-specific underlay route protects the socket even with the site in main.
	runCommand(t, "ip", "-6", "route", "add", endpoint+"/128", "dev", "wan")
	if err := m.ApplySettings(name, s); err != nil || !strings.Contains(siteRoute(), "dev "+name) {
		t.Fatalf("site retry with an uplink route: %v", err)
	}
	if o := m.Outcome(name); o.Generation != network.Retained || o.SyncPending || !o.RestartRequired || o.Next != network.Maintain {
		t.Fatalf("corrected site with staged port: %+v", o)
	}
	s.Device.ListenPort = 51820
	checkPath()
	runCommand(t, "ip", "-6", "route", "del", endpoint+"/128", "dev", "wan")
	// A peer with no saved endpoint retains its live (possibly roamed) address.
	s.Clients[0].ServerEndpoint = nil
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) || siteRoute() != "" {
		t.Fatalf("retained a recursive route for the learned endpoint: %v", err)
	}
	checkPath()
	runCommand(t, "wg", "set", name, "peer", key.PublicKey().String(), "endpoint", "[2001:db8:600::2]:12345")
	if err := m.ApplySettings(name, s); err != nil || !strings.Contains(siteRoute(), "dev "+name) {
		t.Fatalf("site retry after the peer roamed: %v", err)
	}

	s.Clients[0].ServerAllowedIPs = nil
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	link, err := m.Status(name)
	if err != nil || link == nil {
		t.Fatalf("missing serving tunnel: %+v (%v)", link, err)
	}
	runCommand(t, "wg", "set", name, "peer", key.PublicKey().String(), "endpoint", "["+endpoint+"]:12345")
	s.Clients[0].ServerAllowedIPs = []string{site, "::/0"}
	for _, restart := range []func() error{
		func() error { return m.Check(name, false, nil, s) },
		func() error { return replace(m, name, "wireguard", s) },
	} {
		if err := restart(); !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), "learned peer endpoint "+endpoint) {
			t.Fatalf("restart would lose the learned endpoint: %v", err)
		}
		if current, err := m.Status(name); err != nil || current == nil || current.Index != link.Index || siteRoute() != "" {
			t.Fatalf("restart disturbed the serving tunnel: %+v (%v)", current, err)
		}
	}
	runCommand(t, "ip", "-6", "route", "add", endpoint+"/128", "dev", "wan")
	if err := m.Check(name, false, nil, s); err != nil {
		t.Fatal(err)
	}
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	checkPath()
	if route := siteRoute(); !strings.Contains(route, "dev "+name) {
		t.Fatalf("missing site route after restart: %q", route)
	}
}

func TestNumericMainTableProtectsPeerEndpoint(t *testing.T) {
	enterNetworkNamespace(t)
	const name, endpoint, site = "wg-numeric", "198.51.100.2", "198.51.100.0/24"
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "254"
	s.Clients = testClients(testKey(t), site)
	s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil || !errors.Is(link.PendingRoutes, network.ErrRouteConflict) {
		t.Fatalf("cold start missed endpoint conflict: %+v (%v)", link, err)
	}
	siteRoute := func() string { return runCommand(t, "ip", "route", "show", "exact", site) }
	if got := siteRoute(); got != "" {
		t.Fatal("recursive site installed:", got)
	}
	runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
	s.RoutingTable = "0"
	if err := m.ApplySettings(name, s); err != nil || !strings.Contains(siteRoute(), "dev "+name) {
		t.Fatalf("protected site was not installed: %v", err)
	}
	runCommand(t, "ip", "route", "del", endpoint+"/32", "dev", "wan")
	s.RoutingTable = "0376"
	s.Clients[0].ServerEndpoint = nil
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) || siteRoute() != "" {
		t.Fatalf("recursive site survived live sync: %v", err)
	}
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), "learned peer endpoint "+endpoint) {
		t.Fatalf("restart preflight missed learned endpoint: %v", err)
	}
}

func TestShutdownRemembersNewlyLearnedEndpoint(t *testing.T) {
	enterNetworkNamespace(t)
	const name, endpoint, site = "wg-late", "198.51.100.2", "198.51.100.0/24"
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan")
	runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
	dir := t.TempDir()
	m := testManager(t, dir)
	s := testStartup(t)
	s.RoutingTable = "auto"
	key := testKey(t)
	s.Clients = testClients(key, site)
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	// The peer contacts the serving tunnel after its last settings update.
	runCommand(t, "wg", "set", name, "peer", key.PublicKey().String(), "endpoint", endpoint+":51821")
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "route", "del", endpoint+"/32", "dev", "wan")
	for _, next := range []string{"wg-renamed", name} {
		m = testManager(t, dir)
		if err := m.Recover(next, false); err != nil {
			t.Fatal(err)
		}
		link, err := m.StartTunnel(next, "wireguard", s)
		if err != nil || !errors.Is(link.PendingRoutes, network.ErrRouteConflict) {
			t.Fatalf("cold start on %s lost the last endpoint: %+v (%v)", next, link, err)
		}
		if got := runCommand(t, "ip", "route", "show", "exact", site); got != "" {
			t.Fatal("cold start installed the recursive site:", got)
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReplacementChecksPeerRoamingDuringPreDown(t *testing.T) {
	t.Run("keep new endpoint", func(t *testing.T) { rejectedRoamingRestart(t, false) })
	t.Run("return to original endpoint", func(t *testing.T) { rejectedRoamingRestart(t, true) })
}

func rejectedRoamingRestart(t *testing.T, roamBack bool) {
	t.Helper()
	enterNetworkNamespace(t)
	const name = "wg-down-roam"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	key := s.Clients[0].PublicKey
	s.Hooks.PreDown = "wg set %i peer " + key + " endpoint 198.51.100.99:51821"
	dir := t.TempDir()
	m := testManager(t, dir)
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	runCommand(t, "wg", "set", name, "peer", key, "endpoint", "192.0.2.9:51821")
	s.Network.IPv4CIDR = "198.51.100.0/24"
	s.Clients[0].IPv4Address = "198.51.100.2"
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatal(err)
	}
	if err := m.Recover(name, true); !errors.Is(err, network.ErrRestartRejected) || !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("replacement accepted a pool covering the roamed endpoint: %v", err)
	}
	if got, err := m.Status(name); err != nil || got == nil || !got.Up || m.Ready(t.Context(), name) || got.Index != original.Index {
		t.Fatalf("rejected replacement lost the serving link: %+v (%v)", got, err)
	}
	if roamBack {
		journal := filepath.Join(dir, ".wg-easy", "go-learned-"+name)
		assertSaved := func(endpoint string) {
			t.Helper()
			if data, err := os.ReadFile(journal); err != nil || !strings.Contains(string(data), endpoint) {
				t.Fatalf("missing saved endpoint %s after roaming: %v", endpoint, err)
			}
		}
		assertSaved("198.51.100.99:51821")
		runCommand(t, "wg", "set", name, "peer", key, "endpoint", "192.0.2.9:51821")
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		assertSaved("192.0.2.9:51821")
		return
	}
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("retry forgot the roamed endpoint: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan")
	// Drain all of ip's output. An early grep exit can give ip SIGPIPE
	// while it prints the cache line, failing the hook under pipefail.
	s.Hooks.PostUp = "ip route get 198.51.100.99 | grep 'dev wan' >/dev/null && ip route add 198.51.100.99/32 dev wan"
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatalf("pool diverted the passive endpoint before PostUp installed its exception: %v", err)
	}
	if route := runCommand(t, "ip", "route", "get", "198.51.100.42"); !strings.Contains(route, "dev "+name) {
		t.Fatalf("missing connected pool after PostUp: %s", route)
	}
}

// Replace the snapshot under a former name, using the IPv4-mapped
// spelling of the new observation to exercise the actual socket family.
func moveRoamingSnapshot(t *testing.T, path string) string {
	t.Setenv("WG_TEST_SNAPSHOT", path)
	return `mv "$WG_TEST_SNAPSHOT" "$WG_TEST_SNAPSHOT-old" && sed -i 's/192\.0\.2\.9/[::ffff:198.51.100.99]/' "$WG_TEST_SNAPSHOT-old"`
}

func TestSilentRestartUsesFresherJournal(t *testing.T) {
	for _, phase := range []string{"admission", "PreDown"} {
		t.Run(phase, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-silent"
			dir := t.TempDir()
			m := testManager(t, dir)
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			s.Clients = append(s.Clients, network.ClientSettings{
				ID: 2, PublicKey: testKey(t).PublicKey().String(), IPv4Address: "10.8.0.3", IPv6Address: "fd08::3",
			})
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", "192.0.2.9:51821")
			journal := filepath.Join(dir, ".wg-easy", "go-learned-"+name)
			move := moveRoamingSnapshot(t, journal)
			s.Hooks.PostDown = "true"
			if phase == "PreDown" {
				s.Hooks.PreDown = move
			}
			ticket, err := m.PrepareStart(name, "wireguard", true, true, nil, s)
			if err != nil {
				t.Fatal(err)
			}
			link, err := m.Activate(name, "wireguard", ticket)
			if err != nil {
				t.Fatal(err)
			}
			// The passive device has no live endpoint. A valid observation under
			// the former name must outrank the address cached at startup.
			if phase == "admission" {
				runCommand(t, "sh", "-c", move)
			}
			// A second peer's live observation forces a journal write even
			// if the silent peer's cached address appears unchanged.
			runCommand(t, "wg", "set", name, "peer", s.Clients[1].PublicKey, "endpoint", "192.0.2.10:51821")
			s.Hooks.PreDown, s.Hooks.PostDown = "", ""
			s.Network.IPv4CIDR = "198.51.100.0/24"
			s.ReplacementClients = []network.ClientSettings{s.Clients[0], s.Clients[1]}
			s.ReplacementClients[0].IPv4Address = "198.51.100.2"
			s.ReplacementClients[1].IPv4Address = "198.51.100.3"
			if _, err := m.PrepareStart(name, "wireguard", true, true, nil, s); !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), "198.51.100.99") {
				t.Fatalf("cached hint masked a newer observation: %v", err)
			}
			if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index || !got.Owned {
				t.Fatalf("lost the serving generation: %+v (%v)", got, err)
			}
			if m.Ready(t.Context(), name) != (phase == "admission") {
				t.Fatalf("unexpected readiness after rejection at %s", phase)
			}
			// A silent device cannot correct a stale cache. Maintenance and
			// shutdown must keep the observation that blocked the replacement.
			if err := m.MaintainRoutes(name); err != nil {
				t.Fatal(err)
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			m = testManager(t, dir)
			s.Clients, s.ReplacementClients = s.ReplacementClients, nil
			if err := m.CheckStart(name, "wireguard", nil, s); !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), "198.51.100.99") {
				t.Fatalf("cold retry lost the newer observation: %v", err)
			}
		})
	}
}

func TestActivationKeepsPostDownEndpoint(t *testing.T) {
	enterNetworkNamespace(t)
	const name, endpoint = "wg-late", "198.51.100.99"
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan")
	runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
	dir := t.TempDir()
	journal := filepath.Join(dir, ".wg-easy", "go-learned-"+name)
	m := testManager(t, dir)
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	key := s.Clients[0].PublicKey
	// A snapshot under a former name becomes eligible after teardown.
	s.Hooks.PostDown = moveRoamingSnapshot(t, journal)
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "wg", "set", name, "peer", key, "endpoint", "192.0.2.9:51821")
	s.Hooks.PostDown = ""
	s.Network.IPv4CIDR = "198.51.100.0/24"
	s.ReplacementClients = []network.ClientSettings{s.Clients[0]}
	s.ReplacementClients[0].IPv4Address = "198.51.100.2"
	ticket, err := m.PrepareStart(name, "wireguard", true, true, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	// The path checked at release can disappear during the SQLite reread.
	if err := os.Remove(journal); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "route", "del", endpoint+"/32", "dev", "wan")
	if _, err := m.Activate(name, "wireguard", ticket); !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), endpoint) {
		t.Fatalf("activation forgot the latest observation: %v", err)
	}
	if link, err := m.Status(name); err != nil || link != nil {
		t.Fatalf("failed activation left a tunnel: %+v (%v)", link, err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = testManager(t, dir)
	s.Clients, s.ReplacementClients = s.ReplacementClients, nil
	if err := m.CheckStart(name, "wireguard", nil, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("cold retry missed the failed path: %v", err)
	}
	s.Hooks.PostUp = "ip route add " + endpoint + "/32 dev wan"
	ticket, err = m.PrepareStart(name, "wireguard", false, true, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Activate(name, "wireguard", ticket); err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(runCommand(t, "wg", "show", name, "endpoints")); len(got) != 2 || got[0] != key || got[1] != "(none)" {
		t.Fatalf("expected a silent peer: %v", got)
	}
	if got := runCommand(t, "ip", "route", "get", endpoint, "ipproto", "udp", "sport", "51820", "dport", "51821"); !strings.Contains(got, "dev wan") {
		t.Fatalf("PostUp did not protect the endpoint: %s", got)
	}
}

func TestCleanShutdownChecksLearnedEndpointAgainstStagedPool(t *testing.T) {
	enterNetworkNamespace(t)
	const name, endpoint = "wg-staged", "198.51.100.99"
	dir := t.TempDir()
	m := testManager(t, dir)
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", endpoint+":51821")
	reopen := func() {
		t.Helper()
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		m = testManager(t, dir)
		if err := m.Recover(name, false); err != nil {
			t.Fatal(err)
		}
	}
	reopen()
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if endpoints := runCommand(t, "wg", "show", name, "endpoints"); !strings.HasSuffix(endpoints, "(none)") {
		t.Fatalf("assigned a routing hint to a passive peer: %s", endpoints)
	}
	// The application stages this change in SQLite. The running manager still
	// knows only the old pool, and the passive peer has not contacted it again.
	s.Network.IPv4CIDR = "198.51.100.0/24"
	s.Clients[0].IPv4Address = "198.51.100.2"
	reopen()
	if err := m.CheckStart(name, "wireguard", nil, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("cold preflight missed the remembered endpoint: %v", err)
	}
	if _, err := m.StartTunnel(name, "wireguard", s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("staged pool captured a passive endpoint after shutdown: %v", err)
	}
}

func TestCrashRecoveryChecksLearnedEndpointAgainstStagedPool(t *testing.T) {
	const name, endpoint = "wg-crash", "198.51.100.99"
	if dir := os.Getenv("WG_TEST_ENDPOINT_DIR"); dir != "" {
		s := testStartup(t)
		s.Clients = testClients(testKey(t))
		key := s.Clients[0].PublicKey
		s.Hooks.PreDown = "wg set %i peer " + key + " remove"
		m := network.NewManager(dir)
		if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
			t.Fatal(err)
		}
		runCommand(t, "wg", "set", name, "peer", key, "endpoint", endpoint+":51821")
		if os.Getenv("WG_TEST_SILENT_REPLACEMENT") == "true" {
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			m = network.NewManager(dir)
			if err := m.Recover(name, false); err != nil {
				t.Fatal(err)
			}
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			if got := runCommand(t, "wg", "show", name, "endpoints"); !strings.HasSuffix(got, "(none)") {
				t.Fatal(got)
			}
		}
		backend, err := netlink.LinkByName(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "backend"), []byte(backend.Type()), 0600); err != nil {
			t.Fatal(err)
		}
		// Exit without closing the manager, leaving the kernel generation intact.
		return
	}
	for _, silent := range []bool{false, true} {
		t.Run(fmt.Sprintf("silent=%t", silent), func(t *testing.T) {
			enterNetworkNamespace(t)
			dir := t.TempDir()
			child := exec.Command(os.Args[0], "-test.run=^TestCrashRecoveryChecksLearnedEndpointAgainstStagedPool$")
			child.Env = append(os.Environ(), "WG_TEST_ENDPOINT_DIR="+dir, fmt.Sprintf("WG_TEST_SILENT_REPLACEMENT=%t", silent))
			if out, err := child.CombinedOutput(); err != nil {
				t.Fatalf("start previous generation: %v: %s", err, out)
			}
			backend, err := os.ReadFile(filepath.Join(dir, "backend"))
			if err != nil {
				t.Fatal(err)
			}
			if string(backend) == "tuntap" {
				t.Skip("requires a surviving kernel WireGuard interface")
			}
			link, err := netlink.LinkByName(name)
			if err != nil || link.Type() != "wireguard" {
				t.Fatalf("surviving WireGuard link: %v, %v", link, err)
			}
			publicKey := runCommand(t, "wg", "show", name, "peers")
			m := testManager(t, dir)
			if err := m.Recover(name, false); err != nil {
				t.Fatal(err)
			}
			s := testStartup(t)
			s.Network.IPv4CIDR = "198.51.100.0/24"
			s.Clients = []network.ClientSettings{{ID: 1, PublicKey: publicKey, IPv4Address: "198.51.100.2", IPv6Address: "fd08::2"}}
			if _, err := m.StartTunnel(name, "wireguard", s); !errors.Is(err, network.ErrRouteConflict) {
				t.Fatalf("staged pool captured the learned endpoint after recovery: %v", err)
			}
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
				t.Fatalf("retry with an uplink route: %v", err)
			}
			if endpoints := runCommand(t, "wg", "show", name, "endpoints"); !strings.HasSuffix(endpoints, "(none)") {
				t.Fatalf("set a passive peer endpoint: %s", endpoints)
			}
		})
	}
}

func TestReplacementChecksLearnedEndpointAfterDownHook(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit=%t", explicit), func(t *testing.T) {
			enterNetworkNamespace(t)
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			runCommand(t, "ip", "route", "add", "default", "dev", "wan")
			dir := t.TempDir()
			m := testManager(t, dir)
			const name, endpoint, site = "wg-learned", "198.51.100.2", "198.51.100.0/24"
			s := testStartup(t)
			s.RoutingTable = "auto"
			key := testKey(t)
			s.Clients = testClients(key)
			s.Hooks.PostUp = "ip route add 198.51.100.2/32 dev wan"
			s.Hooks.PostDown = "ip route del 198.51.100.2/32 dev wan"
			serving, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			runCommand(t, "wg", "set", name, "peer", key.PublicKey().String(), "endpoint", endpoint+":51821")
			s.Hooks.PostUp, s.Hooks.PostDown = "", ""
			s.Clients[0].ServerAllowedIPs = []string{site, "::/0"}
			if explicit {
				_, err = m.PrepareRestart(name, nil, s)
			} else {
				err = replace(m, name, "wireguard", s)
			}
			if !errors.Is(err, network.ErrRouteConflict) {
				t.Fatalf("restart relied on a host route installed by PostUp: %v", err)
			}
			if live, err := m.Status(name); err != nil || live == nil || !live.Up || live.Index != serving.Index {
				t.Fatalf("preflight disturbed the serving link: %+v (%v)", live, err)
			}
			// A route installed independently can protect the restart. The
			// original down hook still deletes it, so startup must check again.
			runCommand(t, "ip", "route", "del", endpoint+"/32", "dev", "wan")
			runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan", "metric", "20")
			if explicit {
				// A different base64 padding spelling still identifies this peer.
				keyText := s.Clients[0].PublicKey
				const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
				last := strings.IndexByte(alphabet, keyText[len(keyText)-2])
				s.Clients[0].PublicKey = keyText[:len(keyText)-2] + string(alphabet[last+1]) + "="
				proposal, err := m.PrepareRestart(name, nil, s)
				if err != nil {
					t.Fatal(err)
				}
				if err := m.Recover(name, true); err != nil {
					t.Fatal(err)
				}
				// Fail the first startup after teardown, then retry in a new manager
				// without an IPC preflight result, as Node does on a cold retry.
				runCommand(t, "ip", "link", "add", name, "type", "dummy")
				if _, err := m.Activate(name, "wireguard", proposal.Ticket); !errors.Is(err, network.ErrLinkExists) {
					t.Fatalf("expected collision, got %v", err)
				}
				runCommand(t, "ip", "link", "del", name)
				if err := m.Close(); err != nil {
					t.Fatal(err)
				}
				m = testManager(t, dir)
				if err := m.Recover(name, false); err != nil {
					t.Fatal(err)
				}
				link, err := m.StartTunnel(name, "wireguard", s)
				if err != nil || !errors.Is(link.PendingRoutes, network.ErrRouteConflict) {
					t.Fatalf("replacement missed conflict: %+v, %v", link, err)
				}
			} else if err := replace(m, name, "wireguard", s); !errors.Is(err, network.ErrRouteConflict) {
				t.Fatalf("prepared replacement missed conflict: %v", err)
			}
			if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) {
				t.Fatalf("retry forgot endpoint: %v", err)
			}
			if got := runCommand(t, "ip", "route", "show", "exact", site); got != "" {
				t.Fatal("recursive site installed:", got)
			}
			if got := runCommand(t, "wg", "show", name, "endpoints"); !strings.HasSuffix(got, "(none)") {
				t.Fatal("passive peer was assigned an endpoint:", got)
			}
			// A prepared replacement can be abandoned while the old link is
			// still serving. Its next sync must restore the durable route hint.
			proposed := s
			proposed.Clients = []network.ClientSettings{}
			if _, err := m.PrepareRestart(name, nil, proposed); err != nil {
				t.Fatal(err)
			}
			if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) {
				t.Fatalf("missed conflict after an abandoned preflight: %v", err)
			}
			coldStart := func() *network.Status {
				t.Helper()
				if err := m.Close(); err != nil {
					t.Fatal(err)
				}
				m = testManager(t, dir)
				if err := m.Recover(name, false); err != nil {
					t.Fatal(err)
				}
				link, err := m.StartTunnel(name, "wireguard", s)
				if err != nil {
					t.Fatal(err)
				}
				return link
			}
			if link := coldStart(); !errors.Is(link.PendingRoutes, network.ErrRouteConflict) {
				t.Fatalf("second manager forgot the passive endpoint: %v", link.PendingRoutes)
			}
			if got := runCommand(t, "ip", "route", "show", "exact", site); got != "" {
				t.Fatal("cold start installed the recursive site:", got)
			}
			s.Clients[0].ServerAllowedIPs = []string{"::/0"}
			if err := m.ApplySettings(name, s); err != nil {
				t.Fatal(err)
			}
			if hints, err := os.ReadFile(filepath.Join(dir, ".wg-easy", "go-learned-"+name)); err != nil || !strings.Contains(string(hints), endpoint) {
				t.Fatalf("lost the passive endpoint after removing its site: %v", err)
			}
			s.Clients[0].ServerAllowedIPs = []string{site, "::/0"}
			if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) {
				t.Fatalf("serving generation forgot the peer when the site was added again: %v", err)
			}
			runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
			if err := m.ApplySettings(name, s); err != nil {
				t.Fatal(err)
			}
			if got := runCommand(t, "ip", "route", "show", "exact", site); !strings.Contains(got, "dev "+name) {
				t.Fatal("persistent WAN route did not permit site:", got)
			}
			runCommand(t, "ip", "route", "del", endpoint+"/32", "dev", "wan")
			runCommand(t, "wg", "set", name, "peer", key.PublicKey().String(), "endpoint", "198.51.100.3:51821")
			if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) {
				t.Fatalf("missed conflict after roaming within the site: %v", err)
			}
			if link := coldStart(); !errors.Is(link.PendingRoutes, network.ErrRouteConflict) || !strings.Contains(link.PendingRoutes.Error(), "198.51.100.3") {
				t.Fatalf("cold start lost the new conflicting endpoint: %v", link.PendingRoutes)
			}
			runCommand(t, "wg", "set", name, "peer", key.PublicKey().String(), "endpoint", "203.0.113.3:51821")
			if err := m.ApplySettings(name, s); err != nil {
				t.Fatal(err)
			}
			if link := coldStart(); link.PendingRoutes != nil {
				t.Fatalf("cold start retained the obsolete endpoint: %v", link.PendingRoutes)
			}
			if got := runCommand(t, "ip", "route", "show", "exact", site); !strings.Contains(got, "dev "+name) {
				t.Fatal("site missing after the peer roamed away:", got)
			}
		})
	}
}

func TestRouteConflictOrder(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	for i, endpoint := range []string{"192.0.2.4:51821", "[2001:db8::4]:51821", "192.0.2.9:51821"} {
		peer := network.ClientSettings{
			PublicKey:      (wgtypes.Key{byte(i + 1)}).String(),
			ID:             i + 1,
			IPv4Address:    fmt.Sprintf("10.8.0.%d", i+2),
			IPv6Address:    fmt.Sprintf("fd08::%d", i+2),
			ServerEndpoint: &endpoint,
		}
		s.Clients = append(s.Clients, peer)
	}
	const name = "wg-conflicts"
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	s.Clients[0].ServerAllowedIPs = []string{"192.0.2.0/26", "192.0.2.0/24", "192.0.2.0/25"}
	s.Clients[1].ServerAllowedIPs = []string{"2001:db8::/72", "2001:db8::/64"}
	want := []string{"192.0.2.0/24", "192.0.2.0/25", "192.0.2.0/26", "2001:db8::/64", "2001:db8::/72"}
	for range 2 {
		err := m.ApplySettings(name, s)
		if !errors.Is(err, network.ErrRouteConflict) {
			t.Fatalf("expected route conflicts: %v", err)
		}
		lines := strings.Split(err.Error(), "\n")
		if len(lines) != len(want) {
			t.Fatalf("got %d conflicts, want %d: %v", len(lines), len(want), err)
		}
		for i, prefix := range want {
			if !strings.Contains(lines[i], "install "+prefix+" ") || strings.Contains(lines[i], "endpoint 192.0.2.9") {
				t.Fatalf("unexpected conflict for %s: %s", prefix, lines[i])
			}
		}
	}
	for i := range s.Clients {
		s.Clients[i].ServerEndpoint = nil
	}
	// wgctrl accepts this base64 spelling with the same 32 key bytes.
	s.Clients[0].PublicKey = strings.TrimSuffix(s.Clients[0].PublicKey, "A=") + "B="
	err := m.Check(name, false, nil, s)
	if !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), "learned peer endpoint 192.0.2.4 and install a conflicting route for 192.0.2.0/24") {
		t.Fatalf("unexpected first learned endpoint conflict: %v", err)
	}
}

func TestAutomaticSiteWithEndpointPolicy(t *testing.T) {
	enterNetworkNamespace(t)
	const name, site, endpoint, table = "wg-policy", "198.51.100.0/24", "198.51.100.2", "1000"
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan", "table", table)
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "42", "ipproto", "udp", "sport", "51820", "dport", "51821", "table", table)
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	key := testKey(t)
	s.Clients = testClients(key, site)
	s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil || !errors.Is(link.PendingRoutes, network.ErrRouteConflict) {
		t.Fatalf("site must wait while the socket mark does not match: %+v, %v", link, err)
	}
	runCommand(t, "wg", "set", name, "fwmark", "42")
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	socketPath := func() string {
		return runCommand(t, "ip", "route", "get", endpoint, "mark", "42", "ipproto", "udp", "sport", "51820", "dport", "51821")
	}
	if got := socketPath(); !strings.Contains(got, "dev wan") || !strings.Contains(got, "table "+table) {
		t.Fatal("unexpected socket path with the site installed:", got)
	}
	if got := runCommand(t, "ip", "route", "get", "198.51.100.8"); !strings.Contains(got, "dev "+name) {
		t.Fatal("missing site route:", got)
	}

	// After learning the endpoint, restart must use its replacement mark.
	s.Clients[0].ServerEndpoint = nil
	if err := m.Check(name, false, nil, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("restart predicted the old socket mark: %v", err)
	}
	runCommand(t, "ip", "rule", "del", "pref", "100")
	runCommand(t, "ip", "rule", "add", "pref", "100", "ipproto", "udp", "sport", "51820", "dport", "51821", "table", table)
	if err := m.Check(name, false, nil, s); err != nil {
		t.Fatal("both generations can use the early uplink:", err)
	}
	nextPort := *s.Device
	nextPort.ListenPort++
	next := s
	next.Device = &nextPort
	if err := m.Check(name, false, nil, next); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("restart predicted the old socket port: %v", err)
	}

	// Without the site, the later table still supplies exactly the same WAN
	// route. Installing the site would now make the earlier main lookup win.
	runCommand(t, "ip", "rule", "add", "pref", "90", "lookup", "main", "suppress_prefixlength", "0")
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("site retained ahead of the endpoint policy: %v", err)
	}
	if got := socketPath(); !strings.Contains(got, "table "+table) {
		t.Fatal("earlier main lookup must fall through while site is deferred:", got)
	}
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("later-table lookup incorrectly authorized installing the site: %v", err)
	}
	if got := runCommand(t, "ip", "route", "show", "exact", site); got != "" {
		t.Fatal("expected site to remain pending:", got)
	}
}

func TestAutomaticSiteWithScopedEndpointPolicy(t *testing.T) {
	enterNetworkNamespace(t)
	const name, site, endpoint = "wg-scope", "fe80::100/120", "fe80::102"
	for _, wan := range []string{"wan1", "wan2"} {
		runCommand(t, "ip", "link", "add", wan, "type", "dummy")
		runCommand(t, "ip", "link", "set", wan, "addrgenmode", "none")
		runCommand(t, "ip", "link", "set", wan, "up")
		runCommand(t, "ip", "-6", "address", "add", "fe80::1/128", "dev", wan, "nodad")
	}
	runCommand(t, "ip", "-6", "route", "add", "fe80::/64", "dev", "wan1", "table", "1000")
	runCommand(t, "ip", "-6", "rule", "add", "pref", "100", "ipproto", "udp", "dport", "51821", "table", "1000")
	key := testKey(t)
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Clients = testClients(key, site)
	s.Clients[0].ServerEndpoint = new("[" + endpoint + "%wan1]:51821")
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil || link.PendingRoutes != nil {
		t.Fatalf("site with a matching scoped uplink: %+v, %v", link, err)
	}
	siteRoute := func() string {
		return runCommand(t, "ip", "-6", "route", "show", "table", "main", "exact", site, "dev", name)
	}
	if got := siteRoute(); !strings.Contains(got, site) {
		t.Fatal("missing scoped site route:", got)
	}
	if got := runCommand(t, "ip", "-6", "route", "get", endpoint, "oif", "wan1", "ipproto", "udp", "sport", "51820", "dport", "51821"); !strings.Contains(got, "dev wan1") || !strings.Contains(got, "table 1000") {
		t.Fatal("unexpected scoped endpoint route:", got)
	}
	// The control dump omits the local address remembered from the last
	// received packet. A source-specific throw can send that flow to main.
	runCommand(t, "ip", "-6", "route", "add", "throw", endpoint+"/128", "from", "fe80::1/128", "table", "1000")
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("source-specific throw could capture a learned reply: %v", err)
	}
	if got := siteRoute(); got != "" {
		t.Fatal("conflicting scoped site route remains:", got)
	}
	runCommand(t, "ip", "-6", "route", "del", "throw", endpoint+"/128", "from", "fe80::1/128", "table", "1000")
	s.Clients[0].ServerEndpoint = new("[" + endpoint + "%wan2]:51821")
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("policy route on a different scope authorized the site: %v", err)
	}
	runCommand(t, "ip", "-6", "rule", "del", "pref", "100")
	runCommand(t, "ip", "-6", "route", "add", endpoint+"/128", "dev", "wan1")
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("main-table host route on the wrong uplink authorized the site: %v", err)
	}
	runCommand(t, "ip", "-6", "route", "del", endpoint+"/128", "dev", "wan1")
	runCommand(t, "ip", "-6", "route", "add", "fe80::/64", "dev", "wan2")
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	err = m.ApplySettings(name, s)
	if control.Userspace {
		if !errors.Is(err, network.ErrRouteConflict) || siteRoute() != "" {
			t.Fatalf("userspace sender drops the zone and would be captured: %v", err)
		}
	} else {
		if err != nil || !strings.Contains(siteRoute(), site) {
			t.Fatalf("bound kernel socket has an independent main-table route: %v", err)
		}
		if got := runCommand(t, "ip", "-6", "route", "get", endpoint, "oif", "wan2", "ipproto", "udp", "sport", "51820", "dport", "51821"); !strings.Contains(got, "dev wan2") {
			t.Fatalf("scoped route after site installation: %s", got)
		}
	}
}
