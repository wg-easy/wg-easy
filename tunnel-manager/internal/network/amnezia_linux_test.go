//go:build !simhost

package network_test

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/Jipok/wgctrl-go"
	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func amneziaVersion(device *wgtypes.Device) wgtypes.AmneziaVersion {
	// At default timings wgctrl may not see the modern fields.
	if device.Type == wgtypes.Userspace {
		return max(device.AmneziaVersion, wgtypes.AWG30)
	}
	return device.AmneziaVersion
}

func requireAmneziaS4(t *testing.T, m *network.Manager, name string) {
	t.Helper()
	device, err := vpn.OpenDevice(t.Context(), m, name)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, device)
	if device.AmneziaVersion < wgtypes.AWG20 {
		t.Skip("S4 requires AmneziaWG 2.0")
	}
}

func deviceProbe(name string, s network.Startup) network.SaveProbe {
	return network.SaveProbe{Name: name, Device: &network.ProbeDevice{Amnezia: s.Device.Amnezia}}
}

func TestAmneziaCapabilityPreflight(t *testing.T) {
	enterNetworkNamespace(t)
	manager := testManager(t, t.TempDir())
	name := "wga" + rand.Text()[:10]
	s := testStartup(t)
	// Capability checks must leave the serving headers and padding intact.
	s.Device.Amnezia = amneziaTrafficSettings(wgtypes.AWG15, wgtypes.Key{})
	link, err := manager.StartTunnel(name, "amneziawg", s)
	if err != nil {
		t.Fatal(err)
	}
	client, err := wgctrl.New()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, client)
	before, err := client.Device(name)
	if err != nil {
		t.Fatal(err)
	}
	version := amneziaVersion(before)
	for _, tc := range []struct {
		settings vpn.AmneziaSettings
		minimum  wgtypes.AmneziaVersion
	}{
		{vpn.AmneziaSettings{RekeyTimeout: new("5-7")}, wgtypes.AWG30},
		{vpn.AmneziaSettings{RandomTrailers: new(true)}, wgtypes.AWG31},
	} {
		s.Device.Amnezia = &tc.settings
		saveErr := manager.Check(deviceProbe(name, s))
		_, restartErr := manager.PrepareRestart(name, nil, s)
		for _, err := range []error{saveErr, restartErr} {
			if version >= tc.minimum && err != nil || version < tc.minimum && !errors.Is(err, vpn.ErrAmneziaSettings) {
				t.Fatalf("backend %v, minimum %v: preflight returned %v", version, tc.minimum, err)
			}
		}
		if version < tc.minimum {
			if err := manager.ApplySettings(name, s); err == nil {
				t.Fatalf("backend %v applied settings requiring %v", version, tc.minimum)
			}
		}
		after, err := client.Device(name)
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("capability check changed the serving device: %v", err)
		}
		if current, err := manager.Status(name); err != nil || current == nil || current.Index != link.Index || !current.Up {
			t.Fatalf("capability check disrupted the serving generation: %+v (%v)", current, err)
		}
	}
}

