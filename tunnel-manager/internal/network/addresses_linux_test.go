//go:build !simhost

package network_test

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"golang.org/x/sys/unix"
)

func TestEnsureInterfaceAddresses(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-addr"
	s := testStartup(t)
	s.Network.IPv4CIDR, s.Network.IPv6CIDR = "10.8.0.37/24", "fd00::42/64"
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			t.Skip("requires kernel WireGuard")
		}
		t.Fatal(err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	hook, err := netlink.ParseAddr("192.0.2.9/32 " + name + ":hook")
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.AddrAdd(link, hook); err != nil {
		t.Fatal(err)
	}
	gateways := []netip.Prefix{netip.MustParsePrefix(s.Network.IPv4CIDR), netip.MustParsePrefix(s.Network.IPv6CIDR)}
	ensure := func() {
		t.Helper()
		if err := m.EnsureAddresses(name, gateways); err != nil {
			t.Fatal(err)
		}
	}
	ensure()
	ensure()
	v4, err := netlink.ParseAddr(gateways[0].String())
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.AddrDel(link, v4); err != nil {
		t.Fatal(err)
	}
	ensure()
	if err := m.EnsureAddresses(name, []netip.Prefix{}); err != nil {
		t.Fatal(err)
	}
	if err := m.EnsureAddresses(name, []netip.Prefix{netip.MustParsePrefix("fd00::42/80")}); !errors.Is(err, unix.EEXIST) {
		t.Fatalf("conflicting IPv6 prefix: got %v, want EEXIST", err)
	}
	extra := netip.MustParsePrefix("198.51.100.7/32")
	if err := m.EnsureAddresses(name, []netip.Prefix{extra, {}}); err == nil {
		t.Fatal("accepted a malformed address list")
	}
	for _, otherDir := range []string{dir, t.TempDir()} {
		if err := network.NewManager(otherDir).EnsureAddresses(name, []netip.Prefix{extra}); err == nil {
			t.Fatal("a second manager was allowed to add a gateway")
		}
	}
	addresses, err := netlink.AddrList(link, netlink.FAMILY_ALL)
	if err != nil {
		t.Fatal(err)
	}
	found := make(map[string]string)
	for _, addr := range addresses {
		found[addr.IPNet.String()] = addr.Label
	}
	for _, gateway := range gateways {
		if _, ok := found[gateway.String()]; !ok {
			t.Errorf("missing gateway %s in %v", gateway, found)
		}
	}
	if found["192.0.2.9/32"] != hook.Label {
		t.Errorf("hook address changed: %v", found)
	}
	if _, ok := found[extra.String()]; ok {
		t.Errorf("rejected request added %s", extra)
	}
}

func TestRestartRejectsUnassignableGateway(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-gateway"
	s := testStartup(t)
	key := testKey(t)
	s.Clients = testClients(key)
	old, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	next := *s.Network
	s.Network = &next
	for _, tc := range []struct{ ipv4, ipv6, family string }{
		{"0.0.0.0/32", "fd08::/64", "IPv4"},
		{"10.8.0.0/24", "ff02::10/120", "IPv6"},
		{"10.8.0.0/24", "::/120", "IPv6"},
		{"10.8.0.0/24", "::1/128", "IPv6"},
	} {
		s.Network.IPv4CIDR, s.Network.IPv6CIDR = tc.ipv4, tc.ipv6
		if _, err := m.PrepareRestart(name, s); err == nil || !strings.Contains(err.Error(), tc.family+" gateway") {
			t.Errorf("restart preflight for %+v: %v", tc, err)
		}
		if current, err := m.Status(name); err != nil || current == nil || current.Index != old.Index || !m.Ready(t.Context(), name) {
			t.Fatalf("serving tunnel after rejected %+v: %+v, %v", tc, current, err)
		}
		if peers, err := m.PeerStats(t.Context(), name); err != nil || len(peers) != 1 || peers[0].PublicKey != key.PublicKey() {
			t.Fatalf("serving peers after rejected %+v: %+v, %v", tc, peers, err)
		}
	}
	s.DisableIPv6 = true
	s.Network.IPv4CIDR = "0.0.0.0/24" // The effective gateway is 0.0.0.1.
	if _, err := m.PrepareRestart(name, s); err != nil {
		t.Fatalf("IPv4-only restart with unused pool %s: %v", s.Network.IPv6CIDR, err)
	}
	s.DisableIPv6 = false
	for _, pool := range []string{"::2/120", "fe80::/64", "::ffff:127.0.0.1/128", "::ffff:e000:1/128"} {
		s.Network.IPv6CIDR = pool
		if _, err := m.PrepareRestart(name, s); err != nil {
			t.Errorf("restart preflight for assignable gateway %s: %v", pool, err)
		}
	}
}

