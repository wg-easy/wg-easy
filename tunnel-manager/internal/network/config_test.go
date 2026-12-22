package network

import (
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func testPrefixes(values []string) []netip.Prefix {
	prefixes := make([]netip.Prefix, len(values))
	for i, value := range values {
		prefixes[i] = netip.MustParsePrefix(value).Masked()
	}
	return prefixes
}

func TestClientSettings(t *testing.T) {
	clients := []ClientSettings{
		{
			ID: 8, Name: "Site", PublicKey: "key", IPv4Address: "10.8.0.2", IPv6Address: "fd08::2",
			AllowedIPs: []string{}, FirewallIPs: []string{"10.8.0.1:443/tcp"},
			ServerAllowedIPs: []string{"192.0.2.0/24", "2001:db8::/64"},
			PreSharedKey:     new("shared"), ServerEndpoint: new("site.example:1234"),
		},
		{IPv4Address: "10.8.0.3", IPv6Address: "fd08::3"},
	}
	for _, tc := range []struct {
		name        string
		disableIPv6 bool
		want        []string
	}{
		{"IPv4", true, []string{"10.8.0.2/32", "192.0.2.0/24"}},
		{"dual-stack", false, []string{"10.8.0.2/32", "fd08::2/128", "192.0.2.0/24", "2001:db8::/64"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := Settings{
				Network: &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd08::/64"},
				Device:  &vpn.DeviceSettings{}, DisableIPv6: tc.disableIPv6, Clients: clients,
				Firewall: &firewall.Config{Enabled: new(true)},
			}
			s, err := input.startConfig("wg0")
			if err != nil {
				t.Fatal(err)
			}
			want := vpn.Peer{
				ID: 8, PublicKey: "key", PreSharedKey: new("shared"),
				Endpoint: new("site.example:1234"), AllowedIPs: testPrefixes(tc.want),
			}
			if !reflect.DeepEqual(s.peers[0], want) {
				t.Errorf("unexpected WireGuard peer: %+v", s.peers[0])
			}
			wantFirewall := []firewall.Client{clients[0].Client, clients[1].Client}
			wantFirewall[0].SitePrefixes = want.AllowedIPs[2:]
			wantFirewall[1].SitePrefixes = []netip.Prefix{}
			if tc.disableIPv6 {
				wantFirewall[0].SitePrefixes = want.AllowedIPs[1:]
				for i := range wantFirewall {
					wantFirewall[i].IPv6Address = ""
				}
			}
			if got := s.Firewall.Clients; !reflect.DeepEqual(got, wantFirewall) {
				t.Errorf("unexpected firewall inputs: %+v", got)
			}
		})
	}
}

func TestVerifySiteWithoutAssignedHosts(t *testing.T) {
	key := wgtypes.Key{1}
	sites := testPrefixes([]string{"192.0.2.0/24", "198.51.100.0/24"})
	clients := []firewall.Client{{PublicKey: key.String(), SitePrefixes: sites}}
	verified, reduced := verifiedClients(clients, vpn.SourceOwners{sites[0]: key})
	if !reduced || len(verified) != 1 || !slices.Equal(verified[0].SitePrefixes, sites[:1]) {
		t.Fatalf("verified routed sources = %+v, reduced = %v", verified, reduced)
	}
}

func TestClientSourceOwnership(t *testing.T) {
	a := ClientSettings{
		ID: 1, PublicKey: (wgtypes.Key{1}).String(), IPv4Address: "10.8.0.2", IPv6Address: "fd08::2",
		ServerAllowedIPs: []string{"192.0.2.7/24", "10.8.0.0/24"},
	}
	b := ClientSettings{
		ID: 2, PublicKey: (wgtypes.Key{2}).String(), IPv4Address: "10.8.0.3", IPv6Address: "fd08::3",
		ServerAllowedIPs: []string{"10.8.0.2", "fd08:0::2/128", "192.0.2.0/24"},
	}
	for _, tc := range []struct {
		clients []ClientSettings
		sites   [][]string
	}{
		{[]ClientSettings{a, b}, [][]string{{"10.8.0.0/24"}, {"192.0.2.0/24"}}},
		{[]ClientSettings{b, a}, [][]string{nil, {"192.0.2.7/24", "10.8.0.0/24"}}},
	} {
		input := Settings{
			Network: &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd08::/64"},
			Device:  &vpn.DeviceSettings{}, Clients: tc.clients,
			Firewall: &firewall.Config{Enabled: new(true)},
		}
		s, err := input.startConfig("wg0")
		if err != nil {
			t.Fatal(err)
		}
		if err := vpn.ValidatePeers(s.peers); err != nil {
			t.Fatal(err)
		}
		for i, c := range tc.clients {
			if got := s.Firewall.Clients[i].SitePrefixes; !slices.Equal(got, testPrefixes(tc.sites[i])) {
				t.Errorf("client %d firewall sites = %v, want %v", c.ID, got, tc.sites[i])
			}
			wantIPs := append([]string{c.IPv4Address + "/32", c.IPv6Address + "/128"}, tc.sites[i]...)
			sections := strings.Split(s.publicConfig, "[Peer]\n")[1:]
			if !slices.ContainsFunc(sections, func(section string) bool {
				return strings.HasPrefix(section, "PublicKey = "+c.PublicKey+"\n") && strings.Contains(section, "\nAllowedIPs = "+strings.Join(wantIPs, ", ")+"\n")
			}) {
				t.Errorf("client %d exported prefixes differ from saved spellings: %s", c.ID, s.publicConfig)
			}
			if !slices.Equal(s.peers[i].AllowedIPs, testPrefixes(wantIPs)) {
				t.Errorf("client %d peer prefixes = %v, want %v", c.ID, s.peers[i].AllowedIPs, wantIPs)
			}
		}
	}
	b.IPv4Address = a.IPv4Address
	input := Settings{
		Network: &NetworkSettings{}, Device: &vpn.DeviceSettings{}, Clients: []ClientSettings{a, b},
		Firewall: &firewall.Config{Enabled: new(true)},
	}
	s, err := input.parseConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := vpn.ValidatePeers(s.peers); err == nil {
		t.Fatal("accepted duplicate client VPN addresses")
	}
}

func TestClientListRevocation(t *testing.T) {
	input := Settings{
		Network:  &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd08::/64"},
		Device:   &vpn.DeviceSettings{},
		Firewall: &firewall.Config{Enabled: new(true)},
	}
	if _, err := input.startConfig("wg0"); err == nil {
		t.Fatal("accepted a snapshot with no client list")
	}
	input.Clients = []ClientSettings{}
	s, err := input.startConfig("wg0")
	if err != nil {
		t.Fatal(err)
	}
	if s.peers == nil || len(s.peers) != 0 || len(s.Firewall.Clients) != 0 || strings.Contains(s.publicConfig, "[Peer]") {
		t.Fatal("an empty client array must produce an empty peer list, export and firewall")
	}
}

func TestInvalidClientAddressesReachPeerValidation(t *testing.T) {
	for _, tc := range []struct {
		name, ipv4, ipv6 string
		disableIPv6      bool
		sites            []string
	}{
		{"IPv6 in IPv4 field", "2001:db8::1", "fd08::2", false, nil},
		{"mapped IPv6 in IPv4 field", "::ffff:192.0.2.1", "", true, nil},
		{"IPv4 in IPv6 field", "10.8.0.2", "192.0.2.1", false, nil},
		{"scoped host", "10.8.0.2", "fe80::1%wg0", false, nil},
		{"site with a port", "10.8.0.2", "", true, []string{"192.0.2.1:80"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := ClientSettings{
				ID: 7, PublicKey: (wgtypes.Key{1}).String(), IPv4Address: tc.ipv4, IPv6Address: tc.ipv6,
				ServerAllowedIPs: tc.sites,
			}
			input := Settings{
				Network: &NetworkSettings{}, Device: &vpn.DeviceSettings{}, Clients: []ClientSettings{client},
				Firewall: &firewall.Config{Enabled: new(false)}, DisableIPv6: tc.disableIPv6,
			}
			s, err := input.parseConfig()
			if err != nil {
				t.Fatal(err)
			}
			err = vpn.ValidatePeers(s.peers)
			if peerErr, ok := errors.AsType[vpn.PeerConfigError](err); !ok || !strings.Contains(peerErr.Error(), "client 7") {
				t.Fatalf("expected an error for client 7, got %v", err)
			}
		})
	}
}

func TestServerConfig(t *testing.T) {
	input := Settings{
		Network:      &NetworkSettings{Uplink: "eth0", IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd00::f/64", UIPort: "8080"},
		Device:       &vpn.DeviceSettings{PrivateKey: "private", ListenPort: 51820},
		RoutingTable: "auto", MTU: 1420,
		Hooks: hooks.Commands{
			PreUp:    "echo {{ipv4Cidr}} {{ipv6Cidr}}\r\necho {{device}} {{table}}\recho {{unknown}}",
			PostUp:   "echo {{mtu}}",
			PreDown:  "stop",
			PostDown: "echo %i {{interface}} {{port}} {{uiPort}}",
		},
		Firewall: &firewall.Config{Enabled: new(false)},
		Clients: []ClientSettings{
			{
				ID: 7, Name: "Road\r\nwarrior", PublicKey: "first",
				IPv4Address: "10.8.0.2", IPv6Address: "fd00::2", ServerAllowedIPs: []string{"192.0.2.0/24"},
			},
			{
				ID: 4, Name: "Site", PublicKey: "second",
				IPv4Address: "10.8.0.3", IPv6Address: "fd00::3",
				PreSharedKey: new("shared"), ServerEndpoint: new("[2001:db8::1]:1234"),
			},
		},
	}
	s, err := input.startConfig("wg0")
	if err != nil {
		t.Fatal(err)
	}
	const want = `# Note: Do not edit this file directly.
# Your changes will be overwritten!

# Server
[Interface]
PrivateKey = private
Address = 10.8.0.1/24, fd00::f/64
ListenPort = 51820
MTU = 1420
Table = auto

PreUp = echo 10.8.0.0/24 fd00::/64 echo eth0 auto echo {{unknown}}
PostUp = echo 1420
PreDown = stop
PostDown = echo %i wg0 51820 8080

# Client: Road warrior (7)
[Peer]
PublicKey = first
PresharedKey = AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
AllowedIPs = 10.8.0.2/32, fd00::2/128, 192.0.2.0/24

# Client: Site (4)
[Peer]
PublicKey = second
PresharedKey = shared
AllowedIPs = 10.8.0.3/32, fd00::3/128
Endpoint = [2001:db8::1]:1234

`
	if got := s.publicConfig; got != want {
		t.Errorf("server file differs:\n%q\nwant:\n%q", got, want)
	}
	if got := s.Hooks.PreUp; got != "echo 10.8.0.0/24 fd00::/64\r\necho eth0 auto\recho {{unknown}}" {
		t.Errorf("expanded PreUp = %q", got)
	}
}

func TestExportKeepsMalformedValuesOnOneLine(t *testing.T) {
	const value = "first\r\nsecond"
	s := Settings{
		Network:      &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd08::/64"},
		Device:       &vpn.DeviceSettings{PrivateKey: value, Amnezia: &vpn.AmneziaSettings{I1: new(value)}},
		Firewall:     &firewall.Config{Enabled: new(false)},
		DisableIPv6:  true,
		RoutingTable: value,
		Clients: []ClientSettings{{
			IPv4Address: "10.8.0.2", ServerAllowedIPs: []string{value},
			PublicKey: value, PreSharedKey: new(value), ServerEndpoint: new(value),
		}},
	}
	config, err := s.startConfig("wg0")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(config.publicConfig, "\nAllowedIPs = 10.8.0.2/32, first second\n") {
		t.Error("multiline AllowedIPs was not exported as a single value")
	}
	for _, field := range []string{"PrivateKey", "Table", "I1", "PublicKey", "PresharedKey", "Endpoint"} {
		if !strings.Contains(config.publicConfig, "\n"+field+" = first second\n") {
			t.Errorf("multiline %s was not exported as a single value", field)
		}
	}
}

func TestSingleAddressGateway(t *testing.T) {
	for _, value := range []string{"192.0.2.7/32", "2001:db8::7/128", "255.255.255.255/32", "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff/128"} {
		pool := netip.MustParsePrefix(value)
		if got := gatewayCIDR(pool); got != pool {
			t.Errorf("gateway for %s = %s", pool, got)
		}
	}
}

func TestServerConfigDuringStagedEdit(t *testing.T) {
	running := configuredTunnel{
		network: &NetworkSettings{Uplink: "eth0", IPv4CIDR: "10.8.0.15/24", IPv6CIDR: "fd00::/64"},
		port:    51820,
	}
	saved := Settings{
		Network:      &NetworkSettings{Uplink: "eth1", IPv4CIDR: "10.9.0.0/24", IPv6CIDR: "fd09::/64", UIPort: "8080"},
		Device:       &vpn.DeviceSettings{ListenPort: 51830},
		RoutingTable: "off", DisableIPv6: true,
		Hooks:   hooks.Commands{PostUp: "{{device}} {{port}} {{ipv4Cidr}} {{ipv6Cidr}} {{uiPort}}"},
		Clients: []ClientSettings{}, Firewall: &firewall.Config{Enabled: new(true)},
	}
	inputs, err := saved.parseConfig()
	if err != nil {
		t.Fatal(err)
	}
	live, err := inputs.forGeneration("wg0", running)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := inputs.forGeneration("wg0", configuredTunnel{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                                     string
		settings                                 tunnelConfig
		gateway, subnet, runtimeHook, exportHook string
		port                                     uint16
	}{
		{"live", live, "10.9.0.1/24", "10.8.0.15/24", "eth0 51820 10.8.0.0/24 fd00::/64 8080", "eth1 51830 10.9.0.0/24 fd09::/64 8080", 51820},
		{"fresh", fresh, "10.9.0.1/24", "10.9.0.0/24", "eth1 51830 10.9.0.0/24 fd09::/64 8080", "eth1 51830 10.9.0.0/24 fd09::/64 8080", 51830},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.settings
			if s.Device.ListenPort != tc.port || s.Hooks.PostUp != tc.runtimeHook || s.Firewall.IPv4CIDR != tc.subnet {
				t.Fatalf("runtime listener %d, PostUp %q, firewall pool %q", s.Device.ListenPort, s.Hooks.PostUp, s.Firewall.IPv4CIDR)
			}
			header := s.publicConfig
			if !strings.Contains(header, "Address = "+tc.gateway+"\nListenPort = 51830\nTable = off\n") ||
				!strings.HasSuffix(header, "PostUp = "+tc.exportHook+"\nPreDown = \nPostDown = \n\n") {
				t.Fatalf("unexpected export: %q", header)
			}
		})
	}
}

func TestAmneziaServerConfigOrder(t *testing.T) {
	s := Settings{Device: &vpn.DeviceSettings{Amnezia: &vpn.AmneziaSettings{
		Jc: new(7), Jmin: new(20), Jmax: new(30), S1: new(128), S2: new(64), S3: new(0), S4: new(16),
		H1: new("0"), H2: new("5"), H3: new("6"), H4: new("400-410"),
		I1: new("<b 0x01>"), I2: new(""), I3: new("three"), I4: new("four"), I5: new("five"),
		HeaderProtectionKey: new("header-key"), ContentPaddingAddition: new("1-8"),
		RekeyAfterTime: new("10"), RekeyTimeout: new("4-8"), RejectAfterTime: new("20"),
		KeepaliveTimeout: new("5"), MaxHandshakeAttempts: new("9"), RandomTrailers: new(true), DisableCookies: new(false),
	}}, RoutingTable: "123"}
	const lines = `Table = 123
Jc = 7
Jmin = 20
Jmax = 30
S1 = 128
S2 = 64
S4 = 16
H1 = 0
H2 = 5
H3 = 6
H4 = 400-410
I1 = <b 0x01>
I3 = three
I4 = four
I5 = five
HeaderProtectionKey = header-key
ContentPaddingAddition = 1-8
RekeyAfterTime = 10
RekeyTimeout = 4-8
RejectAfterTime = 20
KeepaliveTimeout = 5
MaxHandshakeAttempts = 9
RandomTrailers = on
DisableCookies = off

PreUp =`
	config := tunnelConfig{Settings: s}
	if got := config.renderConfig(); !strings.Contains(got, lines) {
		t.Fatalf("AWG fields differ:\n%s", got)
	}
}

func TestMappedIPv6ServerConfig(t *testing.T) {
	for _, tc := range []struct{ pool, hook string }{
		{"::ffff:192.0.2.0/120", "::ffff:192.0.2.0/120"},
		{"::ffff:c000:200/120", "::ffff:c000:200/120"},
	} {
		input := Settings{
			Network:  &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: tc.pool},
			Device:   &vpn.DeviceSettings{},
			Clients:  []ClientSettings{},
			Firewall: &firewall.Config{Enabled: new(false)},
			Hooks:    hooks.Commands{PostUp: "{{ipv6Cidr}}"},
		}
		s, err := input.startConfig("wg0")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(s.publicConfig, "Address = 10.8.0.1/24, ::ffff:c000:201/120\n") || s.Hooks.PostUp != tc.hook {
			t.Fatalf("pool %s produced config:\n%s", tc.pool, s.publicConfig)
		}
	}
}