func TestClearSavedAmneziaSettings(t *testing.T) {
	enterNetworkNamespace(t)
	manager := testManager(t, t.TempDir())
	name := "wga" + rand.Text()[:10]
	s := testStartup(t)
	link, err := manager.StartTunnel(name, "amneziawg", s)
	if err != nil {
		t.Fatal(err)
	}
	client, err := wgctrl.New()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, client)
	read := func() *wgtypes.Device {
		t.Helper()
		d, err := client.Device(name)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	fresh := read()
	s.Device.Amnezia = &vpn.AmneziaSettings{I3: new("<b 0x1>")}
	_, restartErr := manager.PrepareRestart(name, nil, s)
	for _, err := range []error{restartErr, manager.Check(deviceProbe(name, s))} {
		if err == nil || !strings.Contains(err.Error(), "I3") {
			t.Fatalf("preflight accepted invalid I3: %v", err)
		}
	}
	if current, err := manager.Status(name); err != nil || current == nil || current.Index != link.Index || !current.Up {
		t.Fatalf("rejected packet disrupted the running tunnel: %+v (%v)", current, err)
	}
	version := amneziaVersion(fresh)
	t.Logf("backend %v, AmneziaWG version %v", fresh.Type, version)
	key := wgtypes.Key{1}
	s.Device.Amnezia = amneziaTrafficSettings(version, key)
	if version >= wgtypes.AWG20 {
		s.Device.Amnezia.I2, s.Device.Amnezia.I3 = s.Device.Amnezia.I1, s.Device.Amnezia.I1
		s.Device.Amnezia.I4, s.Device.Amnezia.I5 = s.Device.Amnezia.I1, s.Device.Amnezia.I1
		for _, field := range []string{"I2", "I3", "I4", "I5"} {
			s.Device.Amnezia.PacketFormats[field] = s.Device.Amnezia.PacketFormats["I1"]
		}
	}
	if version >= wgtypes.AWG31 {
		s.Device.Amnezia.DisableCookies = new(true)
	}
	if version < wgtypes.AWG30 {
		s.Device.Amnezia.S4 = nil
		if err := manager.ApplySettings(name, s); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := replace(manager, name, vpn.AmneziaWG, s); err != nil {
			t.Fatal(err)
		}
		link, err = manager.Status(name)
		if err != nil || link == nil {
			t.Fatalf("missing active interface before clearing settings: %v", err)
		}
	}
	custom := read()
	if custom.H1 == fresh.H1 || custom.Jc == fresh.Jc || (version >= wgtypes.AWG30 && custom.HeaderProtectionKey == nil) {
		t.Fatal("custom AmneziaWG settings did not reach the interface")
	}
	// Legacy kernels can clear junk and padding without disturbing the
	// custom headers. Check those resets before testing a full clear.
	if fresh.Type == wgtypes.LinuxKernel && version < wgtypes.AWG30 {
		s.Device.Amnezia.Jc, s.Device.Amnezia.Jmin, s.Device.Amnezia.Jmax = nil, nil, nil
		s.Device.Amnezia.S1, s.Device.Amnezia.S2 = nil, nil
		s.Device.Amnezia.S3, s.Device.Amnezia.S4 = nil, nil
		if err := manager.ApplySettings(name, s); err != nil {
			t.Fatal(err)
		}
		partial := read()
		after, err := manager.Status(name)
		if err != nil || after == nil || after.Index != link.Index || partial.H1 != custom.H1 ||
			partial.Jc != 0 || partial.Jmin != 0 || partial.Jmax != 0 ||
			partial.S1 != 0 || partial.S2 != 0 || partial.S3 != 0 || partial.S4 != 0 {
			t.Fatalf("legacy kernel failed to clear junk and padding live: %v", err)
		}
	}
	s.Device.Amnezia = &vpn.AmneziaSettings{}
	s.Device.ListenPort++
	if err := manager.ApplySettings(name, s); errors.Is(err, network.ErrPendingTransport) {
		if o := manager.Outcome(name); o.RestartCause != network.Transport || !o.RestartRequired || o.SyncPending || o.Next != network.Maintain {
			t.Fatalf("staged transport reset: %+v", o)
		}
		if serving := read(); serving.ListenPort != fresh.ListenPort || serving.H1 != custom.H1 {
			t.Fatal("staged reset changed the serving transport")
		}
		s.Device.ListenPort--
		if err := replace(manager, name, "amneziawg", s); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	got := read()
	if got.ListenPort != fresh.ListenPort || got.H1 != fresh.H1 || got.H2 != fresh.H2 || got.H3 != fresh.H3 || got.H4 != fresh.H4 ||
		got.S1 != fresh.S1 || got.S2 != fresh.S2 || got.S3 != fresh.S3 || got.S4 != fresh.S4 ||
		got.Jc != fresh.Jc || got.Jmin != fresh.Jmin || got.Jmax != fresh.Jmax || got.I1 != fresh.I1 ||
		got.I2 != fresh.I2 || got.I3 != fresh.I3 || got.I4 != fresh.I4 || got.I5 != fresh.I5 ||
		got.RandomTrailers != fresh.RandomTrailers || got.DisableCookies != fresh.DisableCookies || got.HeaderProtectionKey != nil {
		t.Fatal("cleared packet settings differ from fresh device defaults")
	}
	for _, r := range []*wgtypes.UintRange{got.ContentPaddingAddition, got.RekeyTimeout, got.RekeyAfterTime,
		got.KeepaliveTimeout, got.RejectAfterTime, got.MaxHandshakeAttempts} {
		if r != nil && !r.IsZero() {
			t.Fatal("cleared timing range differs from the fresh device default")
		}
	}
	after, err := manager.Status(name)
	if err != nil || after == nil {
		t.Fatalf("missing active interface after clearing AmneziaWG settings: %v", err)
	}
	wantRestart := custom.S4 != 0 || (fresh.Type == wgtypes.LinuxKernel && version == wgtypes.AWG15)
	if (link.Index != after.Index) != wantRestart {
		t.Fatalf("device replaced = %v, want %v", link.Index != after.Index, wantRestart)
	}
}

func startPaddedAmnezia(t *testing.T, m *network.Manager, name string, s *network.Startup) *network.Status {
	t.Helper()
	s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(64)}
	link, err := m.StartTunnel(name, vpn.AmneziaWG, *s)
	if errors.Is(err, vpn.ErrAmneziaSettings) && strings.Contains(err.Error(), "S3 and S4 require") {
		t.Skip("S4 requires AmneziaWG 2.0")
	}
	if err != nil {
		t.Fatal(err)
	}
	return link
}

func TestAmneziaAutomaticMTU(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "mtu", "1500", "up")
	runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
	runCommand(t, "ip", "-6", "addr", "add", "2001:db8:1::1/64", "dev", "wan", "nodad")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan")
	m := testManager(t, t.TempDir())
	const name = "wg-amnezia-mtu"
	s := testStartup(t)
	key := testKey(t)
	s.Clients = testClients(key)
	s.Clients[0].ServerEndpoint = new("192.0.2.2:51820")
	startPaddedAmnezia(t, m, name, &s)
	check := func(want int) {
		t.Helper()
		if err := m.ApplySettings(name, s); err != nil {
			t.Fatal(err)
		}
		if link, err := m.Status(name); err != nil || link == nil || link.MTU != want {
			t.Fatalf("link = %+v (%v), want MTU %d", link, err, want)
		}
	}
	check(1376)
	secondKey := testKey(t)
	second := testClients(secondKey)[0]
	second.ID, second.IPv4Address, second.IPv6Address = 2, "10.8.0.3", "fd00::3"
	s.Clients = append(s.Clients, second)
	check(1356) // Incoming peer may use IPv6. Known IPv4 endpoint is unchanged.
	s.Clients[1].ServerEndpoint = s.Clients[0].ServerEndpoint
	check(1376) // Both peers now use the same known IPv4 path.
	s.Device.Amnezia.S4 = new(160)
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrPendingTransport) {
		t.Fatalf("expected staged padding: %v", err)
	}
	if err := replace(m, name, vpn.AmneziaWG, s); err != nil {
		t.Fatal(err)
	}
	check(1280)
	// Check a passive peer on restart (its learned IPv4 address will be lost),
	// a peer without an underlay route, and a known IPv6 path on the same WAN.
	s.Clients[1].ServerEndpoint = nil
	if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), "below the IPv6 minimum of 1280") {
		t.Fatalf("restart with an unknown path: %v", err)
	}
	for _, endpoint := range []string{"[2001:db8:2::2]:51820", "[2001:db8:1::2]:51820"} {
		s.Clients[1].ServerEndpoint = new(endpoint)
		if err := m.ApplySettings(name, s); err == nil || !strings.Contains(err.Error(), "below the IPv6 minimum of 1280") {
			t.Fatalf("expected IPv6 MTU constraint for %s: %v", endpoint, err)
		}
	}
	s.Device.Amnezia.S4 = nil
	if err := replace(m, name, vpn.AmneziaWG, s); err != nil {
		t.Fatal(err)
	}
	check(1420)
}

