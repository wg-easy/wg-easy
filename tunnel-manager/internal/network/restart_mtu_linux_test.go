//go:build !simhost

package network_test

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func TestRestartMTUWithReplacementPort(t *testing.T) {
	const name, endpoint = "wg-port-mtu", "198.51.100.77"
	for _, phase := range []string{"prepare", "PreDown", "PostDown", "PostDown with a serving MTU override", "PreUp"} {
		t.Run(phase, func(t *testing.T) {
			enterNetworkNamespace(t)
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
			runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
			runCommand(t, "ip", "rule", "add", "pref", "100", "table", "600", "ipproto", "udp", "sport", "51830")
			s := testStartup(t)
			s.DisableIPv6 = true
			s.Clients = testClients(testKey(t))
			s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
			narrow := "ip route replace " + endpoint + "/32 dev wan table 600 mtu 100"
			switch phase {
			case "prepare", "PreUp":
				runCommand(t, "bash", "-c", narrow)
			case "PreDown":
				s.Hooks.PreDown = narrow
			case "PostDown":
				s.Hooks.PostDown = narrow
			case "PostDown with a serving MTU override":
				s.MTU = 1400
				s.Hooks.PostDown = "ip route replace " + endpoint + "/32 dev wan mtu 100"
			}
			m := testManager(t, t.TempDir())
			serving, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			s.Device.ListenPort = 51830
			s.MTU = 0
			if phase == "PreUp" {
				s.Hooks.PreUp = "ip route replace " + endpoint + "/32 dev wan table 600 mtu 1500"
			}
			proposal, err := m.PrepareRestart(name, nil, s)
			if phase != "prepare" {
				if err != nil {
					t.Fatalf("prepare: %v", err)
				}
				err = m.Recover(name, true)
				if phase == "PreUp" {
					if err != nil {
						t.Fatal(err)
					}
					link, err := m.Activate(name, "wireguard", proposal.Ticket)
					if err != nil || link.MTU != 1440 {
						t.Fatalf("PreUp repaired the replacement path: got %+v (%v)", link, err)
					}
					return
				}
				if !errors.Is(err, network.ErrRestartRejected) {
					t.Errorf("restart after %s did not retain or restore the serving generation: %v", phase, err)
				}
			}
			if !errors.Is(err, network.ErrAutomaticMTU) {
				t.Errorf("restart accepted a path MTU of 100 at the new listen port: %v", err)
			}
			link, err := m.Status(name)
			if err != nil || link == nil || !link.Up || m.Ready(t.Context(), name) != (phase != "PreDown") || !strings.HasPrefix(phase, "PostDown") && link.Index != serving.Index || phase == "PostDown with a serving MTU override" && link.MTU != 1400 {
				t.Fatalf("serving generation after rejection: %+v (%v)", link, err)
			}
			if got := runCommand(t, "wg", "show", name, "listen-port"); got != "51820" || runCommand(t, "wg", "show", name, "peers") != s.Clients[0].PublicKey {
				t.Fatalf("previous listener and peer were not retained (port %s)", got)
			}
		})
	}
}