func TestAutomaticMTUUsesScopedEndpointUplink(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "lan0", "type", "veth", "peer", "name", "lan1")
	runCommand(t, "ip", "link", "set", "lan0", "mtu", "1400", "up")
	runCommand(t, "ip", "link", "set", "lan1", "mtu", "1600", "up")
	for _, lan := range []string{"lan0", "lan1"} {
		runCommand(t, "ip", "-6", "addr", "add", "fe80::1/128", "dev", lan, "nodad")
	}
	runCommand(t, "ip", "-6", "route", "add", "fe80::2/128", "dev", "lan0", "metric", "10")
	runCommand(t, "ip", "-6", "route", "add", "fe80::2/128", "dev", "lan1", "metric", "20")
	for _, lan := range []string{"lan0", "lan1"} {
		runCommand(t, "ip", "-6", "addr", "add", "2001:db8:1::1/128", "dev", lan, "nodad")
	}
	runCommand(t, "ip", "-6", "route", "add", "2001:db8::2/128", "dev", "lan0", "metric", "10")
	runCommand(t, "ip", "-6", "route", "add", "2001:db8::2/128", "dev", "lan1", "metric", "20")
	key := testKey(t)
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Clients = testClients(key)
	lan, err := netlink.LinkByName("lan1")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ kind, zone string }{
		{"wireguard", "lan1"}, {"amneziawg", strconv.Itoa(lan.Attrs().Index)},
	} {
		s.Clients[0].ServerEndpoint = new("[2001:db8::2%" + tc.zone + "]:51820")
		link, err := m.StartTunnel("wg-mtu", tc.kind, s)
		if err != nil {
			t.Fatal(err)
		}
		control, err := m.WireGuardControl("wg-mtu")
		if err != nil {
			t.Fatal(err)
		}
		want := 1520 // Kernel WireGuard supplies the configured OIF.
		if control.Userspace {
			want = 1320 // UDP ignores the zone on global unicast.
		}
		if link.MTU != want {
			t.Fatalf("%s global endpoint with zone %s: got MTU %d, want %d", tc.kind, tc.zone, link.MTU, want)
		}
		s.Clients[0].ServerEndpoint = new("[fe80::2%" + tc.zone + "]:51820")
		err = m.ApplySettings("wg-mtu", s)
		if tc.kind == "amneziawg" && control.Userspace {
			if err == nil || !strings.Contains(err.Error(), "interface zone") {
				t.Fatalf("expected unsupported zone: %v", err)
			}
			peers, err := m.PeerStats(t.Context(), "wg-mtu")
			if err != nil || len(peers) != 1 || peers[0].Endpoint == nil || peers[0].Endpoint.Addr().WithZone("").String() != "2001:db8::2" {
				t.Fatalf("rejected endpoint disturbed serving peer: %v (%v)", peers, err)
			}
		} else if err != nil {
			t.Fatal(err)
		} else if link, err := m.Status("wg-mtu"); err != nil || link == nil || link.MTU != want {
			t.Fatalf("%s endpoint with zone %s: %+v (%v)", tc.kind, tc.zone, link, err)
		}
		if err := m.Stop("wg-mtu"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRestartChecksScopedEndpointInterface(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-scope"
	key := testKey(t)
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Clients = testClients(key)
	s.Clients[0].ServerEndpoint = new("[fe80::2%uplink]:51820")
	runCommand(t, "ip", "link", "add", "uplink", "type", "dummy")
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "link", "del", "uplink")
	if _, err := m.PrepareRestart(name, s); err == nil || !strings.Contains(err.Error(), "uplink") {
		t.Fatalf("restart preflight for a removed zone interface: %v", err)
	}
	if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index {
		t.Fatalf("serving tunnel after rejected preflight: %+v (%v)", got, err)
	}
	runCommand(t, "ip", "link", "add", "uplink", "type", "dummy")
	if _, err := m.PrepareRestart(name, s); err != nil {
		t.Fatalf("restart preflight after restoring zone interface: %v", err)
	}
	for _, zero := range []string{"0", "000"} {
		s.Clients[0].ServerEndpoint = new("[fe80::2%" + zero + "]:51820")
		if _, err := m.PrepareRestart(name, s); err != nil {
			t.Fatalf("restart preflight with zero scope %q: %v", zero, err)
		}
	}
	runCommand(t, "ip", "link", "set", "uplink", "up")
	runCommand(t, "ip", "-6", "addr", "add", "fe80::9/64", "dev", "uplink", "nodad")
	s.Network.IPv6CIDR = "fe80::/64"
	if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("pool preflight treated a zero scope as a bound uplink: %v", err)
	}
	s.Clients[0].ServerEndpoint = new("[fe80::2%uplink]:51820")
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.PrepareRestart(name, s)
	if control.Userspace {
		if !errors.Is(err, network.ErrRouteConflict) {
			t.Fatalf("equal-metric pool could capture the unbound userspace send: %v", err)
		}
		runCommand(t, "ip", "-6", "route", "add", "fe80::2/128", "dev", "uplink")
		_, err = m.PrepareRestart(name, s)
	}
	if err != nil {
		t.Fatalf("uplink protects the scoped transport: %v", err)
	}
	runCommand(t, "ip", "-6", "route", "flush", "dev", "uplink")
	if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("preflight accepted a scoped endpoint without an uplink route: %v", err)
	}
	s.Clients[0].ServerEndpoint = new("[fe80::2%" + name + "]:51820")
	if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("restart accepted a peer scoped to the departing tunnel: %v", err)
	}
}

