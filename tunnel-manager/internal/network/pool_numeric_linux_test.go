//go:build !simhost

package network_test

import (
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
)

func TestPoolEndpointWithNumericRoutingTable(t *testing.T) {
	const name, endpoint, site = "wg-pool-table", "10.8.0.77", "10.8.0.64/26"
	for _, tc := range []struct {
		name, proposed, existing, metric, selector string
		mainHost, wantConflict                     bool
	}{
		{"default displaces uplink", "0.0.0.0/0", "default", "100", "", false, true},
		{"table host protects default", "0.0.0.0/0", endpoint + "/32", "100", "", false, false},
		{"site displaces uplink", site, site, "100", "", false, true},
		{"equal metric uplink defers site", site, site, "1", "", false, false},
		{"empty early table gains default", "0.0.0.0/0", "", "", "", true, true},
		{"rule for another source", "0.0.0.0/0", "", "", "from 192.0.2.240", true, false},
		{"inverted rule for another source", "0.0.0.0/0", "", "", "not from 192.0.2.240", true, true},
		{"rule for unspecified initial source", "0.0.0.0/0", "", "", "from 0.0.0.0/1", true, true},
		{"inverted rule for unspecified initial source", "0.0.0.0/0", "", "", "not from 0.0.0.0/1", true, false},
		{"rule for uplink source before source selection", "0.0.0.0/0", "", "", "from 192.0.2.1", true, false},
		{"rule for another uid", "0.0.0.0/0", "", "", "uidrange 1200-1201", true, false},
		{"rule for socket uid", "0.0.0.0/0", "", "", "uidrange 0-0", true, true},
		{"inverted rule for socket uid", "0.0.0.0/0", "", "", "not uidrange 0-0", true, false},
		{"inverted rule for another uid", "0.0.0.0/0", "", "", "not uidrange 1200-1201", true, true},
		{"rule for another interface", "0.0.0.0/0", "", "", "iif wan", true, false},
		{"inverted rule for another interface", "0.0.0.0/0", "", "", "not iif wan", true, true},
		{"rule for locally generated traffic", "0.0.0.0/0", "", "", "iif lo", true, true},
		{"inverted rule for locally generated traffic", "0.0.0.0/0", "", "", "not iif lo", true, false},
		{"nonmatching TOS rule", "0.0.0.0/0", "", "", "tos 0x10", true, false},
		{"inverted nonmatching TOS rule", "0.0.0.0/0", "", "", "not tos 0x10", true, true},
		{"rule for another port", "0.0.0.0/0", "", "", "ipproto udp dport 9999", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
			selector := tc.selector
			if selector == "" {
				selector = "ipproto udp sport 51820 dport 51821"
			}
			args := append([]string{"rule", "add", "pref", "100", "table", "100"}, strings.Fields(selector)...)
			runCommand(t, "ip", args...)
			if tc.existing != "" {
				runCommand(t, "ip", "route", "add", tc.existing, "dev", "wan", "table", "100", "metric", tc.metric)
			}
			if tc.mainHost {
				runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
			}
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.MTU, s.RoutingTable = 1400, "100"
			s.Clients = testClients(testKey(t), tc.proposed)
			s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
			if err := m.CheckStart(name, "wireguard", nil, s); errors.Is(err, network.ErrRouteConflict) != tc.wantConflict || err != nil && !tc.wantConflict {
				t.Errorf("cold check: %v, want conflict %t", err, tc.wantConflict)
			}
			_, err := m.StartTunnel(name, "wireguard", s)
			if tc.wantConflict {
				if !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), endpoint) {
					t.Fatalf("start: %v, want pool endpoint conflict", err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if got := runCommand(t, "ip", "route", "get", endpoint, "ipproto", "udp", "sport", "51820", "dport", "51821"); !strings.Contains(got, "dev wan") {
				t.Fatalf("started socket route: %s", got)
			}
		})
	}
}