func TestColdAmneziaMTUMatchesStartup(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "set", "lo", "up")
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "up")
	runCommand(t, "ip", "addr", "add", "192.0.2.1/32", "dev", "wan")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan", "mtu", "1390")
	runCommand(t, "ip", "route", "add", "192.0.2.2/32", "dev", "wan")
	m := testManager(t, t.TempDir())
	const name = "wg-cold-mtu"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatal(err)
	}
	requireAmneziaS4(t, m, name)
	runCommand(t, "awg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", "192.0.2.2:51821")
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(64)}
	check := func(label string, wantMTU int) {
		t.Helper()
		checkErr := m.CheckStart(name, "amneziawg", nil, s)
		link, err := m.StartTunnel(name, "amneziawg", s)
		if wantMTU == 0 {
			if !errors.Is(checkErr, network.ErrAutomaticMTU) || !errors.Is(err, network.ErrAutomaticMTU) {
				t.Errorf("%s: check = %v, start = %v, want automatic MTU error", label, checkErr, err)
			}
		} else if checkErr != nil || err != nil || link.MTU != wantMTU {
			t.Errorf("%s: check = %v, start = %+v (%v), want MTU %d", label, checkErr, link, err, wantMTU)
		}
		if err == nil {
			if err := m.Stop(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	check("passive peer with a remembered wide path", 0)
	s.Hooks.PostUp = "ip route replace default dev wan mtu 1500"
	check("PostUp runs after initial MTU", 0)
	s.Hooks.PreUp, s.Hooks.PostUp = s.Hooks.PostUp, ""
	check("PreUp widens the default", 1356)
	s.Hooks.PreUp = ""
	runCommand(t, "ip", "route", "replace", "default", "dev", "wan", "mtu", "1390")
	s.Clients[0].ServerEndpoint = new("192.0.2.2:51821")
	check("wide host route", 1376)
	s.Clients[0].ServerEndpoint = new("localhost:51821")
	// Local delivery uses loopback. DNS must not imply a roaming peer.
	if err := m.CheckStart(name, "amneziawg", nil, s); err != nil {
		t.Fatalf("DNS peer was constrained by the narrow default: %v", err)
	}
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	s.Clients[0].ServerEndpoint = new("198.51.100.2:51821")
	s.RoutingTable = "auto"
	s.Clients[0].ServerAllowedIPs = []string{"::/0"}
	runCommand(t, "ip", "route", "add", "198.51.100.2/32", "dev", "wan", "table", "600")
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "0/0xffffffff", "table", "600")
	check("gateway mark selects narrow path", 0)
	runCommand(t, "ip", "route", "replace", "default", "dev", "wan", "mtu", "1500")
	runCommand(t, "ip", "route", "replace", "198.51.100.2/32", "dev", "wan", "table", "600", "mtu", "1390")
	check("initial unmarked path is narrow", 1376)
	s.RoutingTable = "600"
	s.Clients[0].ServerAllowedIPs = []string{"198.51.100.0/24"}
	runCommand(t, "ip", "route", "del", "198.51.100.2/32", "table", "600")
	runCommand(t, "ip", "route", "add", "198.51.100.2/32", "dev", "wan", "mtu", "1390")
	check("numeric site changes the initial lookup to the tunnel", 1376)
	s.RoutingTable = "off"
	s.Clients[0].ServerAllowedIPs = nil
	s.Network.IPv4CIDR, s.Clients[0].IPv4Address = "198.51.100.0/24", "198.51.100.2"
	s.Clients[0].ServerEndpoint = new("198.51.100.8:51821")
	runCommand(t, "ip", "route", "add", "198.51.100.8/32", "dev", "wan", "mtu", "1390")
	check("narrow host route protects a pool endpoint", 0)
	runCommand(t, "ip", "route", "del", "198.51.100.8/32")
	runCommand(t, "ip", "route", "add", "198.51.0.0/16", "dev", "wan", "mtu", "1390")
	s.Hooks.PostUp = "ip route add 198.51.100.8/32 dev wan"
	check("PostUp installs the final host route after a pool captures the initial path", 1376)
	s.Hooks.PostUp = ""
	s.Clients[0].ServerEndpoint = new("203.0.113.2:51821")
	runCommand(t, "ip", "route", "del", "198.51.100.2/32")
	runCommand(t, "ip", "route", "del", "default")
	check("missing route uses the startup fallback", 1376)
	runCommand(t, "ip", "-6", "addr", "add", "2001:db8::1/64", "dev", "wan", "nodad")
	s.Clients[0].ServerEndpoint = new("[fd08::77]:51821")
	s.Hooks.PostUp = "ip -6 route replace fd08::77/128 dev wan"
	runCommand(t, "ip", "-6", "route", "add", "default", "dev", "wan", "mtu", "1390")
	runCommand(t, "ip", "-6", "route", "add", "fd08::/64", "dev", "wan", "metric", "512")
	check("connected pool displaces the operator route before PostUp", 0)
	runCommand(t, "ip", "-6", "route", "add", "fd08::/64", "dev", "wan", "metric", "128")
	check("preferred operator route survives pool assignment", 1356)
	runCommand(t, "ip", "-6", "route", "del", "fd08::77/128", "dev", "wan")
	runCommand(t, "ip", "-6", "route", "replace", "fd08::/64", "dev", "wan", "metric", "128", "mtu", "1390")
	runCommand(t, "ip", "-6", "route", "replace", "default", "dev", "wan", "mtu", "1500")
	check("preferred narrow operator route constrains startup", 0)
	runCommand(t, "ip", "-6", "route", "del", "fd08::/64", "dev", "wan", "metric", "128")
	runCommand(t, "ip", "-6", "route", "add", "fd08::/64", "dev", "wan", "metric", "256", "mtu", "1390")
	check("existing narrow route at the connected metric still constrains startup", 0)
	passive := testClients(testKey(t))[0]
	passive.ID, passive.IPv4Address, passive.IPv6Address = 2, "198.51.100.3", "fd08::3"
	s.Clients = append(s.Clients, passive)
	check("existing narrow route still wins with an unrelated passive peer", 0)
	runCommand(t, "ip", "-6", "route", "del", "fd08::/64", "dev", "wan", "metric", "256")
	runCommand(t, "ip", "-6", "route", "replace", "fd08::/64", "dev", "wan", "metric", "512", "mtu", "1390")
	check("pool captures the narrow operator route with an unlearned passive peer", 1356)
	s.MTU = 1400
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "awg", "set", name, "peer", passive.PublicKey, "endpoint", "[2001:db8::11]:51821")
	if err := m.MaintainRoutes(name); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "-6", "route", "del", "fd08::77/128", "dev", "wan")
	s.MTU = 0
	check("remembered passive peer defers the pool and exposes the narrow route", 0)
	s.Clients = s.Clients[:1]
	s.Clients[0].ServerEndpoint = new("203.0.113.2:51821")
	s.Hooks.PostUp = ""
	s.Device.Amnezia = nil
	s.DisableIPv6 = true
	runCommand(t, "ip", "route", "add", "203.0.113.2/32", "dev", "wan", "mtu", "100")
	check("unpadded path below the IPv4 minimum", 0)
	s.MTU = 1280
	check("explicit MTU", 1280)
}