func TestColdEndpointZonesMatchStartup(t *testing.T) {
	for _, kind := range []string{"wireguard", "amneziawg"} {
		t.Run(kind, func(t *testing.T) {
			enterNetworkNamespace(t)
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.MTU = 1400
			s.Clients = testClients(testKey(t))
			const name = "wg-cold-scope"
			if _, err := m.StartTunnel(name, kind, s); err != nil {
				t.Fatal(err)
			}
			control, err := m.WireGuardControl(name)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Stop(name); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name, endpoint string
				allowed        bool
			}{
				{name, "[fe80::2%absent]:51820", false},
				{name, "[2001:db8::2%absent]:51820", control.Userspace},
				{name, "[::ffff:192.0.2.1%absent]:51820", true},
				{name, "[fe80::2%000]:51820", true},
				{name, "[fe80::2%1]:51820", !control.Userspace || kind == "wireguard"},
				{name, "[fe80::2%" + name + "]:51820", !control.Userspace || kind == "wireguard"},
				{"999999", "[fe80::2%999999]:51820", false},
			} {
				s.Clients[0].ServerEndpoint = &tc.endpoint
				checkErr := m.CheckStart(tc.name, kind, s)
				_, startErr := m.StartTunnel(tc.name, kind, s)
				if (checkErr == nil) != tc.allowed || (startErr == nil) != tc.allowed {
					t.Errorf("%s on %s: cold check %v, start %v, expected allowed=%t", tc.endpoint, tc.name, checkErr, startErr, tc.allowed)
				}
				if startErr == nil {
					if err := m.Stop(tc.name); err != nil {
						t.Fatal(err)
					}
				}
			}
			s.Clients[0].ServerEndpoint = new("unavailable.invalid.:51820")
			if err := m.CheckStart(name, kind, s); err == nil || !strings.Contains(err.Error(), "resolve endpoint") {
				t.Fatalf("cold preflight without a DNS answer or PreUp: %v", err)
			}
			s.Hooks.PreUp = "true"
			if err := m.CheckStart(name, kind, s); err != nil {
				t.Fatalf("PreUp can supply DNS before configuring the peer: %v", err)
			}
			s.Clients[0].ServerEndpoint = nil
			t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", "/missing-vpn-driver")
			for _, preUp := range []string{"", "true"} {
				s.Hooks.PreUp = preUp
				err := m.CheckStart(name, kind, s)
				if control.Userspace && (err == nil || !strings.Contains(err.Error(), "missing-vpn-driver")) || !control.Userspace && err != nil {
					t.Fatalf("cold check for userspace=%t, PreUp=%q with missing executable: %v", control.Userspace, preUp, err)
				}
			}
			if control.Userspace {
				t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", "")
				prepared, err := m.PrepareStart(name, kind, s)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", "/bin/false")
				if _, err := prepared(); err == nil || !strings.Contains(err.Error(), "changed after restart preflight") {
					t.Fatalf("cold startup used an executable it had not checked: %v", err)
				}
				t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", "")
				if _, err := m.StartTunnel(name, kind, s); err != nil {
					t.Fatalf("cold retry with the restored executable: %v", err)
				}
				if err := m.Stop(name); err != nil {
					t.Fatal(err)
				}
				binary := filepath.Join(t.TempDir(), "broken-vpn")
				if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", binary)
				for _, preUp := range []string{"true", ""} {
					s.Hooks.PreUp = preUp
					if err := m.CheckStart(name, kind, s); err == nil {
						t.Fatalf("accepted a broken userspace driver with PreUp=%q", preUp)
					}
					if got, err := m.Status(name); err != nil || got != nil {
						t.Fatalf("driver probe left an interface: %+v (%v)", got, err)
					}
				}
			}
		})
	}
}

func TestRestartPreservesTunnelWhenPreDownRemovesEndpointZone(t *testing.T) {
	for _, numeric := range []bool{false, true} {
		t.Run("numeric="+strconv.FormatBool(numeric), func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-stage-zone"
			runCommand(t, "ip", "link", "add", "uplink", "type", "dummy")
			uplink, err := netlink.LinkByName("uplink")
			if err != nil {
				t.Fatal(err)
			}
			zone := "uplink"
			if numeric {
				zone = strconv.Itoa(uplink.Attrs().Index)
			}
			s := testStartup(t)
			s.MTU = 1400
			s.Clients = testClients(testKey(t))
			s.Hooks.PreDown = "ip link del uplink"
			if numeric {
				// Device configuration consumes the endpoint zone before
				// gateway assignment consumes the namespace IPv6 default.
				s.Hooks.PreDown += " && echo 1 > " + hookPath(t, "IPV6_CONF", writableIPv6Conf(t)) + "/default/disable_ipv6"
			}
			m := testManager(t, t.TempDir())
			original, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			s.Clients[0].ServerEndpoint = new("[fe80::2%" + zone + "]:51820")
			if _, err := m.RestartTunnel(name, "wireguard", s); !errors.Is(err, network.ErrRestartRejected) || !strings.Contains(err.Error(), "IPv6 zone") {
				t.Errorf("restart after removal of the replacement endpoint zone: %v", err)
			}
			link, err := m.Status(name)
			if err != nil || link == nil || link.Index != original.Index || !link.Up || m.Ready(t.Context(), name) {
				t.Fatalf("serving generation after rejection: %+v (%v)", link, err)
			}
			if got := runCommand(t, "wg", "show", name, "peers"); got != s.Clients[0].PublicKey {
				t.Fatal("serving peer was lost")
			}
			s.Clients[0].ServerEndpoint = nil
			s.Hooks.PreDown = ""
			if numeric {
				if _, err := m.PrepareRestart(name, s); err == nil || !strings.Contains(err.Error(), "disable_ipv6") {
					t.Fatalf("missing IPv6 default after correcting the endpoint: %v", err)
				}
				setNamespaceSysctl(t, "sys/net/ipv6/conf/default/disable_ipv6", "0")
			}
			if _, err := m.RestartTunnel(name, "wireguard", s); err != nil {
				t.Fatalf("corrected retry after completed PreDown: %v", err)
			}
		})
	}
}

