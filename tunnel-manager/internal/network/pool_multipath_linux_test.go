//go:build !simhost

package network_test

import (
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
)

func TestColdPoolWithMultipathUplinks(t *testing.T) {
	t.Run("scoped compact site", testScopedMultipathSite)
	t.Run("skipped carrier-down route", testSkippedEndpointRoute)
	for _, family := range []struct{ flag, endpoint, subnet1, subnet2, via1, via2 string }{
		{"-4", "10.8.0.77", "192.0.2.1/24", "198.51.100.1/24", "192.0.2.2", "198.51.100.2"},
		{"-6", "fd08::77", "fd11::1/64", "fd12::1/64", "fd11::2", "fd12::2"},
	} {
		for _, mode := range []string{"inline", "object", "compact"} {
			t.Run(family.flag+"/"+mode, func(t *testing.T) {
				enterNetworkNamespace(t)
				for device, subnet := range map[string]string{"wan1": family.subnet1, "wan2": family.subnet2} {
					runCommand(t, "ip", "link", "add", device, "type", "dummy")
					runCommand(t, "ip", "link", "set", device, "up")
					args := []string{family.flag, "addr", "add", subnet, "dev", device}
					if family.flag == "-6" {
						args = append(args, "nodad")
					}
					runCommand(t, "ip", args...)
				}
				addr := netip.MustParseAddr(family.endpoint)
				host := netip.PrefixFrom(addr, addr.BitLen()).String()
				if mode == "inline" {
					runCommand(t, "ip", family.flag, "route", "add", host, "nexthop", "via", family.via1, "dev", "wan1",
						"nexthop", "via", family.via2, "dev", "wan2")
				} else {
					compat := "1"
					if mode == "compact" {
						compat = "0"
					}
					setNamespaceSysctl(t, "sys/net/ipv4/nexthop_compat_mode", compat)
					runCommand(t, "ip", "nexthop", "add", "id", "1", "via", family.via1, "dev", "wan1")
					runCommand(t, "ip", "nexthop", "add", "id", "2", "via", family.via2, "dev", "wan2")
					runCommand(t, "ip", "nexthop", "add", "id", "3", "group", "1/2")
					runCommand(t, "ip", family.flag, "route", "add", host, "nhid", "3")
				}

				const name = "wg-pool-ecmp"
				m := testManager(t, t.TempDir())
				s := testStartup(t)
				s.MTU = 1400
				s.Clients = testClients(testKey(t))
				s.Clients[0].ServerEndpoint = new(netip.AddrPortFrom(addr, 51821).String())
				if err := m.CheckStart(name, "wireguard", nil, s); err != nil {
					t.Errorf("cold check with external nexthops: %v", err)
				}
				if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
					t.Fatal(err)
				}
				if got := runCommand(t, "ip", family.flag, "route", "get", family.endpoint, "ipproto", "udp", "sport", "51820", "dport", "51821"); !strings.Contains(got, "dev wan") {
					t.Fatalf("started socket route: %s", got)
				}
				if family.flag == "-4" && mode == "inline" {
					// Linux removes the entire IPv4 route when either link departs.
					runCommand(t, "ip", "route", "replace", host, "nexthop", "dev", name, "nexthop", "dev", "wan2")
					if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), family.endpoint) {
						t.Fatalf("restart with an ECMP route using the departing link: %v", err)
					}
				}
				runCommand(t, "ip", family.flag, "route", "del", host)
				if err := m.Stop(name); err != nil {
					t.Fatal(err)
				}
				if mode == "inline" {
					selector := []string{"tos", "0x10"}
					if family.flag == "-6" {
						selector = []string{"from", "fd11::a/128"}
					}
					args := append([]string{family.flag, "route", "add", host}, selector...)
					runCommand(t, "ip", append(args, "nexthop", "via", family.via1, "dev", "wan1",
						"nexthop", "via", family.via2, "dev", "wan2")...)
				}
				if err := m.CheckStart(name, "wireguard", nil, s); !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), family.endpoint) {
					t.Fatalf("cold check without an unconditional uplink route: %v", err)
				}
			})
		}
	}
}

func testSkippedEndpointRoute(t *testing.T) {
	enterNetworkNamespace(t)
	const name, endpoint, site = "wg-skipped", "198.51.100.77", "198.51.100.0/24"
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "add", "backup", "type", "veth", "peer", "name", "carrier")
	for _, dev := range []string{"wan", "backup"} {
		runCommand(t, "ip", "link", "set", dev, "up")
	}
	runCommand(t, "ip", "route", "add", endpoint, "dev", "backup", "metric", "10")
	runCommand(t, "ip", "route", "add", endpoint, "dev", "wan", "metric", "20")
	setNamespaceSysctl(t, "sys/net/ipv4/conf/backup/ignore_routes_with_linkdown", "1")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.MTU, s.RoutingTable = 1400, "auto"
	s.Clients = testClients(testKey(t), site)
	s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil || link.PendingRoutes != nil {
		t.Fatalf("site behind usable fallback route: %+v (%v)", link, err)
	}
	if got := runCommand(t, "ip", "route", "get", endpoint); !strings.Contains(got, "dev wan") {
		t.Fatal("expected live host route:", got)
	}
	setNamespaceSysctl(t, "sys/net/ipv4/conf/backup/ignore_routes_with_linkdown", "0")
	if err := m.MaintainRoutes(name); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("carrier-down winner protected endpoint: %v", err)
	}
	if got := runCommand(t, "ip", "route", "show", "exact", site); got != "" {
		t.Fatal("unsafe site still installed:", got)
	}
}