func TestAmneziaMTUPreflightUsesScopedDefaults(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wide", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wide", "mtu", "1500", "up")
	runCommand(t, "ip", "-6", "addr", "add", "fe80::1/64", "dev", "wide", "nodad")
	runCommand(t, "ip", "link", "add", "narrow", "type", "dummy")
	runCommand(t, "ip", "link", "set", "narrow", "mtu", "1280", "up")
	runCommand(t, "ip", "-6", "route", "add", "default", "dev", "narrow")
	m := testManager(t, t.TempDir())
	const name = "wg-scoped-mtu"
	s := testStartup(t)
	s.Hooks.PostDown = "true"
	s.Clients = testClients(testKey(t))
	runCommand(t, "ip", "-6", "addr", "add", "2001:db8:1::1/64", "dev", "wide", "nodad")
	runCommand(t, "ip", "-6", "route", "add", "2001:db8::2/128", "dev", "wide")
	s.Clients[0].ServerEndpoint = new("[2001:db8::2%wide]:51820")
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatal(err)
	}
	requireAmneziaS4(t, m, name)
	s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(64)}
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	// The global destination can use the narrow default after the down hook.
	if _, err := m.PrepareRestart(name, nil, s); (control.Userspace && !errors.Is(err, network.ErrAutomaticMTU)) || (!control.Userspace && err != nil) {
		t.Fatalf("global endpoint MTU fallback: %v", err)
	}
	s.Clients[0].ServerEndpoint = new("[fe80::2%wide]:51820")
	if control.Userspace {
		if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), "interface zone") {
			t.Fatalf("restart accepted a scoped endpoint: %v", err)
		}
		if err := m.Stop(name); err != nil {
			t.Fatal(err)
		}
		if _, err := m.StartTunnel(name, "amneziawg", s); err == nil || !strings.Contains(err.Error(), "interface zone") {
			t.Fatalf("cold start accepted a scoped endpoint: %v", err)
		}
		return
	}
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("an unrelated default blocked the scoped endpoint: %v", err)
	}
	second := testClients(testKey(t))[0]
	second.ID, second.IPv4Address, second.IPv6Address = 2, "10.8.0.3", "fd08::3"
	s.Clients = append(s.Clients, second)
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
		t.Fatalf("unknown endpoint did not consider the narrow default: %v", err)
	}
	s.Clients = s.Clients[:1]
	runCommand(t, "ip", "-6", "route", "add", "default", "dev", "wide", "metric", "200", "mtu", "1300")
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
		t.Fatalf("scoped endpoint did not consider the default on its own interface: %v", err)
	}
}