func TestRestartChecksZoneAfterPostDown(t *testing.T) {
	for _, restore := range []bool{false, true} {
		t.Run("restore="+strconv.FormatBool(restore), func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-stage-zone"
			runCommand(t, "ip", "link", "add", "uplink", "type", "dummy")
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.MTU = 1400
			s.Clients = testClients(testKey(t))
			s.Clients[0].ServerEndpoint = new("[fe80::2%uplink]:51820")
			if restore {
				s.Hooks.PreUp = "ip link show uplink >/dev/null 2>&1 || ip link add uplink type dummy"
			}
			s.Hooks.PostDown = "ip link del uplink"
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			device := *s.Device
			device.ListenPort++
			s.Device = &device
			_, err := m.RestartTunnel(name, "wireguard", s)
			if !errors.Is(err, network.ErrRouteConflict) || (m.Outcome(name).Generation == network.Restored) != restore {
				t.Fatalf("recovery after PostDown removed the endpoint zone: %v", err)
			}
			if restore {
				if !m.Ready(t.Context(), name) || runCommand(t, "wg", "show", name, "listen-port") != "51820" ||
					runCommand(t, "wg", "show", name, "peers") != s.Clients[0].PublicKey {
					t.Fatal("previous port and peer were not restored")
				}
			} else if m.Ready(t.Context(), name) {
				t.Fatal("reported a serving generation without its required zone")
			}
		})
	}
}

func TestLiveKernelEndpointRejectsMissingGlobalZone(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-numeric-zone"
	s := testStartup(t)
	s.MTU = 1400
	s.Clients = testClients(testKey(t))
	const previous = "[2001:db8:55::5]:51820"
	s.Clients[0].ServerEndpoint = new(previous)
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	if control.Userspace {
		t.Skip("requires a kernel transport with a scoped global destination")
	}
	s.Clients[0].ServerEndpoint = new("[2001:db8:55::6%123456]:51820")
	if err := m.ApplySettings(name, s); err == nil || !strings.Contains(err.Error(), "123456") {
		t.Fatalf("applying a missing numeric interface: %v", err)
	}
	if peers, err := m.PeerStats(t.Context(), name); err != nil || len(peers) != 1 || peers[0].Endpoint == nil || peers[0].Endpoint.String() != previous {
		t.Fatalf("serving peer lost its previous endpoint: %+v (%v)", peers, err)
	}
}

func TestPoolProtectsPeerEndpoint(t *testing.T) {
	for _, tc := range []struct{ family, pool, ip, clientIP, hostBits string }{
		{"-4", "198.51.100.0/24", "198.51.100.99", "198.51.100.2", "/32"},
		{"-6", "2001:db8:5::/64", "2001:db8:5::99", "2001:db8:5::2", "/128"},
	} {
		t.Run(tc.family, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-pool"
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			runCommand(t, "ip", tc.family, "route", "add", "default", "dev", "wan")
			m := testManager(t, t.TempDir())
			key := testKey(t)
			s := testStartup(t)
			s.Clients = testClients(key)
			endpoint := netip.AddrPortFrom(netip.MustParseAddr(tc.ip), 51821).String()
			s.Clients[0].ServerEndpoint = &endpoint
			link, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			saved := *s.Network
			if tc.family == "-4" {
				saved.IPv4CIDR = tc.pool
				s.Clients[0].IPv4Address = tc.clientIP
			} else {
				saved.IPv6CIDR = tc.pool
				s.Clients[0].IPv6Address = tc.clientIP
			}
			s.Network = &saved
			checkConflict := func(err error) {
				t.Helper()
				if !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), tc.ip) || !strings.Contains(err.Error(), tc.pool) {
					t.Fatalf("expected pool/endpoint conflict: %v", err)
				}
			}
			_, err = m.PrepareRestart(name, s)
			checkConflict(err)
			s.Clients[0].ServerEndpoint = nil // The serving peer retains its learned endpoint.
			_, err = m.PrepareRestart(name, s)
			checkConflict(err)
			s.Clients[0].ServerEndpoint = &endpoint
			if tc.family == "-6" {
				for _, metric := range []string{"100", "256", "300"} {
					runCommand(t, "ip", "-6", "route", "add", tc.pool, "dev", "wan", "metric", metric)
					_, err := m.PrepareRestart(name, s)
					if metric == "100" {
						if err != nil {
							t.Fatalf("lower metric uplink for %s: %v", tc.pool, err)
						}
					} else {
						checkConflict(err)
					}
					runCommand(t, "ip", "-6", "route", "del", tc.pool, "dev", "wan", "metric", metric)
				}
			}
			if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index {
				t.Fatalf("restart preflight disturbed the running tunnel: %+v, %v", got, err)
			}
			runCommand(t, "ip", tc.family, "route", "add", tc.ip+tc.hostBits, "dev", "wan")
			if _, err := m.PrepareRestart(name, s); err != nil {
				t.Fatalf("more-specific uplink route: %v", err)
			}
			runCommand(t, "ip", tc.family, "route", "del", tc.ip+tc.hostBits, "dev", "wan")
			runCommand(t, "ip", tc.family, "route", "add", "default", "dev", "wan", "table", "100")
			rule := []string{tc.family, "rule", "add", "pref", "100", "ipproto", "udp", "sport", "51820", "dport", "51821", "table", "100"}
			runCommand(t, "ip", rule...)
			if _, err := m.PrepareRestart(name, s); err != nil {
				t.Fatalf("early policy-routed uplink: %v", err)
			}
			if err := m.Stop(name); err != nil {
				t.Fatal(err)
			}
			s.MTU = 1400 // Manual MTU also checks the socket path after startup.
			if err := m.CheckStart(name, "wireguard", s); err != nil {
				t.Fatalf("cold check with uplink policy: %v", err)
			}
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
				t.Fatalf("cold start with uplink policy: %v", err)
			}
			if got := runCommand(t, "ip", tc.family, "route", "get", tc.ip, "ipproto", "udp", "sport", "51820", "dport", "51821"); !strings.Contains(got, "dev wan") {
				t.Fatalf("outer transport should reach the uplink: %s", got)
			}
			if err := m.Stop(name); err != nil {
				t.Fatal(err)
			}
			runCommand(t, "ip", tc.family, "rule", "del", "pref", "100")
			checkConflict(m.CheckStart(name, "wireguard", s))
			_, err = m.StartTunnel(name, "wireguard", s)
			checkConflict(err)
			if got, err := m.Status(name); err != nil || got != nil {
				t.Fatalf("failed startup left an unusable tunnel: %+v (%v)", got, err)
			}
		})
	}
}