func TestNumericPoolSocketRouteSelectors(t *testing.T) {
	const name = "wg-pool-select"
	for _, tc := range []struct {
		name, endpoint, hostSelector, mainPrefix, earlierRule string
		conflict                                              bool
	}{
		{"nonmatching TOS", "10.8.0.77", "tos 0x10", "", "", true},
		{"nonmatching IPv6 source", "fd08::77", "from fd11::99/128", "", "", true},
		{"matching IPv6 source", "fd08::77", "from ::/1", "", "", false},
		{"suppressed main host", "10.8.0.77", "", "", "table main suppress_prefixlength 32", true},
		{"unsuppressed main host", "10.8.0.77", "", "", "table main suppress_prefixlength 31", false},
		{"suppressed main subnet", "10.8.0.77", "", "10.8.0.0/25", "table main suppress_prefixlength 25", true},
		{"jump to empty table", "10.8.0.77", "", "", "goto 100", true},
		{"jump to IPv6 table", "fd08::77", "", "", "goto 100", true},
		{"missing jump target falls through", "10.8.0.77", "", "", "goto 95", true},
		{"conditional jump to next rule", "fd08::77", "", "", "from fd11::99 goto 100", true},
		{"jump to main skips table", "10.8.0.77", "", "", "goto 32766", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			addr := netip.MustParseAddr(tc.endpoint)
			host := netip.PrefixFrom(addr, addr.BitLen()).String()
			family, subnet, site := "-4", "192.0.2.1/24", "0.0.0.0/0"
			if addr.Is6() {
				family, subnet, site = "-6", "fd11::1/64", "::/0"
			}
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			address := []string{family, "addr", "add", subnet, "dev", "wan"}
			if addr.Is6() {
				address = append(address, "nodad")
			}
			runCommand(t, "ip", address...)
			main := tc.mainPrefix
			if main == "" {
				main = host
			}
			runCommand(t, "ip", family, "route", "add", main, "dev", "wan")
			if tc.hostSelector != "" {
				args := append([]string{family, "route", "add", host}, strings.Fields(tc.hostSelector)...)
				runCommand(t, "ip", append(args, "dev", "wan", "table", "100")...)
			}
			runCommand(t, "ip", family, "rule", "add", "pref", "100", "table", "100")
			if tc.earlierRule != "" {
				args := append([]string{family, "rule", "add", "pref", "90"}, strings.Fields(tc.earlierRule)...)
				runCommand(t, "ip", args...)
			}
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.MTU, s.RoutingTable = 1400, "100"
			s.Clients = testClients(testKey(t), site)
			s.Clients[0].ServerEndpoint = new(netip.AddrPortFrom(addr, 51821).String())
			check := m.CheckStart(name, "wireguard", nil, s)
			_, start := m.StartTunnel(name, "wireguard", s)
			if tc.conflict {
				if !errors.Is(check, network.ErrRouteConflict) || !errors.Is(start, network.ErrRouteConflict) {
					t.Fatalf("check = %v, start = %v, expected both to reject captured peer", check, start)
				}
				return
			}
			if check != nil || start != nil {
				t.Fatalf("check = %v, start = %v", check, start)
			}
			if got := runCommand(t, "ip", family, "route", "get", tc.endpoint, "ipproto", "udp", "sport", "51820", "dport", "51821"); !strings.Contains(got, "dev wan") {
				t.Fatalf("started socket route: %s", got)
			}
		})
	}
}

func TestRestartPoolEndpointWithNumericRoutingTable(t *testing.T) {
	const name, endpoint = "wg-pool-table", "198.51.100.77"
	for _, tc := range []struct {
		name                       string
		suppress, second, conflict bool
	}{
		{"capture", false, false, true},
		{"suppressed default", true, false, false},
		{"unsuppressed second lookup", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
			runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
			args := []string{"rule", "add", "pref", "100", "table", "100"}
			if tc.suppress {
				args = append(args, "suppress_prefixlength", "0")
			}
			runCommand(t, "ip", args...)
			if tc.second {
				runCommand(t, "ip", "rule", "add", "pref", "101", "table", "100")
			}

			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.MTU, s.RoutingTable = 1400, "100"
			s.Clients = testClients(testKey(t), endpoint+"/32")
			s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
			// Outside every pool, a numeric table follows the operator's policy.
			if err := m.CheckStart(name, "wireguard", nil, s); err != nil {
				t.Fatal(err)
			}
			serving, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			route := func() string {
				return runCommand(t, "ip", "route", "get", endpoint, "ipproto", "udp", "sport", "51820", "dport", "51821")
			}
			if got := route(); !strings.Contains(got, "dev "+name) {
				t.Fatalf("expected serving peer host route: %s", got)
			}
			s.Network.IPv4CIDR = "198.51.100.0/24"
			s.ReplacementClients = testClients(testKey(t), "0.0.0.0/0")
			s.ReplacementClients[0].IPv4Address = "198.51.100.2"
			s.ReplacementClients[0].ServerEndpoint = new(endpoint + ":51821")
			if tc.conflict {
				if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrRouteConflict) {
					t.Fatalf("prepare with captured pool peer: %v", err)
				}
				if link, err := m.Status(name); err != nil || link == nil || link.Index != serving.Index || !m.Ready(t.Context(), name) {
					t.Fatalf("serving generation after rejection: %+v (%v)", link, err)
				}
				runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan", "table", "100", "metric", "100")
			}
			proposal, err := m.PrepareRestart(name, nil, s)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Recover(name, true); err != nil {
				t.Fatal(err)
			}
			s.Clients = s.ReplacementClients
			if _, err := m.Activate(name, "wireguard", proposal.Ticket); err != nil {
				t.Fatal(err)
			}
			if got := route(); !strings.Contains(got, "dev wan") {
				t.Fatalf("replacement socket route: %s", got)
			}
		})
	}
}