func TestAmneziaMTUPreflightPreservesServingDevice(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wide", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wide", "mtu", "1500", "up")
	runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wide")
	runCommand(t, "ip", "link", "add", "narrow", "type", "dummy")
	runCommand(t, "ip", "link", "set", "narrow", "mtu", "1400", "up")
	runCommand(t, "ip", "addr", "add", "198.51.100.1/24", "dev", "narrow")
	m := testManager(t, t.TempDir())
	const name = "wg-awg-check"
	s := testStartup(t)
	s.RoutingTable = "auto"
	key := testKey(t)
	s.Clients = testClients(key)
	s.Clients[0].ServerEndpoint = new("192.0.2.2:51820")
	link := startPaddedAmnezia(t, m, name, &s)
	assertRejected := func(err error) {
		t.Helper()
		if !errors.Is(err, network.ErrAutomaticMTU) || !strings.Contains(err.Error(), "below the IPv6 minimum") {
			t.Fatalf("expected an MTU rejection, got %v", err)
		}
		current, err := m.Status(name)
		if err != nil || current == nil || !current.Up || current.Index != link.Index || current.MTU != 1376 {
			t.Fatalf("rejected update disturbed serving link: %+v (%v)", current, err)
		}
		d, err := vpn.OpenDevice(t.Context(), m, name)
		if err != nil {
			t.Fatal(err)
		}
		defer closeTestResource(t, d)
		if d.S4 != 64 || len(d.Peers) != 1 || d.Peers[0].Endpoint.String() != "192.0.2.2:51820" {
			t.Fatalf("rejected update changed padding or endpoint: S4=%d", d.S4)
		}
	}

	// The admin save runs before SQLite publishes this setting to clients.
	saveCheck := func() error {
		probe := deviceProbe(name, s)
		probe.MTU = s.MTU
		for _, c := range s.Clients {
			probe.Clients = append(probe.Clients, network.ProbeClient{PublicKey: c.PublicKey, ServerEndpoint: c.ServerEndpoint})
		}
		return m.Check(probe)
	}
	runCommand(t, "ip", "route", "add", "default", "dev", "narrow")
	s.Device.Amnezia.S4 = new(100)
	s.Clients[0].ServerEndpoint = new("10.8.0.77:51820")
	if err := saveCheck(); err != nil {
		t.Fatalf("save failed to retain the working peer endpoint: %v", err)
	}
	runCommand(t, "ip", "route", "del", "default", "dev", "narrow")
	s.Clients[0].ServerEndpoint = new("192.0.2.2:51820")
	s.Device.Amnezia.S4 = new(200)
	assertRejected(saveCheck())
	s.MTU = 1280
	if err := saveCheck(); err != nil {
		t.Fatalf("explicit MTU rejected by padding save: %v", err)
	}
	s.MTU = 0

	// Clearing the saved endpoint keeps the live one. Startup loses that learned
	// path and must reserve IPv6 outer headers for the unknown next endpoint.
	s.Clients[0].ServerEndpoint = nil
	s.Device.Amnezia.S4 = new(145)
	deviceOnly := deviceProbe(name, s)
	if err := m.Check(deviceOnly); err != nil {
		t.Fatalf("device-only save dropped the live IPv4 path: %v", err)
	}
	deviceOnly.Clients = []network.ProbeClient{}
	assertRejected(m.Check(deviceOnly))
	if err := saveCheck(); err != nil {
		t.Fatalf("padding save dropped the learned IPv4 path: %v", err)
	}
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrPendingTransport) {
		t.Fatal(err)
	}
	_, err := m.PrepareRestart(name, nil, s)
	assertRejected(err)

	// The old path can carry S4=120. The proposed replacement endpoint cannot.
	s.Clients[0].ServerEndpoint = new("198.51.100.2:51820")
	s.Device.Amnezia.S4 = new(120)
	assertRejected(saveCheck())
	assertRejected(m.ApplySettings(name, s))
	// A staged port keeps the live socket on the wide path. Explicit restart
	// would move the socket to the narrow path and must leave this link up.
	s.Clients[0].ServerEndpoint = new("192.0.2.2:51820")
	s.Device.ListenPort = 51830
	runCommand(t, "ip", "rule", "add", "pref", "100", "ipproto", "udp", "sport", "51830", "table", "600")
	runCommand(t, "ip", "route", "add", "default", "dev", "narrow", "table", "600")
	if err := saveCheck(); err != nil {
		t.Fatalf("padding save used the staged port: %v", err)
	}
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrPendingTransport) {
		t.Fatal(err)
	}
	_, err = m.PrepareRestart(name, nil, s)
	assertRejected(err)

	// A blocked restart must not apply the proposed padding or MTU.
	s.Clients[0].ServerAllowedIPs = []string{"::/0"}
	runCommand(t, "ip", "-6", "rule", "add", "pref", "32765", "lookup", "602")
	s.Device.Amnezia.S4 = new(100)
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, policy.ErrPriorities) {
		t.Fatalf("expected occupied routing priority, got %v", err)
	}
	if current, err := m.Status(name); err != nil || current == nil || current.Index != link.Index || current.MTU != 1376 {
		t.Fatalf("blocked restart left an incorrect MTU: %+v (%v)", current, err)
	}
	runCommand(t, "ip", "-6", "rule", "del", "pref", "32765")

	// An automatic default would allocate a marked socket over the narrow
	// path, even though the current unmarked endpoint still uses wide.
	s.Device.ListenPort = 51820
	runCommand(t, "ip", "rule", "add", "pref", "101", "fwmark", "0/1", "table", "601")
	runCommand(t, "ip", "route", "add", "192.0.2.2/32", "dev", "wide", "table", "601")
	runCommand(t, "ip", "route", "add", "192.0.2.2/32", "dev", "narrow")
	assertRejected(replace(m, name, "amneziawg", s))

	// The rejected peer must not activate a staged transport or its manual MTU.
	s.RoutingTable, s.MTU = "off", 1280
	s.Firewall.Enabled = new(true)
	s.Clients = testClients(testKey(t))
	s.Clients[0].ServerEndpoint = new("10.8.0.77:51820")
	s.Device.Amnezia.S4 = new(160)
	if err := m.ApplySettings(name, s); !errors.Is(err, vpn.ErrPartialPeerUpdate) {
		t.Fatalf("missing rejected peer with pending padding: %v", err)
	}
	if current, err := m.Status(name); err != nil || current == nil || current.MTU != 1376 {
		t.Fatalf("peer failure left an incompatible serving MTU: %+v (%v)", current, err)
	}

}

func TestBlockedRestartExportsServingAmneziaSettings(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-awg-default"
	s := testStartup(t)
	s.RoutingTable = "auto"
	s.Hooks.PostDown = "true"
	s.Device.Amnezia = &vpn.AmneziaSettings{S1: new(16)}
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatal(err)
	}
	// A conflicting socket mark keeps the original generation serving.
	s.Device.Amnezia = nil
	s.Clients[0].ServerAllowedIPs = []string{"::/0"}
	occupySocketMarks(t)
	for _, operation := range []string{"apply", "check restart"} {
		var err error
		if operation == "apply" {
			err = m.ApplySettings(name, s)
		} else {
			_, err = m.PrepareRestart(name, nil, s)
		}
		var want error = policy.ErrMark
		if operation == "apply" {
			want = network.ErrPendingDefaultRoutes
		}
		if !errors.Is(err, want) {
			t.Fatalf("%s: expected %v, got %v", operation, want, err)
		}
		live, err := vpn.OpenDevice(t.Context(), m, name)
		if err != nil {
			t.Fatal(err)
		}
		live.Release()
		private, err := os.ReadFile(filepath.Join(dir, ".wg-easy", "down-configs", name+".conf"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(private), "\nS1 = 16\n") != (live.S1 == 16) {
			t.Errorf("%s exported the wrong serving S1 (device has %d)", operation, live.S1)
		}
	}
}