func TestRestartPoolWithHookManagedRule(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-rule"
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan", "table", "100")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.Clients[0].ServerEndpoint = new("198.51.100.99:51821")
	s.Hooks.PostUp = "ip rule add pref 100 ipproto udp dport 51821 table 100"
	s.Hooks.PostDown = "ip rule del pref 100 ipproto udp dport 51821 table 100"
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	saved := *s.Network
	saved.IPv4CIDR = "198.51.100.0/24"
	s.Network = &saved
	s.Hooks.PostUp, s.Hooks.PostDown = "", ""
	if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("restart relied on a rule that PostDown removes: %v", err)
	}
	if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index {
		t.Fatalf("rejected restart disturbed the serving link: %+v (%v)", got, err)
	}
	runCommand(t, "ip", "route", "add", "198.51.100.99/32", "dev", "wan")
	if _, err := m.PrepareRestart(name, s); err != nil {
		t.Fatalf("independent uplink route: %v", err)
	}
}

func TestPoolUsesTransportEndpointScope(t *testing.T) {
	for _, kind := range []string{"wireguard", "amneziawg"} {
		t.Run(kind, func(t *testing.T) {
			enterNetworkNamespace(t)
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			runCommand(t, "ip", "-6", "route", "add", "default", "dev", "wan")
			const name = "wg-pool-zone"
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.MTU = 1400
			s.RoutingTable = "off"
			s.Network.IPv6CIDR = "2001:db8:5::/64"
			s.Clients = testClients(testKey(t))
			s.Clients[0].IPv6Address = "2001:db8:5::2"
			if _, err := m.StartTunnel(name, kind, s); err != nil {
				t.Fatal(err)
			}
			link, err := netlink.LinkByName(name)
			if err != nil {
				t.Fatal(err)
			}
			_, userspace := link.(*netlink.Tuntap)
			s.Clients[0].ServerEndpoint = new("[2001:db8:5::99%wan]:51821")
			check := func(err error) {
				t.Helper()
				if userspace && !errors.Is(err, network.ErrRouteConflict) || !userspace && err != nil {
					t.Fatalf("global endpoint with uplink zone (userspace %t): %v", userspace, err)
				}
			}
			check(m.ApplySettings(name, s))
			_, err = m.PrepareRestart(name, s)
			check(err)
			if !userspace {
				// FIB_MATCH returns the whole ECMP route. A UDP lookup selects
				// one of its two gateways on the bound uplink.
				runCommand(t, "ip", "-6", "addr", "add", "2001:db8:11::1/64", "dev", "wan", "nodad")
				runCommand(t, "ip", "-6", "route", "add", "2001:db8:5::99/128",
					"nexthop", "via", "2001:db8:11::2", "dev", "wan",
					"nexthop", "via", "2001:db8:11::3", "dev", "wan")
				if _, err := m.PrepareRestart(name, s); err != nil {
					t.Fatalf("scoped endpoint on a multipath uplink: %v", err)
				}
			}
			if err := m.Stop(name); err != nil {
				t.Fatal(err)
			}
			_, err = m.StartTunnel(name, kind, s)
			check(err)
		})
	}
}

func TestPoolRequiresUplinkForSelectedSource(t *testing.T) {
	enterNetworkNamespace(t)
	const endpoint = "fd08::77"
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "-6", "addr", "add", "fd11::1/64", "dev", "wan", "nodad")
	runCommand(t, "ip", "-6", "route", "add", endpoint, "from", "::/1", "dev", "wan")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.Clients[0].ServerEndpoint = new("[" + endpoint + "]:51821")
	if err := m.CheckStart("wg-source", "wireguard", s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("conditional host route protected an overlapping pool: %v", err)
	}
	// Linux initially finds the WAN. A reply with that WAN address as
	// its source would instead follow the new connected pool route.
	runCommand(t, "ip", "link", "add", "pool", "type", "dummy")
	runCommand(t, "ip", "link", "set", "pool", "up")
	runCommand(t, "ip", "-6", "addr", "add", "fd08::1/64", "dev", "pool", "nodad")
	if got := runCommand(t, "ip", "-6", "route", "get", endpoint, "ipproto", "udp"); !strings.Contains(got, "dev wan") {
		t.Fatal("initial UDP lookup:", got)
	}
	if got := runCommand(t, "ip", "-6", "route", "get", endpoint, "from", "fd11::1", "ipproto", "udp"); !strings.Contains(got, "dev pool") {
		t.Fatal("selected-source UDP lookup:", got)
	}
}