func TestRestartSiteWithSurvivingIPv6Nexthop(t *testing.T) {
	enterNetworkNamespace(t)
	const name, endpoint, site = "wg-site-ecmp", "2001:db8:5::99", "2001:db8:5::/64"
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "-6", "addr", "add", "fd11::1/64", "dev", "wan", "nodad")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.MTU, s.RoutingTable = 1400, "auto"
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", "["+endpoint+"]:51821")
	runCommand(t, "ip", "-6", "route", "add", endpoint, "nexthop", "via", "fd08::2", "dev", name, "nexthop", "via", "fd11::2", "dev", "wan")
	s.Clients[0].ServerAllowedIPs = []string{site}
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("mixed live route protected the endpoint: %v", err)
	}
	proposal, err := m.PrepareRestart(name, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Recover(name, true); err != nil {
		t.Fatal(err)
	}
	link, err := m.Activate(name, "wireguard", proposal.Ticket)
	if err != nil || link.PendingRoutes != nil {
		t.Fatalf("site behind surviving nexthop: %+v (%v)", link, err)
	}
	if got := runCommand(t, "ip", "-6", "route", "get", endpoint); !strings.Contains(got, "dev wan") {
		t.Fatal("endpoint did not use surviving nexthop:", got)
	}
}

func TestPostDownMultipathProtectsRememberedEndpoint(t *testing.T) {
	enterNetworkNamespace(t)
	const name, endpoint = "wg-post-ecmp", "198.51.100.77"
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
	runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
	dir := t.TempDir()
	m := testManager(t, dir)
	s := testStartup(t)
	s.MTU = 1400
	s.Clients = testClients(testKey(t))
	s.Hooks.PostDown = "ip route replace " + endpoint + "/32 nexthop via 192.0.2.2 dev wan nexthop via 192.0.2.3 dev wan"
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", endpoint+":51821")
	pools := *s.Network
	pools.IPv4CIDR = "198.51.100.0/24"
	s.Network = &pools
	s.ReplacementClients = []network.ClientSettings{s.Clients[0]}
	s.ReplacementClients[0].IPv4Address = "198.51.100.2"
	s.Hooks.PostDown = ""
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatal(err)
	}
	if err := m.Recover(name, true); err != nil {
		t.Fatalf("recheck after PostDown installed external nexthops: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = testManager(t, dir)
	s.Clients, s.ReplacementClients = s.ReplacementClients, nil
	if got := runCommand(t, "ip", "route", "show", "exact", endpoint+"/32"); !strings.Contains(got, "via 192.0.2.2") || !strings.Contains(got, "via 192.0.2.3") {
		t.Fatalf("PostDown did not install the multipath route: %s", got)
	}
	runCommand(t, "ip", "route", "del", endpoint+"/32")
	if err := m.CheckStart(name, "wireguard", nil, s); !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), endpoint) {
		t.Fatalf("cold check lost the remembered endpoint: %v", err)
	}
	runCommand(t, "ip", "route", "add", endpoint+"/32", "nexthop", "via", "192.0.2.2", "dev", "wan", "nexthop", "via", "192.0.2.3", "dev", "wan")
	if err := m.CheckStart(name, "wireguard", nil, s); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatalf("starting with the persisted passive endpoint and external nexthops: %v", err)
	}
	if got := runCommand(t, "ip", "route", "get", endpoint, "ipproto", "udp", "sport", "51820", "dport", "51821"); !strings.Contains(got, "dev wan") {
		t.Fatalf("remembered endpoint route: %s", got)
	}
}

func testScopedMultipathSite(t *testing.T) {
	enterNetworkNamespace(t)
	setNamespaceSysctl(t, "sys/net/ipv4/nexthop_compat_mode", "0")
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "-6", "addr", "add", "2001:db8:11::1/64", "dev", "wan", "nodad")
	runCommand(t, "ip", "nexthop", "add", "id", "1", "via", "2001:db8:11::2", "dev", "wan")
	runCommand(t, "ip", "nexthop", "add", "id", "2", "via", "2001:db8:11::3", "dev", "wan")
	runCommand(t, "ip", "nexthop", "add", "id", "3", "group", "1/2")
	const name, site = "wg-ecmp-scope", "2001:db8:5::/64"
	runCommand(t, "ip", "-6", "route", "add", "2001:db8:5::99/128", "nhid", "3")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.MTU, s.RoutingTable = 1400, "auto"
	s.Clients = testClients(testKey(t), site)
	s.Clients[0].ServerEndpoint = new("[2001:db8:5::99%wan]:51821")
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	if link.PendingRoutes != nil {
		t.Fatal(link.PendingRoutes)
	}
	if got := runCommand(t, "ip", "-6", "route", "show", "exact", site); !strings.Contains(got, "dev "+name) {
		t.Fatalf("missing site behind scoped ECMP route: %s", got)
	}
}