func TestRestartMTUBehindDepartingPool(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "mtu", "1500", "up")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan")
	runCommand(t, "ip", "route", "add", "10.8.0.0/16", "dev", "wan", "mtu", "1340")
	m := testManager(t, t.TempDir())
	const name = "wg-masked-mtu"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatal(err)
	}
	requireAmneziaS4(t, m, name)
	s.Clients[0].ServerEndpoint = new("10.8.0.99:51820")
	s.Network.IPv4CIDR = "10.9.0.0/24"
	s.Clients[0].IPv4Address = "10.9.0.2"
	s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(16)}
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
		t.Fatalf("missed narrow uplink route behind the serving pool: %v", err)
	}
	runCommand(t, "ip", "route", "replace", "10.8.0.0/16", "dev", "wan", "mtu", "1400")
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("rejected usable surviving uplink: %v", err)
	}
	runCommand(t, "ip", "route", "del", "default", "dev", "wan")
	runCommand(t, "ip", "route", "replace", "10.8.0.0/16", "nexthop", "dev", name, "nexthop", "dev", "wan")
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
		t.Fatalf("counted an inline IPv4 route removed with the serving device: %v", err)
	}
}

func TestRestartMTUBeforePostUpRule(t *testing.T) {
	enterNetworkNamespace(t)
	for _, dev := range []struct{ name, mtu string }{{"wide", "1500"}, {"narrow", "1400"}} {
		runCommand(t, "ip", "link", "add", dev.name, "type", "dummy")
		runCommand(t, "ip", "link", "set", dev.name, "mtu", dev.mtu, "up")
	}
	runCommand(t, "ip", "route", "add", "192.0.2.2/32", "dev", "narrow")
	runCommand(t, "ip", "route", "add", "192.0.2.2/32", "dev", "wide", "table", "600")
	m := testManager(t, t.TempDir())
	const name = "wg-hook-mtu"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.Clients[0].ServerEndpoint = new("192.0.2.2:51821")
	s.Hooks.PostUp = "ip rule add pref 100 ipproto udp dport 51821 table 600"
	s.Hooks.PostDown = "ip rule del pref 100 ipproto udp dport 51821 table 600"
	link, err := m.StartTunnel(name, "amneziawg", s)
	if err != nil {
		t.Fatal(err)
	}
	requireAmneziaS4(t, m, name)
	s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(100)}
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
		t.Fatalf("preflight accepted padding that only fits after PostUp: %v", err)
	}
	if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index {
		t.Fatalf("preflight disturbed the serving tunnel: %+v (%v)", got, err)
	}
}

func TestRestartMTUWithUnknownHookMark(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "mtu", "1500", "up")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan", "mtu", "1370", "table", "600")

	m := testManager(t, t.TempDir())
	const name = "wg-mark-check"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	link, err := m.StartTunnel(name, "amneziawg", s)
	if err != nil {
		t.Fatal(err)
	}
	requireAmneziaS4(t, m, name)
	s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(40)}
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "77", "table", "600")
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("unmarked replacement unexpectedly used table 600: %v", err)
	}
	s.Hooks.PreUp = "awg set %i fwmark 77"
	for _, endpoint := range []*string{nil, new("192.0.2.2:51821")} {
		s.Clients[0].ServerEndpoint = endpoint
		if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
			t.Fatalf("preflight missed the hook-selected default: %v", err)
		}
	}
	runCommand(t, "ip", "rule", "del", "pref", "100")
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "77", "ipproto", "tcp", "table", "600")
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("a TCP rule constrained the UDP endpoint: %v", err)
	}
	runCommand(t, "ip", "rule", "del", "pref", "100")
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "77", "ipproto", "udp", "to", "198.51.100.0/24", "table", "600")
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("a marked rule for another destination constrained the endpoint: %v", err)
	}
	runCommand(t, "ip", "rule", "del", "pref", "100")
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "77", "table", "600")
	// A wide host route currently wins, but the hook could leave the
	// replacement using the narrower eligible default.
	runCommand(t, "ip", "route", "add", "192.0.2.2/32", "dev", "wan", "table", "600")
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrAutomaticMTU) || !strings.Contains(err.Error(), "explicit MTU") {
		t.Fatalf("expected advice to set an explicit MTU: %v", err)
	}
	if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index || got.MTU != link.MTU || !m.Ready(t.Context(), name) {
		t.Fatalf("preflight disturbed the serving tunnel: %+v (%v)", got, err)
	}
	s.MTU = 1280
	ticket, err := m.PrepareStart(name, "amneziawg", true, true, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := m.Activate(name, "amneziawg", ticket); err != nil || got.MTU != 1280 || !m.Ready(t.Context(), name) {
		t.Fatalf("explicit MTU retry: %+v (%v)", got, err)
	}
}

func TestRestartMTUWithChangedHooks(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "mtu", "1500", "up")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan")
	m := testManager(t, t.TempDir())
	const name = "wg-post-mtu"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.Clients[0].ServerEndpoint = new("192.0.2.2:51821")
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatal(err)
	}
	requireAmneziaS4(t, m, name)
	runCommand(t, "ip", "rule", "add", "pref", "101", "fwmark", "77", "table", "601")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan", "mtu", "1480", "table", "601")
	s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(16)}
	s.Hooks.PreUp = "awg set %i fwmark 77"
	s.Hooks.PostUp = "ip route replace default dev wan mtu 1450 table 601"
	s.Hooks.PostDown = "true"
	ticket, err := m.PrepareStart(name, "amneziawg", true, true, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	link, err := m.Activate(name, "amneziawg", ticket)
	if err != nil || link.MTU != 1374 || !m.Ready(t.Context(), name) {
		t.Fatalf("marked path after PostUp: got %+v (%v), want MTU 1374", link, err)
	}

	// A narrower route must still match the UDP endpoint.
	runCommand(t, "ip", "route", "add", "default", "dev", "wan", "mtu", "1300", "table", "600")
	runCommand(t, "ip", "rule", "add", "pref", "100", "to", "203.0.113.0/24", "table", "600")
	s.Device.Amnezia.S4 = new(64)
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("unrelated destination constrained MTU: %v", err)
	}
	runCommand(t, "ip", "rule", "del", "pref", "100")
	runCommand(t, "ip", "rule", "add", "pref", "100", "ipproto", "udp", "dport", "443", "table", "600")
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("unrelated UDP destination port constrained MTU: %v", err)
	}
	s.Clients[0].ServerEndpoint = new("192.0.2.2:443")
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
		t.Fatalf("missed matching UDP port: %v", err)
	}
}