func TestPoolWithVRFScopedEndpoint(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-pool-vrf"
	if err := netlink.LinkAdd(&netlink.Vrf{LinkAttrs: netlink.LinkAttrs{Name: "blue"}, Table: 1234}); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			t.Skip("requires kernel VRF support")
		}
		t.Fatal(err)
	}
	runCommand(t, "ip", "link", "set", "blue", "up")
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "master", "blue", "up")
	runCommand(t, "ip", "-6", "addr", "add", "2001:db8:11::1/64", "dev", "wan", "nodad")
	runCommand(t, "ip", "-6", "route", "add", "default", "vrf", "blue", "dev", "wan")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.MTU = 1400
	s.Clients = testClients(testKey(t))
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	if control.Userspace {
		t.Skip("requires a kernel transport that passes the VRF scope")
	}
	s.Network.IPv6CIDR = "2001:db8:5::/64"
	s.Clients[0].IPv6Address = "2001:db8:5::2"
	s.Clients[0].ServerEndpoint = new("[2001:db8:5::99%blue]:51821")
	if _, err := m.PrepareRestart(name, s); err != nil {
		t.Fatalf("VRF's enslaved uplink protects the endpoint: %v", err)
	}
	runCommand(t, "ip", "-6", "rule", "add", "pref", "900", "table", "main")
	if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("new pool would win before the VRF lookup: %v", err)
	}
	runCommand(t, "ip", "-6", "rule", "del", "pref", "900")
	s.Clients[0].ServerEndpoint = new("[2001:db8:5::1%blue]:51821")
	if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("new gateway would win in the local table: %v", err)
	}
	if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index {
		t.Fatalf("preflight disturbed the serving tunnel: %+v (%v)", got, err)
	}
	s.Clients[0].ServerEndpoint = new("[2001:db8:5::99%blue]:51821")
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatalf("start with the VRF uplink: %v", err)
	}
	if got := runCommand(t, "ip", "-6", "route", "get", "2001:db8:5::99", "oif", "blue", "ipproto", "udp", "sport", "51820", "dport", "51821"); !strings.Contains(got, "dev wan table 1234") {
		t.Fatalf("scoped socket path after pool installation: %s", got)
	}
}

func TestColdScopedEndpointWithPassiveHint(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-hint-zone"
	dir := t.TempDir()
	m := testManager(t, dir)
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	if control.Userspace {
		t.Skip("requires a kernel transport that supports interface zones")
	}
	runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", "192.0.2.9:51821")
	if err := m.MaintainRoutes(name); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = testManager(t, dir)
	s.Clients = append(s.Clients, network.ClientSettings{
		ID: 2, PublicKey: testKey(t).PublicKey().String(), IPv4Address: "10.8.0.3", IPv6Address: "fd08::3",
		ServerEndpoint: new("[fe80::2%" + name + "]:51821"),
	})
	if err := m.CheckStart(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatalf("the new interface is a valid zone: %v", err)
	}
	if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), "departing interface") {
		t.Fatalf("accepted a zone bound to the departing tunnel: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = testManager(t, dir)
	// A real conflict for the passive peer defers this pool until PostUp.
	// The scoped peer must also pass the second check on the new interface.
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	s.Hooks.PostUp = "ip route add 192.0.2.9/32 dev wan"
	s.Network.IPv4CIDR = "192.0.2.0/24"
	s.Clients[0].IPv4Address, s.Clients[1].IPv4Address = "192.0.2.2", "192.0.2.3"
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatalf("deferred pool: %v", err)
	}
}

func TestRestartPoolWithHookManagedHostRoute(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-host-route"
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "route", "add", "198.51.100.99/32", "dev", "wan", "metric", "10")
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.MTU = 1400
	s.Clients = testClients(testKey(t))
	endpoint := "198.51.100.99:51821"
	s.Clients[0].ServerEndpoint = &endpoint
	s.Hooks.PostUp = "ip route del 198.51.100.99/32 dev wan metric 10 && ip route add 198.51.100.99/32 dev wan metric 10"
	s.Hooks.PostDown = "ip route del 198.51.100.99/32 dev wan metric 10"
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	savedNetwork := *s.Network
	savedNetwork.IPv4CIDR = "198.51.100.0/24"
	s.Network = &savedNetwork
	s.Clients[0].IPv4Address = "198.51.100.2"
	s.Hooks.PostUp, s.Hooks.PostDown = "", ""
	for _, saved := range []*string{&endpoint, nil} {
		s.Clients[0].ServerEndpoint = saved
		if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
			t.Fatalf("replacement depended on the host route changed by PostUp: %v", err)
		}
	}
	if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index {
		t.Fatalf("preflight disturbed the serving link: %+v (%v)", got, err)
	}
	runCommand(t, "ip", "route", "add", "198.51.100.99/32", "dev", "wan", "metric", "20")
	_, err = m.PrepareRestart(name, s)
	if err != nil {
		t.Fatalf("independent backup host route: %v", err)
	}
	// A roam invalidates the earlier protection. A backup route at the new
	// address allows a fresh preparation to finish.
	const roamed = "198.51.100.87"
	runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", roamed+":51821")
	if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("teardown accepted an unprotected roam: %v", err)
	}
	if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index {
		t.Fatalf("roam disturbed the original tunnel: %+v (%v)", got, err)
	}
	runCommand(t, "ip", "route", "add", roamed+"/32", "dev", "wan")
	if _, err := m.RestartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "ip", "route", "get", roamed); !strings.Contains(got, "dev wan") {
		t.Fatal("replacement captured the endpoint:", got)
	}
	peers, err := m.PeerStats(t.Context(), name)
	if err != nil || len(peers) != 1 || peers[0].Endpoint != nil {
		t.Fatalf("passive routing hint became a configured endpoint: %+v (%v)", peers, err)
	}
	// Preflight must still use the last observed endpoint while the peer is silent.
	runCommand(t, "ip", "route", "del", roamed+"/32", "dev", "wan")
	if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("replacement forgot the last observed endpoint %s: %v", roamed, err)
	}
}