func TestRestartMTUWithNumericSite(t *testing.T) {
	const name, endpoint = "wg-numeric-mtu", "198.51.100.77"
	for _, kind := range []string{"wireguard", "amneziawg"} {
		for _, narrowDefault := range []bool{false, true} {
			stage := "narrow host"
			if narrowDefault {
				stage = "narrow default"
			}
			t.Run(kind+"/"+stage, func(t *testing.T) {
				enterNetworkNamespace(t)
				runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
				runCommand(t, "ip", "link", "set", "wan", "up")
				runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
				narrow := "100"
				if kind == "amneziawg" {
					narrow = "1340"
				}
				hostMTU, defaultMTU := narrow, "1500"
				if narrowDefault {
					hostMTU, defaultMTU = defaultMTU, hostMTU
				}
				runCommand(t, "ip", "route", "add", "default", "dev", "wan", "mtu", defaultMTU)
				runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan", "mtu", hostMTU)
				runCommand(t, "ip", "rule", "add", "pref", "100", "table", "600", "ipproto", "udp", "dport", "51821")
				m := testManager(t, t.TempDir())
				s := testStartup(t)
				s.DisableIPv6, s.MTU = kind == "wireguard", 1400
				if kind == "amneziawg" {
					s.Hooks.PreUp, s.Hooks.PostDown = ":", ":"
				}
				s.Clients = testClients(testKey(t))
				s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
				serving, err := m.StartTunnel(name, kind, s)
				if err != nil {
					t.Fatal(err)
				}
				wantMTU := 1440
				if kind == "amneziawg" {
					requireAmneziaS4(t, m, name)
					s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(16)}
					wantMTU -= 16
				}
				s.MTU, s.RoutingTable = 0, "600"
				s.Clients[0].ServerAllowedIPs = []string{"198.51.100.0/24"}
				proposal, err := m.PrepareRestart(name, nil, s)
				if narrowDefault {
					if !errors.Is(err, network.ErrAutomaticMTU) {
						t.Errorf("prepare accepted a captured socket with an unusable fallback: %v", err)
					}
					if link, err := m.Status(name); err != nil || link == nil || link.Index != serving.Index || !m.Ready(t.Context(), name) {
						t.Fatalf("serving generation after rejection: %+v (%v)", link, err)
					}
					if err := m.Stop(name); err != nil {
						t.Fatal(err)
					}
					if _, err := m.StartTunnel(name, kind, s); !errors.Is(err, network.ErrAutomaticMTU) {
						t.Fatalf("actual start with narrow fallback: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := m.Recover(name, true); err != nil {
					t.Fatal(err)
				}
				link, err := m.Activate(name, kind, proposal.Ticket)
				if err != nil || link.MTU != wantMTU {
					t.Fatalf("replacement with usable fallback: %+v (%v), want MTU %d", link, err, wantMTU)
				}
				if got := runCommand(t, "ip", "route", "get", endpoint, "ipproto", "udp", "sport", "51820", "dport", "51821"); !strings.Contains(got, "dev "+name) {
					t.Fatalf("expected the numeric site to capture the socket: %s", got)
				}
			})
		}
	}
}

func TestRestartMTUAfterPoolDeparts(t *testing.T) {
	const endpoint = "10.8.0.77"
	for _, tc := range []struct {
		name       string
		routes     []string
		rules      []string
		narrow     bool
		noUDPRoute bool
		localPeer  bool
	}{
		{name: "no surviving route"},
		{name: "departing local address hides narrow route", localPeer: true, narrow: true, routes: []string{
			"10.8.0.1/32 dev wan mtu 100",
		}},
		{name: "surviving subnet before narrow default", routes: []string{
			"default dev wan mtu 100",
			"10.8.0.0/16 dev wan metric 20 mtu 100",
			"10.8.0.0/16 dev wan metric 10 mtu 1500",
		}},
		{name: "preferred narrow subnet", narrow: true, routes: []string{
			"10.8.0.0/16 dev wan metric 10 mtu 100",
			"10.8.0.0/16 dev wan metric 20 mtu 1500",
		}},
		{name: "later table has narrow host", routes: []string{
			"10.8.0.0/16 dev wan mtu 1500",
			endpoint + "/32 dev wan mtu 100 table 600",
		}, rules: []string{"pref 40000 lookup 600"}},
		{name: "suppression exposes narrow table", narrow: true, routes: []string{
			"10.8.0.0/16 dev wan mtu 1500",
			endpoint + "/32 dev wan mtu 100 table 600",
		}, rules: []string{"pref 100 lookup main suppress_prefixlength 16", "pref 200 lookup 600"}},
		{name: "throw exposes narrow table", narrow: true, routes: []string{
			"10.8.0.0/16 dev wan mtu 1500",
			"throw 10.8.0.0/20",
			endpoint + "/32 dev wan mtu 100 table 600",
		}, rules: []string{"pref 40000 lookup 600"}},
		{name: "terminal route uses narrow default", narrow: true, noUDPRoute: true, routes: []string{
			"default dev wan mtu 100",
			"10.8.0.0/16 dev wan mtu 1500",
			"unreachable 10.8.0.0/20",
			endpoint + "/32 dev wan mtu 1500 table 600",
		}, rules: []string{"pref 40000 lookup 600"}},
		{name: "terminal route bypasses narrow second table", noUDPRoute: true, routes: []string{
			"default dev wan mtu 1500",
			"10.8.0.0/16 dev wan mtu 100",
			"blackhole 10.8.0.0/20",
			endpoint + "/32 dev wan mtu 100 table 600",
		}, rules: []string{"pref 40000 lookup 600"}},
		{name: "throw without another lookup uses narrow default", narrow: true, noUDPRoute: true, routes: []string{
			"default dev wan mtu 100",
			"throw 10.8.0.0/20",
		}},
		{name: "reply route cannot hide a narrow fallback", narrow: true, noUDPRoute: true, routes: []string{
			"default dev wan mtu 100",
			"throw 10.8.0.0/20",
			endpoint + "/32 dev wan mtu 1500 table 600",
		}, rules: []string{"pref 100 from 192.0.2.1 lookup 600"}},
		{name: "reply throw leaves initial route intact", routes: []string{
			"default dev wan mtu 100",
			"10.8.0.0/16 dev wan mtu 1500",
			"throw 10.8.0.0/20 table 600",
		}, rules: []string{"pref 100 from 192.0.2.1 goto 40000", "pref 40000 lookup 600"}},
		{name: "reply rejection leaves initial route intact", routes: []string{
			"default dev wan mtu 100",
			"10.8.0.0/16 dev wan mtu 1500",
		}, rules: []string{"pref 100 from 192.0.2.1 unreachable"}},
		{name: "terminal reply route leaves initial route intact", routes: []string{
			"default dev wan mtu 100",
			"10.8.0.0/16 dev wan mtu 1500",
			"unreachable 10.8.0.0/20 table 600",
		}, rules: []string{"pref 100 from 192.0.2.1 lookup 600 suppress_prefixlength 24"}},
		{name: "terminal rule uses narrow default", narrow: true, noUDPRoute: true, routes: []string{
			"default dev wan mtu 100",
			"10.8.0.0/16 dev wan mtu 1500",
		}, rules: []string{"pref 100 lookup main suppress_prefixlength 16", "pref 200 unreachable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-mtu-gone"
			peerAddress := endpoint
			if tc.localPeer {
				peerAddress = "10.8.0.1"
			}
			if len(tc.routes) > 0 {
				runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
				runCommand(t, "ip", "link", "set", "wan", "up")
				runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
				for _, route := range tc.routes {
					runCommand(t, "ip", append([]string{"route", "add"}, strings.Fields(route)...)...)
				}
				for _, rule := range tc.rules {
					runCommand(t, "ip", append([]string{"rule", "add"}, strings.Fields(rule)...)...)
				}
				got, err := exec.Command("ip", "route", "get", peerAddress, "ipproto", "udp", "sport", "51820", "dport", "51821").CombinedOutput()
				if (err != nil) != tc.noUDPRoute || err == nil && strings.Contains(string(got), "mtu 100") != tc.narrow {
					t.Fatalf("unexpected UDP route without the serving pool: %s (%v)", got, err)
				}
			}
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.DisableIPv6, s.MTU = true, 1400
			s.Clients = testClients(testKey(t))
			serving, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			s.MTU, s.Network.IPv4CIDR = 0, "10.9.0.0/24"
			s.ReplacementClients = testClients(testKey(t))
			s.ReplacementClients[0].IPv4Address = "10.9.0.2"
			s.ReplacementClients[0].ServerEndpoint = new(peerAddress + ":51821")
			proposal, err := m.PrepareRestart(name, nil, s)
			if tc.narrow {
				if !errors.Is(err, network.ErrAutomaticMTU) {
					t.Fatalf("prepare with a narrow surviving path: %v", err)
				}
				if got, err := m.Status(name); err != nil || got == nil || got.Index != serving.Index || !m.Ready(t.Context(), name) {
					t.Fatalf("serving generation after rejection: %+v (%v)", got, err)
				}
				if err := m.Stop(name); err != nil {
					t.Fatal(err)
				}
				s.Clients = s.ReplacementClients
				if _, err := m.StartTunnel(name, "wireguard", s); !errors.Is(err, network.ErrAutomaticMTU) {
					t.Fatalf("actual start with a narrow surviving path: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Recover(name, true); err != nil {
				t.Fatal(err)
			}
			s.Clients = s.ReplacementClients
			link, err := m.Activate(name, "wireguard", proposal.Ticket)
			if err != nil || link.MTU != 1440 {
				t.Fatalf("replacement after pool removal: got %+v (%v), want MTU 1440", link, err)
			}
		})
	}
}

func TestRestartRequiresUsablePostUpMTU(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
	const name, endpoint = "wg-post-mtu", "198.51.100.77"
	runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.DisableIPv6 = true
	s.Clients = testClients(testKey(t))
	s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	s.Network.IPv4CIDR = "10.91.0.0/24"
	s.ReplacementClients = []network.ClientSettings{s.Clients[0]}
	s.ReplacementClients[0].IPv4Address = "10.91.0.2"
	s.AddressPlan = strings.Repeat("a", 64)
	s.Hooks.PostUp = "ip route replace " + endpoint + "/32 dev wan mtu 100"
	ticket, err := m.PrepareStart(name, "wireguard", true, true, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	if link, err := m.Activate(name, "wireguard", ticket); !errors.Is(err, network.ErrAutomaticMTU) {
		t.Fatalf("activation with an unusable PostUp route: %+v (%v)", link, err)
	}
	if plan, err := m.StartedPlan(name); err != nil || plan != nil || m.Ready(t.Context(), name) {
		t.Fatalf("invalid MTU confirmed the new addresses: %+v (%v)", plan, err)
	}
	runCommand(t, "ip", "route", "replace", endpoint+"/32", "dev", "wan", "mtu", "1500")
	s.Clients, s.ReplacementClients = s.ReplacementClients, nil
	s.Hooks.PostUp = "ip route replace " + endpoint + "/32 dev wan mtu 1400"
	ticket, err = m.PrepareStart(name, "wireguard", false, true, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	link, err := m.Activate(name, "wireguard", ticket)
	if err != nil || link.MTU != 1340 || link.AddressPlan != s.AddressPlan || !m.Ready(t.Context(), name) {
		t.Fatalf("corrected path: %+v (%v)", link, err)
	}
}