func TestRestartMTUAfterHookRemovesHostRoute(t *testing.T) {
	enterNetworkNamespace(t)
	for _, dev := range []struct{ name, mtu string }{{"wide", "1500"}, {"narrow", "1340"}} {
		runCommand(t, "ip", "link", "add", dev.name, "type", "dummy")
		runCommand(t, "ip", "link", "set", dev.name, "mtu", dev.mtu, "up")
	}
	runCommand(t, "ip", "route", "add", "192.0.2.0/24", "dev", "narrow")
	m := testManager(t, t.TempDir())
	const name = "wg-mtu-host"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.Clients[0].ServerEndpoint = new("192.0.2.2:51821")
	s.Hooks.PostUp = "ip route add 192.0.2.2/32 dev wide"
	s.Hooks.PostDown = "ip route del 192.0.2.2/32 dev wide"
	link, err := m.StartTunnel(name, "amneziawg", s)
	if err != nil {
		t.Fatal(err)
	}
	requireAmneziaS4(t, m, name)
	s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(16)}
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
		t.Fatalf("accepted MTU based on a hook-owned route: %v", err)
	}
	if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index {
		t.Fatalf("serving tunnel changed: %+v (%v)", got, err)
	}
	runCommand(t, "ip", "link", "set", "narrow", "mtu", "1500")
	s.Device.Amnezia.S4 = new(160) // A known IPv4 endpoint leaves exactly 1280 bytes.
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("rejected a usable surviving route: %v", err)
	}
}

func TestAmneziaSignaturePreflight(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	name := "wga" + rand.Text()[:10]
	s := testStartup(t)
	s.Device.Amnezia = amneziaTrafficSettings(wgtypes.AWG15, wgtypes.Key{})
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatal(err)
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	if !control.Userspace {
		t.Skip("requires a userspace AmneziaWG daemon")
	}
	client, err := wgctrl.New()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, client)
	for _, tc := range []struct {
		spec    string
		formats []string
	}{
		{"<r 8>", []string{"modern", "kernel"}},
		{"<c>", []string{"kernel"}},
		{"<rc 8>", []string{"modern", "kernel"}},
		{"<dz 2>", []string{"modern"}},
	} {
		spec := tc.spec
		s.Device.Amnezia.I1 = &spec
		s.Device.Amnezia.PacketFormats = map[string][]string{"I1": tc.formats}
		saveErr := m.Check(deviceProbe(name, s))
		_, restartErr := m.PrepareRestart(name, nil, s)
		// Ask the actual daemon after both checks have finished.
		writeErr := client.ConfigureDevice(name, wgtypes.Config{I1: &spec})
		cold := s
		device := *s.Device
		device.ListenPort++
		cold.Device = &device
		if err := m.CheckStart(name+"-c", "amneziawg", nil, cold); (err == nil) != (writeErr == nil) {
			t.Fatalf("%q: cold preflight %v, daemon %v", spec, err, writeErr)
		}
		if writeErr == nil {
			if saveErr != nil || restartErr != nil {
				t.Fatalf("%q: save %v, restart %v, daemon %v", spec, saveErr, restartErr, writeErr)
			}
		} else if !errors.Is(saveErr, vpn.ErrPacketDescription) || !errors.Is(restartErr, vpn.ErrPacketDescription) {
			t.Fatalf("%q: expected signature rejection, got save %v, restart %v, daemon %v", spec, saveErr, restartErr, writeErr)
		}
		if writeErr == nil {
			if _, err := m.PrepareRestart(name, nil, s); err != nil {
				t.Fatalf("keeping the existing signature %q: %v", spec, err)
			}
		}
	}
}

func TestRollbackVerifiesPostUpMTUOnRetainedEndpoint(t *testing.T) {
	for _, routeMTU := range []string{"1500", "1450"} {
		t.Run(routeMTU, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-restore-mtu"
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "mtu", "1500", "up")
			runCommand(t, "ip", "addr", "add", "192.0.2.1/24", "dev", "wan")
			runCommand(t, "ip", "route", "add", "198.51.100.2/32", "dev", "wan", "mtu", routeMTU)
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.Hooks.PostUp = "ip link set dev {{interface}} mtu 1370"
			s.Clients = testClients(testKey(t))
			s.Clients[0].ServerEndpoint = new("192.0.2.2:51820")
			original := startPaddedAmnezia(t, m, name, &s)
			s.MTU = 1280
			s.Clients[0].ServerEndpoint = new("198.51.100.2:51820")
			network.FailNextMTUWrite(m)
			err := m.ApplySettings(name, s)
			if !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("expected failed MTU write: %v", err)
			}
			if routeMTU == "1450" {
				if got := m.Outcome(name); !errors.Is(err, network.ErrRebuildRequired) || !errors.Is(err, network.ErrAutomaticMTU) || got.Ready || got.Next != network.Rebuild {
					t.Fatalf("unsafe override was not rejected: %+v (%v)", got, err)
				}
				if err := m.RecoverServing(name, s); !errors.Is(err, network.ErrAutomaticMTU) || m.Ready(t.Context(), name) {
					t.Fatalf("rebuild reinstated an unsafe PostUp override: %v", err)
				}
				runCommand(t, "ip", "route", "replace", "198.51.100.2/32", "dev", "wan", "mtu", "1500")
				if err := m.RecoverServing(name, s); err != nil || !m.Ready(t.Context(), name) {
					t.Fatalf("rebuild after restoring the route: %v", err)
				}
				return
			}
			if got, err := m.Status(name); err != nil || got == nil || got.Index != original.Index || got.MTU != 1370 {
				t.Fatalf("lost compatible override: %+v (%v)", got, err)
			}
			device, err := vpn.OpenDevice(t.Context(), m, name)
			if err != nil {
				t.Fatal(err)
			}
			defer closeTestResource(t, device)
			if device.S4 != 64 || len(device.Peers) != 1 || device.Peers[0].Endpoint.String() != *s.Clients[0].ServerEndpoint {
				t.Fatalf("expected serving padding on the retained endpoint (S4=%d)", device.S4)
			}
		})
	}
}