func TestRestartRejectsDuplicateReplacementAddress(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-dup-addr"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.Clients = append(s.Clients, network.ClientSettings{
		ID: 2, PublicKey: testKey(t).PublicKey().String(), IPv4Address: "10.8.0.3", IPv6Address: "fd08::3",
	})
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	grants := runCommand(t, "wg", "show", name, "allowed-ips")
	s.AddressChanges = []network.AddressChange{{ID: 1, IPv4Address: new("10.8.0.3")}}
	if _, err := m.RestartTunnel(name, "wireguard", s); !errors.Is(err, network.ErrInvalidReconcile) {
		t.Fatalf("replacement claimed another peer's address: %v", err)
	}
	if current, err := m.Status(name); err != nil || current == nil || current.Index != link.Index || !m.ServingReady(t.Context(), name) {
		t.Fatalf("invalid replacement disturbed the serving link: %+v (%v)", current, err)
	}
	if got := runCommand(t, "wg", "show", name, "allowed-ips"); got != grants {
		t.Fatalf("invalid replacement changed serving grants from %q to %q", grants, got)
	}
}

func TestRestartRejectsDuplicateServingKey(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-dup-key"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	// The single peer list also authorizes serving access. A duplicate key
	// makes those grants unverifiable on a device without packet guards.
	duplicate := s.Clients[0]
	duplicate.ID, duplicate.IPv4Address, duplicate.IPv6Address = 2, "10.8.0.3", "fd08::3"
	s.Clients = append(s.Clients, duplicate)
	if _, err := m.RestartTunnel(name, "wireguard", s); !errors.Is(err, network.ErrRebuildRequired) || !strings.Contains(err.Error(), "duplicate public key") {
		t.Fatalf("unverifiable serving grants did not require a rebuild: %v", err)
	}
	if current, err := m.Status(name); err != nil || current != nil || m.Ready(t.Context(), name) {
		t.Fatalf("unverifiable serving grants left the link active: %+v (%v)", current, err)
	}
}

func TestStagedPoolLosesUplinkDuringTeardown(t *testing.T) {
	for _, hook := range []string{"PreDown", "PostDown"} {
		t.Run(hook, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name, endpoint = "wg-pool-hook", "198.51.100.99"
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			runCommand(t, "ip", "route", "add", "default", "dev", "wan")
			runCommand(t, "ip", "route", "add", endpoint+"/32", "dev", "wan")
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			remove := "ip route del " + endpoint + "/32 dev wan"
			if hook == "PreDown" {
				s.Firewall.Enabled = new(true)
				s.Hooks.PreDown = remove
				s.Clients[0].ServerEndpoint = new(endpoint + ":51821")
			} else {
				s.Hooks.PostDown = remove
			}
			link, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			if hook == "PostDown" {
				runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", endpoint+":51821")
			}
			next := *s.Network
			next.IPv4CIDR = "198.51.100.0/24"
			s.Network = &next
			s.AddressChanges = []network.AddressChange{{ID: 1, IPv4Address: new("198.51.100.2")}}
			s.Hooks.PreDown, s.Hooks.PostDown = "", ""
			if _, err := m.RestartTunnel(name, "wireguard", s); (m.Outcome(name).Generation == network.Restored) != (hook == "PostDown") || !errors.Is(err, network.ErrRouteConflict) {
				t.Fatalf("restart after %s removed the uplink route: %v", hook, err)
			}
			if route := runCommand(t, "ip", "route", "get", "10.8.0.2"); !strings.Contains(route, "dev "+name) {
				t.Fatalf("lost serving client pool: %s", route)
			}
			if got, err := m.Status(name); err != nil || got == nil || !got.Up || (hook == "PreDown" && got.Index != link.Index) {
				t.Fatalf("serving tunnel: %+v (%v)", got, err)
			}
			if err := m.ApplySettings(name, s); err != nil {
				t.Fatal(err)
			}
			if m.Ready(t.Context(), name) != (hook == "PostDown") {
				t.Fatalf("unexpected readiness after %s and a successful peer save", hook)
			}
		})
	}
}

func TestLiveEndpointUsesRunningPool(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-live-pool"
	m := testManager(t, t.TempDir())
	key := testKey(t)
	s := testStartup(t)
	s.MTU = 1400
	s.Clients = testClients(key)
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	endpoint := "10.8.0.77:51821"
	s.Clients[0].ServerEndpoint = &endpoint
	s.Clients[0].ServerAllowedIPs = []string{"192.0.2.0/24"}
	saved := *s.Network
	saved.IPv4CIDR = "10.9.0.0/24"
	s.Network = &saved
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRouteConflict) {
		t.Fatalf("expected running pool conflict for live endpoint: %v", err)
	}
	if got := runCommand(t, "wg", "show", name, "endpoints"); strings.Contains(got, endpoint) {
		t.Fatalf("conflicting endpoint was applied: %s", got)
	}
	if got := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(got, "192.0.2.0/24") {
		t.Fatalf("conflicting endpoint prevented a peer access update: %s", got)
	}
	runCommand(t, "ip", "route", "add", "10.8.0.77/32", "dev", "wan")
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "wg", "show", name, "endpoints"); !strings.Contains(got, endpoint) {
		t.Fatalf("endpoint missing after adding uplink route: %s", got)
	}
}