func TestRollbackKeepsPendingGatewayOutOfServingConfig(t *testing.T) {
	base := configuredTunnel{network: &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd00::/64"}, port: 51820}
	saved := Startup{AddressPlan: "proposed", Settings: Settings{
		Network: base.network, Device: &vpn.DeviceSettings{ListenPort: 51901},
		RoutingTable: "100", Firewall: &firewall.Config{Enabled: new(true)},
		Hooks:   hooks.Commands{PostUp: "echo {{table}} {{port}}"},
		Clients: []ClientSettings{{ID: 1, PublicKey: (wgtypes.Key{1}).String(), IPv4Address: "10.8.0.2", IPv6Address: "fd00::2", ServerAllowedIPs: []string{"0.0.0.0/0", "192.0.2.0/24"}}},
	}}
	s, err := saved.parseConfig()
	if err != nil {
		t.Fatal(err)
	}
	u, err := (&generation{base: base}).planUpdate("wg0", s)
	if err != nil {
		t.Fatal(err)
	}
	restored, plan, err := u.live.forServingStart("wg0", base, hooks.Environment{Table: "off"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.table != base.table || servingPlan(restored, plan).addressPlan != "" || restored.Hooks.PostUp != "echo off 51820" {
		t.Fatal("rollback used staged settings")
	}
	if slices.Contains(restored.peers[0].AllowedIPs, defaultIPv4) || slices.Contains(restored.Firewall.Clients[0].SitePrefixes, defaultIPv4) || strings.Contains(restored.startupConfig, "0.0.0.0/0") {
		t.Fatal("rollback activated the proposed default")
	}
	if !strings.Contains(restored.startupConfig, "192.0.2.0/24") || !strings.Contains(restored.publicConfig, "0.0.0.0/0") || !slices.Contains(s.peers[0].AllowedIPs, defaultIPv4) {
		t.Fatal("lost the live site or overwrote the saved gateway")
	}
}

func TestAccessPolicyExcludesEndpointAndPendingDefaults(t *testing.T) {
	endpoint := "vpn.example.org:51820"
	saved := Settings{
		Network:      &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd00::/64"},
		Device:       &vpn.DeviceSettings{ListenPort: 51820},
		RoutingTable: "auto", Firewall: &firewall.Config{Enabled: new(true)},
		Clients: []ClientSettings{{ID: 1, PublicKey: (wgtypes.Key{1}).String(), IPv4Address: "10.8.0.2", IPv6Address: "fd00::2", ServerEndpoint: &endpoint, ServerAllowedIPs: []string{"0.0.0.0/0", "192.0.2.0/24"}}},
	}
	parsed, err := saved.startConfig("wg0")
	if err != nil {
		t.Fatal(err)
	}
	access := new(generation).accessPolicy(parsed)
	if access.peers[0].Endpoint != nil || slices.Contains(access.peers[0].AllowedIPs, defaultIPv4) || slices.Contains(access.filter.Clients[0].SitePrefixes, defaultIPv4) {
		t.Fatal("access policy carried a staged change")
	}
	if !slices.Contains(access.peers[0].AllowedIPs, netip.MustParsePrefix("192.0.2.0/24")) || parsed.peers[0].Endpoint == nil || !slices.Contains(parsed.peers[0].AllowedIPs, defaultIPv4) {
		t.Fatal("access projection lost a live site or changed the saved proposal")
	}
}

// Peer and firewall grants must agree with the route plan even when the
// operator disables routing and adds another family in the same save.
func TestPendingDefaultGrants(t *testing.T) {
	for _, serving := range []string{"auto", "600", "off"} {
		for _, saved := range []string{"auto", "600", "off"} {
			for _, existing := range []bool{true, false} {
				name := serving + "-to-" + saved
				if !existing {
					name += "-empty"
				}
				t.Run(name, func(t *testing.T) {
					checkDefaultGrants(t, serving, saved, existing)
				})
			}
		}
	}
}

func checkDefaultGrants(t *testing.T, serving, saved string, existing bool) {
	t.Helper()
	input := Settings{
		Hooks:   hooks.Commands{PostDown: "true"},
		Network: &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd00::/64"},
		Device:  &vpn.DeviceSettings{ListenPort: 51820}, Firewall: &firewall.Config{Enabled: new(true)},
		RoutingTable: serving, Clients: []ClientSettings{{ID: 1, PublicKey: (wgtypes.Key{1}).String(), IPv4Address: "10.8.0.2", IPv6Address: "fd00::2", ServerAllowedIPs: []string{"0.0.0.0/0"}}},
	}
	if !existing {
		input.Clients[0].ServerAllowedIPs = nil
	}
	old, err := input.startConfig("wg0")
	if err != nil {
		t.Fatal(err)
	}
	routes, err := old.routePlan()
	if err != nil {
		t.Fatal(err)
	}
	g := generation{base: configuredTunnel{network: input.Network, port: 51820, table: routes.table, defaults: routes.defaults}}
	if serving == "off" && existing {
		g.base.operatorDefaults = vpn.SourceOwners{defaultIPv4: wgtypes.Key{1}}
	}
	input.RoutingTable = saved
	input.Clients[0].ServerAllowedIPs = []string{"0.0.0.0/0", "::/0"}
	proposed, err := input.parseConfig()
	if err != nil {
		t.Fatal(err)
	}
	u, err := g.planUpdate("wg0", proposed)
	if err != nil || u.routeErr != nil {
		t.Fatalf("save: %v / %v", err, u.routeErr)
	}
	access := g.accessPolicy(u.live)
	restored, plan, err := u.live.forServingStart("wg0", g.base, hooks.Environment{Table: serving})
	if err != nil || plan.table != routes.table {
		t.Fatalf("restore serving table: %v", err)
	}
	for family, prefix := range map[string]netip.Prefix{"IPv4": defaultIPv4, "IPv6": defaultIPv6} {
		granted := func(peers []vpn.Peer, filter *firewall.Config, want bool) bool {
			return slices.Contains(peers[0].AllowedIPs, prefix) == want &&
				slices.Contains(filter.Clients[0].SitePrefixes, prefix) == want
		}
		running := existing && prefix == defaultIPv4
		retained := running || serving == "off" && saved == "off"
		if !granted(access.peers, access.filter, retained) {
			t.Fatalf("unexpected %s default grant while serving %s and saving %s", family, serving, saved)
		}
		if !granted(restored.peers, restored.Firewall, retained) ||
			strings.Contains(restored.startupConfig, prefix.String()) != retained {
			t.Fatalf("restoration used the wrong %s default grant", family)
		}
		if !strings.Contains(restored.publicConfig, prefix.String()) || !strings.Contains(u.live.publicConfig, prefix.String()) {
			t.Fatalf("lost the %s default grant from the saved export", family)
		}
		// A full update may switch tables immediately if it has no
		// installed default routes to move.
		live := retained || saved == "off" && !existing
		if !granted(u.live.peers, u.live.Firewall, live) {
			t.Fatalf("unexpected %s default grant for full update", family)
		}
	}
}