func TestLostMTUAcknowledgementRestoresServingTransport(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name, site = "wg-mtu-ack", "203.0.113.0/24"
	s := testStartup(t)
	s.DisableIPv6, s.RoutingTable, s.MTU = true, "100", 1340
	s.Clients = testClients(testKey(t))
	captured := filepath.Join(dir, "postdown.conf")
	t.Setenv("WG_TEST_DOWN_CONFIG", captured)
	s.Hooks.PostDown = `[[ "$TABLE" == 100 && "$MTU" == 1340 ]] && cp "$CONFIG_FILE" "$WG_TEST_DOWN_CONFIG"`
	original := startPaddedAmnezia(t, m, name, &s)
	s.Clients[0].ServerAllowedIPs = []string{site}
	s.Clients[0].ServerEndpoint = new("198.51.100.1:51820")
	s.MTU, s.RoutingTable = 1280, "200"
	read := func() *vpn.Device {
		t.Helper()
		d, err := vpn.OpenDevice(t.Context(), m, name)
		if err != nil {
			t.Fatal(err)
		}
		d.Release()
		return d
	}
	network.LoseNextMTUAck(m, func(mtu int) error {
		if padding := read().S4; padding != 64 || mtu != 1340 {
			t.Errorf("raising MTU to %d with S4=%d", mtu, padding)
		}
		return nil
	})
	if err := m.ApplySettings(name, s); !errors.Is(err, syscall.EIO) {
		t.Fatalf("lost acknowledgement: %v", err)
	}
	if link, err := m.Status(name); err != nil || link == nil || link.Index != original.Index || link.MTU != 1340 || !m.Ready(t.Context(), name) {
		t.Fatalf("live link after rollback: %+v (%v)", link, err)
	}
	d := read()
	if d.S4 != 64 || len(d.Peers) != 1 || d.Peers[0].PublicKey.String() != s.Clients[0].PublicKey || d.Peers[0].Endpoint.String() != *s.Clients[0].ServerEndpoint {
		t.Fatalf("rollback lost the serving padding or retained peer changes (S4=%d)", d.S4)
	}
	if routes := runCommand(t, "ip", "route", "show", "table", "200"); !strings.Contains(routes, site+" dev "+name) {
		t.Fatalf("missing retained site: %s", routes)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	for _, file := range []struct{ path, table, mtu, padding string }{
		{captured, "100", "1340", "64"},
		{filepath.Join(dir, name+".conf"), "200", "1280", "64"},
	} {
		data, err := os.ReadFile(file.path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range []string{"Table = " + file.table, "MTU = " + file.mtu, "S4 = " + file.padding, "PublicKey = " + s.Clients[0].PublicKey, "Endpoint = " + *s.Clients[0].ServerEndpoint, "AllowedIPs = 10.8.0.2/32, " + site} {
			if !strings.Contains(string(data), "\n"+line+"\n") {
				t.Errorf("%s has the wrong %s", filepath.Base(file.path), strings.SplitN(line, " ", 2)[0])
			}
		}
	}
}

func TestFailedMTURollbackRebuildsPreviousTransport(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	captured := filepath.Join(dir, "postdown.conf")
	t.Setenv("WG_TEST_DOWN_CONFIG", captured)
	m := testManager(t, dir)
	const name = "wg-mtu-rebuild"
	s := testStartup(t)
	s.MTU, s.RoutingTable = 1340, "100"
	s.Hooks.PostDown = `cp "$CONFIG_FILE" "$WG_TEST_DOWN_CONFIG"`
	s.Clients = testClients(testKey(t))
	startPaddedAmnezia(t, m, name, &s)
	s.Device.ListenPort, s.MTU = 51901, 1280
	s.Clients[0].ServerEndpoint = new("198.51.100.1:51820")
	s.Clients[0].ServerAllowedIPs = []string{"203.0.113.0/24"}
	network.LoseNextMTUAck(m, func(int) error { return syscall.EINVAL })
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRebuildRequired) || !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("failed rollback: %v", err)
	}
	if got := m.Outcome(name); got.Generation != network.Absent || got.Ready || got.Next != network.Rebuild {
		t.Fatalf("after failed rollback: %+v", got)
	}
	data, err := os.ReadFile(captured)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"Endpoint = 198.51.100.1:51820", "AllowedIPs = 10.8.0.2/32, fd08::2/128, 203.0.113.0/24", "S4 = 64", "ListenPort = 51820"} {
		if !strings.Contains(string(data), "\n"+line+"\n") {
			t.Errorf("forced shutdown did not see %s", line)
		}
	}
	if err := m.RecoverServing(name, s); err != nil {
		t.Fatal(err)
	}
	check := func(mtu, padding int, next network.Action) {
		t.Helper()
		d, err := vpn.OpenDevice(t.Context(), m, name)
		if err != nil {
			t.Fatal(err)
		}
		d.Release()
		if d.S4 != padding || d.ListenPort != 51820 || len(d.Peers) != 1 || d.Peers[0].PublicKey.String() != s.Clients[0].PublicKey {
			t.Fatalf("serving S4=%d, port %d, peers %d", d.S4, d.ListenPort, len(d.Peers))
		}
		if link, err := m.Status(name); err != nil || link == nil || link.MTU != mtu {
			t.Fatalf("expected MTU %d: %+v (%v)", mtu, link, err)
		}
		if got := m.Outcome(name); !got.Ready || !got.RestartRequired || got.Next != next {
			t.Fatalf("recovery work: %+v", got)
		}
	}
	check(1340, 64, network.Sync)
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	check(1280, 64, network.Maintain)
}