// Containers can mount /proc/sys read-only. A private proc mount still
// exposes the sysctls of this test's isolated network namespace.
func setNamespaceSysctl(t *testing.T, knob, value string) {
	t.Helper()
	err := os.WriteFile(filepath.Join("/proc", knob), []byte(value), 0)
	if err == nil {
		return
	}
	if errors.Is(err, unix.EROFS) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
		dir := t.TempDir()
		if mountErr := unix.Mount("proc", dir, "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); mountErr != nil {
			t.Fatalf("write %s: %v; mount private proc: %v", knob, err, mountErr)
		}
		t.Cleanup(func() {
			if err := unix.Unmount(dir, 0); err != nil {
				t.Error(err)
			}
		})
		if writeErr := os.WriteFile(filepath.Join(dir, knob), []byte(value), 0); writeErr != nil {
			t.Fatalf("write %s: %v; write through private proc: %v", knob, err, writeErr)
		}
		return
	}
	t.Fatalf("write %s: %v", knob, err)
}

func TestPoolLocalRoutes(t *testing.T) {
	for _, tc := range []struct {
		pool, ip, forwarding string
		captured             bool
	}{
		{"198.51.100.0/24", "198.51.100.1", "", true},
		{"198.51.100.0/24", "198.51.100.255", "", true},
		{"198.51.100.0/24", "198.51.100.0", "", false},
		{"198.51.100.0/31", "198.51.100.0", "", false},
		{"198.51.100.0/32", "198.51.100.0", "", true},
		{"2001:db8:5::/64", "2001:db8:5::1", "0", true},
		{"2001:db8:5::/64", "2001:db8:5::", "0", false},
		{"2001:db8:5::/64", "2001:db8:5::", "1", true},
		{"2001:db8:5::/127", "2001:db8:5::", "1", false},
	} {
		t.Run(tc.pool+"/"+tc.ip+"/forward"+tc.forwarding, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-pool"
			key := testKey(t)
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.Clients = testClients(key)
			addr := netip.MustParseAddr(tc.ip)
			endpoint := netip.AddrPortFrom(addr, 51821).String()
			s.Clients[0].ServerEndpoint = &endpoint
			saved := *s.Network
			family := "-4"
			if addr.Is6() {
				family = "-6"
				setNamespaceSysctl(t, "sys/net/ipv6/conf/all/forwarding", tc.forwarding)
				saved.IPv6CIDR = tc.pool
			} else {
				saved.IPv4CIDR = tc.pool
			}
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			host := netip.PrefixFrom(addr, addr.BitLen()).String()
			runCommand(t, "ip", family, "route", "add", host, "dev", "wan")
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			if tc.pool == "198.51.100.0/24" && tc.ip == "198.51.100.0" {
				// Observe the kernel's behavior on the current /24 before
				// asking the manager to predict it for the replacement.
				tc.captured = strings.Contains(runCommand(t, "ip", "-4", "route", "show", "table", "local", "exact", "10.8.0.0/32", "dev", name), "broadcast")
				runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "broadcast", "+", "dev", "wan")
				runCommand(t, "ip", "addr", "add", "203.0.113.1/24", "broadcast", "192.0.2.0", "dev", "wan")
			}
			s.Network = &saved
			check := func(err error) {
				t.Helper()
				if !tc.captured && err == nil {
					return
				}
				if !tc.captured || !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), tc.ip) {
					t.Fatalf("expected local capture %t for %s: %v", tc.captured, tc.ip, err)
				}
			}
			_, err := m.PrepareRestart(name, s)
			check(err)
			if tc.forwarding == "0" && tc.ip == "2001:db8:5::" {
				s.Hooks.PreUp = "sysctl -w net.ipv6.conf.%i.forwarding=1"
				if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
					t.Fatalf("preflight ignored PreUp forwarding: %v", err)
				}
				s.Hooks.PreUp = ""
				s.Hooks.PostUp = "sysctl -w net.ipv6.conf.%i.forwarding=1"
				if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
					t.Fatalf("preflight ignored PostUp forwarding for a configured endpoint: %v", err)
				}
				s.Clients[0].ServerEndpoint = nil
				if _, err := m.PrepareRestart(name, s); !errors.Is(err, network.ErrRouteConflict) {
					t.Fatalf("preflight ignored PostUp forwarding for a learned endpoint: %v", err)
				}
				s.Clients[0].ServerEndpoint = &endpoint
				s.Hooks.PostUp = ""
			}
			if err := m.Stop(name); err != nil {
				t.Fatal(err)
			}
			start := m.StartTunnel
			switch tc.pool {
			case "198.51.100.0/24":
				s.Clients[0].IPv4Address = "198.51.100.2"
			case "2001:db8:5::/64":
				s.Clients[0].IPv6Address = "2001:db8:5::2"
			default:
				start = m.StartForPoolRouteTest
			}
			check(m.CheckStart(name, "wireguard", s))
			_, err = start(name, "wireguard", s)
			check(err)
			if !tc.captured {
				return
			}
			// A UDP rule that precedes the local table protects this peer.
			runCommand(t, "ip", family, "route", "add", host, "dev", "wan", "table", "100")
			runCommand(t, "ip", family, "rule", "add", "pref", "110", "table", "local")
			runCommand(t, "ip", family, "rule", "del", "pref", "0", "table", "local")
			runCommand(t, "ip", family, "rule", "add", "pref", "100", "ipproto", "udp", "sport", "51820", "dport", "51821", "table", "100")
			if _, err := start(name, "wireguard", s); err != nil {
				t.Fatalf("startup with policy before local: %v", err)
			}
			if _, err := m.PrepareRestart(name, s); err != nil {
				t.Fatalf("restart with policy before local: %v", err)
			}
		})
	}
}