func TestPostDownSelectsReplacementNumericTable(t *testing.T) {
	enterNetworkNamespace(t)
	const name, endpoint = "wg-post-table", "198.51.100.77"
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
	runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.MTU = 1400
	s.Hooks.PostDown = "ip rule add pref 100 table 100"
	s.Clients = testClients(testKey(t))
	s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	s.Network.IPv4CIDR = "198.51.100.0/24"
	s.Hooks.PostDown, s.RoutingTable = "", "100"
	s.ReplacementClients = testClients(testKey(t), "0.0.0.0/0")
	s.ReplacementClients[0].IPv4Address = "198.51.100.2"
	s.ReplacementClients[0].ServerEndpoint = new(endpoint + ":51821")
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatal(err)
	}
	if err := m.Recover(name, true); !errors.Is(err, network.ErrRestartRejected) || !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("recheck after PostDown: %v", err)
	}
	if !m.Ready(t.Context(), name) || runCommand(t, "wg", "show", name, "peers") != s.Clients[0].PublicKey {
		t.Fatal("serving peer was not restored")
	}
}

// A host route in the early table protects the peer only when the replacement
// socket can still use it after the serving generation has been removed.
func TestNumericPoolUplinkSurvival(t *testing.T) {
	const name, endpoint = "wg-pool-table", "198.51.100.77"
	for _, tc := range []struct {
		mode    string
		capture bool
	}{
		{"inline", true}, {"compact", true}, {"surviving group", false},
		{"ignored linkdown", true}, {"accepted linkdown", false}, {"tcp goto", true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			enterNetworkNamespace(t)
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
			runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
			runCommand(t, "ip", "rule", "add", "pref", "100", "table", "100")
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.RoutingTable, s.MTU = "100", 1400
			s.Clients = testClients(testKey(t))
			s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
			serving, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.mode {
			case "inline":
				runCommand(t, "ip", "route", "add", endpoint+"/32", "table", "100", "nexthop", "dev", name, "nexthop", "dev", "wan")
			case "compact", "surviving group":
				setNamespaceSysctl(t, "sys/net/ipv4/nexthop_compat_mode", "0")
				runCommand(t, "ip", "nexthop", "add", "id", "1", "dev", name)
				id := "1"
				if !tc.capture {
					runCommand(t, "ip", "nexthop", "add", "id", "2", "dev", "wan")
					runCommand(t, "ip", "nexthop", "add", "id", "3", "group", "1/2")
					id = "3"
				}
				runCommand(t, "ip", "route", "add", endpoint+"/32", "table", "100", "nhid", id)
			case "ignored linkdown", "accepted linkdown":
				runCommand(t, "ip", "link", "add", "backup", "type", "veth", "peer", "name", "carrier")
				runCommand(t, "ip", "link", "set", "backup", "up")
				runCommand(t, "ip", "addr", "add", "203.0.113.1/24", "dev", "backup")
				ignore, device := "0", "backup"
				if tc.capture {
					ignore, device = "1", "wan"
				}
				setNamespaceSysctl(t, "sys/net/ipv4/conf/backup/ignore_routes_with_linkdown", ignore)
				runCommand(t, "ip", "route", "add", endpoint+"/32", "table", "100", "dev", "backup")
				if got := runCommand(t, "ip", "route", "get", endpoint, "ipproto", "udp", "sport", "51820", "dport", "51821"); !strings.Contains(got, "dev "+device) {
					t.Fatalf("unexpected initial carrier policy: %s", got)
				}
			case "tcp goto":
				runCommand(t, "ip", "rule", "add", "pref", "90", "ipproto", "tcp", "goto", "32766")
			}
			s.Network.IPv4CIDR = "198.51.100.0/24"
			s.ReplacementClients = testClients(testKey(t), "0.0.0.0/0")
			s.ReplacementClients[0].IPv4Address = "198.51.100.2"
			s.ReplacementClients[0].ServerEndpoint = new(endpoint + ":51821")
			_, err = m.PrepareRestart(name, nil, s)
			if tc.capture && (!errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), endpoint)) || !tc.capture && err != nil {
				t.Fatalf("proposed default captures endpoint=%t, got %v", tc.capture, err)
			}
			if link, err := m.Status(name); err != nil || link == nil || link.Index != serving.Index || !m.Ready(t.Context(), name) {
				t.Fatalf("serving generation after preflight: %+v (%v)", link, err)
			}
		})
	}
}
