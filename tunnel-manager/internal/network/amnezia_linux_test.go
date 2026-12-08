package network_test

import (
	"crypto/rand"
	"errors"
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

func amneziaVersion(client *wgctrl.Client, device *wgtypes.Device) wgtypes.AmneziaVersion {
	if device.Type == wgtypes.Userspace && device.AmneziaVersion == wgtypes.AWG20 {
		// A zero range leaves no version marker. Accepting it distinguishes
		// a 3.0 daemon from a 2.0 daemon without changing live settings.
		if err := client.ConfigureDevice(device.Name, wgtypes.Config{RekeyTimeout: &wgtypes.UintRange{}}); err == nil {
			return wgtypes.AWG30
		}
	}
	return device.AmneziaVersion
}

func requireAmneziaS4(t *testing.T, m *network.Manager, name string) {
	t.Helper()
	device, err := vpn.OpenDevice(m, name)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, device)
	if device.AmneziaVersion < wgtypes.AWG20 {
		t.Skip("S4 requires AmneziaWG 2.0")
	}
}

func TestAmneziaCapabilityPreflight(t *testing.T) {
	enterNetworkNamespace(t)
	manager := testManager(t, t.TempDir())
	name := "wga" + rand.Text()[:10]
	s := testStartup(t)
	// Custom headers and padding must survive a capability check on an
	// older daemon, even when the proposal would reset those fields.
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
	version := amneziaVersion(client, before)
	for _, tc := range []struct {
		settings vpn.AmneziaSettings
		minimum  wgtypes.AmneziaVersion
	}{
		{vpn.AmneziaSettings{RekeyTimeout: new("5-7")}, wgtypes.AWG30},
		{vpn.AmneziaSettings{RandomTrailers: new(true)}, wgtypes.AWG31},
	} {
		s.Device.Amnezia = &tc.settings
		for _, input := range []network.Startup{{Device: s.Device}, s} {
			err := manager.Check(name, false, nil, input)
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
	for _, input := range []network.Startup{s, {Device: s.Device}} {
		if err := manager.Check(name, false, nil, input); err == nil || !strings.Contains(err.Error(), "I3") {
			t.Fatalf("preflight accepted invalid I3: %v", err)
		}
	}
	if current, err := manager.Status(name); err != nil || current == nil || current.Index != link.Index || !current.Up {
		t.Fatalf("rejected packet disrupted the running tunnel: %+v (%v)", current, err)
	}
	version := amneziaVersion(client, fresh)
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
	if err := manager.ApplySettings(name, s); err != nil {
		t.Fatal(err)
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
	s.Device.ListenPort++ // An automatic reset must preserve the staged-port contract.
	if err := manager.ApplySettings(name, s); err != nil {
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
	wantRestart := (fresh.Type == wgtypes.LinuxKernel && (version == wgtypes.AWG15 || version >= wgtypes.AWG30)) ||
		(fresh.Type == wgtypes.Userspace && version == wgtypes.AWG20)
	if (link.Index != after.Index) != wantRestart {
		t.Fatalf("device replaced = %v, want %v", link.Index != after.Index, wantRestart)
	}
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
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatal(err)
	}
	requireAmneziaS4(t, m, name)
	s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(64)}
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
	check(1280)
	// Check a passive peer on restart (its learned IPv4 address will be lost),
	// a peer without an underlay route, and a known IPv6 path on the same WAN.
	s.Clients[1].ServerEndpoint = nil
	if err := m.Check(name, false, nil, s); err == nil || !strings.Contains(err.Error(), "below the IPv6 minimum of 1280") {
		t.Fatalf("restart with an unknown path: %v", err)
	}
	for _, endpoint := range []string{"[2001:db8:2::2]:51820", "[2001:db8:1::2]:51820"} {
		s.Clients[1].ServerEndpoint = new(endpoint)
		if err := m.ApplySettings(name, s); err == nil || !strings.Contains(err.Error(), "below the IPv6 minimum of 1280") {
			t.Fatalf("expected IPv6 MTU constraint for %s: %v", endpoint, err)
		}
	}
	s.Device.Amnezia.S4 = nil
	check(1420)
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
	if err := m.Check(name, false, nil, s); (control.Userspace && !errors.Is(err, network.ErrAutomaticMTU)) || (!control.Userspace && err != nil) {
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
	if err := m.Check(name, false, nil, s); err != nil {
		t.Fatalf("an unrelated default blocked the scoped endpoint: %v", err)
	}
	second := testClients(testKey(t))[0]
	second.ID, second.IPv4Address, second.IPv6Address = 2, "10.8.0.3", "fd08::3"
	s.Clients = append(s.Clients, second)
	if err := m.Check(name, false, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
		t.Fatalf("unknown endpoint did not consider the narrow default: %v", err)
	}
	s.Clients = s.Clients[:1]
	runCommand(t, "ip", "-6", "route", "add", "default", "dev", "wide", "metric", "200", "mtu", "1300")
	if err := m.Check(name, false, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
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
	link, err := m.StartTunnel(name, "amneziawg", s)
	if err != nil {
		t.Fatal(err)
	}
	requireAmneziaS4(t, m, name)
	s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(64)}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	assertRejected := func(err error, padding, mtu int) {
		t.Helper()
		if !errors.Is(err, network.ErrAutomaticMTU) || !strings.Contains(err.Error(), "below the IPv6 minimum") {
			t.Fatalf("expected an MTU rejection, got %v", err)
		}
		current, err := m.Status(name)
		if err != nil || current == nil || !current.Up || current.Index != link.Index || current.MTU != mtu {
			t.Fatalf("rejected update disturbed serving link: %+v (%v)", current, err)
		}
		d, err := vpn.OpenDevice(m, name)
		if err != nil {
			t.Fatal(err)
		}
		defer closeTestResource(t, d)
		if d.S4 != padding || len(d.Peers) != 1 || d.Peers[0].Endpoint.String() != "192.0.2.2:51820" {
			t.Fatalf("rejected update changed padding or endpoint: S4=%d", d.S4)
		}
	}

	// The device accepts S4 before the final link MTU write. A kernel failure
	// must restore the previous padding without replaying the peer snapshot.
	s.Device.Amnezia.S4 = new(80)
	for _, mtu := range []int{1280, 0} {
		s.MTU = mtu
		network.FailNextMTUWrite(m)
		if err := m.ApplySettings(name, s); !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("expected rejected link MTU write: %v", err)
		}
		device, err := vpn.OpenDevice(m, name)
		if err != nil {
			t.Fatal(err)
		}
		padding := device.S4
		closeTestResource(t, device)
		if padding != 64 {
			t.Fatalf("failed MTU %d write left S4=%d, want 64", mtu, padding)
		}
	}

	// The admin save runs before SQLite publishes this setting to clients.
	saveCheck := func() error {
		return m.Check(name, false, nil, network.Startup{Device: s.Device, MTU: s.MTU, Clients: s.Clients})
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
	assertRejected(saveCheck(), 64, 1376)
	s.MTU = 1280
	if err := saveCheck(); err != nil {
		t.Fatalf("explicit MTU rejected by padding save: %v", err)
	}
	s.MTU = 0

	// Clearing the saved endpoint keeps the live one. Startup loses that learned
	// path and must reserve IPv6 outer headers for the unknown next endpoint.
	s.Clients[0].ServerEndpoint = nil
	s.Device.Amnezia.S4 = new(145)
	deviceOnly := network.Startup{Device: s.Device}
	if err := m.Check(name, false, nil, deviceOnly); err != nil {
		t.Fatalf("device-only save dropped the live IPv4 path: %v", err)
	}
	deviceOnly.Clients = []network.ClientSettings{}
	assertRejected(m.Check(name, false, nil, deviceOnly), 64, 1376)
	if err := saveCheck(); err != nil {
		t.Fatalf("padding save dropped the learned IPv4 path: %v", err)
	}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	assertRejected(m.Check(name, false, nil, s), 145, 1295)

	// The old path can carry S4=120. The proposed replacement endpoint cannot.
	s.Clients[0].ServerEndpoint = new("198.51.100.2:51820")
	s.Device.Amnezia.S4 = new(120)
	assertRejected(saveCheck(), 145, 1295)
	assertRejected(m.ApplySettings(name, s), 145, 1295)
	// A staged port keeps the live socket on the wide path. Explicit restart
	// would move the socket to the narrow path and must leave this link up.
	s.Clients[0].ServerEndpoint = new("192.0.2.2:51820")
	s.Device.ListenPort = 51830
	runCommand(t, "ip", "rule", "add", "pref", "100", "ipproto", "udp", "sport", "51830", "table", "600")
	runCommand(t, "ip", "route", "add", "default", "dev", "narrow", "table", "600")
	if err := saveCheck(); err != nil {
		t.Fatalf("padding save used the staged port: %v", err)
	}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	assertRejected(m.Check(name, false, nil, s), 120, 1320)

	// A blocked restart can still apply feasible padding to the serving tunnel.
	s.Clients[0].ServerAllowedIPs = []string{"::/0"}
	runCommand(t, "ip", "-6", "rule", "add", "pref", "32765", "lookup", "602")
	s.Device.Amnezia.S4 = new(100)
	if err := m.Check(name, false, nil, s); !errors.Is(err, policy.ErrPriorities) {
		t.Fatalf("expected occupied routing priority, got %v", err)
	}
	if current, err := m.Status(name); err != nil || current == nil || current.Index != link.Index || current.MTU != 1340 {
		t.Fatalf("blocked restart left an incorrect MTU: %+v (%v)", current, err)
	}
	runCommand(t, "ip", "-6", "rule", "del", "pref", "32765")

	// An automatic default would allocate a marked socket over the narrow
	// path, even though the current unmarked endpoint still uses wide.
	s.Device.ListenPort = 51820
	runCommand(t, "ip", "rule", "add", "pref", "101", "fwmark", "0/1", "table", "601")
	runCommand(t, "ip", "route", "add", "192.0.2.2/32", "dev", "wide", "table", "601")
	runCommand(t, "ip", "route", "add", "192.0.2.2/32", "dev", "narrow")
	assertRejected(m.ApplySettings(name, s), 100, 1340)

	// No new peer can be verified, so the firewall keeps its guards. The
	// device already accepted S4 and still needs the matching manual MTU.
	s.RoutingTable, s.MTU = "off", 1280
	s.Firewall.Enabled = new(true)
	s.Clients = testClients(testKey(t))
	s.Clients[0].ServerEndpoint = new("10.8.0.77:51820")
	s.Device.Amnezia.S4 = new(160)
	if err := m.ApplySettings(name, s); !errors.Is(err, vpn.ErrPartialPeerUpdate) {
		t.Fatalf("missing rejected peer after the padding write: %v", err)
	}
	if current, err := m.Status(name); err != nil || current == nil || current.MTU != 1280 {
		t.Fatalf("peer failure left an incompatible serving MTU: %+v (%v)", current, err)
	}

}

func TestFailedAutomaticMTUKeepsCompatibleTransport(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "mtu", "1500", "up")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan")
	runCommand(t, "ip", "route", "add", "198.51.100.2/32", "dev", "wan", "mtu", "1400")
	const name = "wg-mtu-rollback"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.Clients[0].ServerEndpoint = new("192.0.2.2:51820")
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatal(err)
	}
	d, err := vpn.OpenDevice(m, name)
	if err != nil {
		t.Fatal(err)
	}
	userspace := d.Type == wgtypes.Userspace
	closeTestResource(t, d)
	if !userspace {
		t.Skip("restoring disabled header protection requires userspace AmneziaWG")
	}
	s.Clients[0].ServerEndpoint = new("198.51.100.2:51820")
	s.Device.Amnezia = &vpn.AmneziaSettings{S1: new(12), S2: new(12), S3: new(12), S4: new(12), HeaderProtectionKey: new(testKey(t).String())}
	if err := m.Check(name, false, nil, s); errors.Is(err, vpn.ErrAmneziaSettings) {
		t.Skipf("backend lacks header protection: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	network.FailNextMTUWrite(m)
	if err := m.ApplySettings(name, s); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("expected failed MTU write: %v", err)
	}
	current, err := m.Status(name)
	if err != nil || current == nil || !current.Up || current.MTU != 1340 {
		t.Fatalf("serving MTU: %+v (%v)", current, err)
	}
	d, err = vpn.OpenDevice(m, name)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, d)
	if d.S4 != 0 || d.HeaderProtectionKey != nil || len(d.Peers) != 1 || d.Peers[0].Endpoint.String() != *s.Clients[0].ServerEndpoint {
		t.Fatalf("rollback did not restore unprotected transport with the retained endpoint (S4=%d)", d.S4)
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
	s.Hooks.PreUp = "true"
	link, err := m.StartTunnel(name, "amneziawg", s)
	if err != nil {
		t.Fatal(err)
	}
	requireAmneziaS4(t, m, name)
	s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(40)}
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("unmarked replacement unexpectedly used table 600: %v", err)
	}
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "77", "table", "600")
	// A hook can select a different socket mark on the next run.
	for _, endpoint := range []*string{nil, new("192.0.2.2:51821")} {
		s.Clients[0].ServerEndpoint = endpoint
		if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
			t.Fatalf("preflight missed the hook-selected default: %v", err)
		}
	}
	runCommand(t, "ip", "rule", "del", "pref", "100")
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "77", "ipproto", "tcp", "table", "600")
	runCommand(t, "ip", "route", "replace", "default", "dev", "wan", "mtu", "1370")
	runCommand(t, "ip", "route", "add", "192.0.2.2/32", "dev", "wan")
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("the mark cannot redirect the UDP endpoint from its host route: %v", err)
	}
	runCommand(t, "ip", "rule", "del", "pref", "100")
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "77", "ipproto", "udp", "to", "198.51.100.0/24", "table", "600")
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("a marked rule for another destination constrained the endpoint: %v", err)
	}
	runCommand(t, "ip", "rule", "del", "pref", "100")
	runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "77", "table", "600")
	runCommand(t, "ip", "link", "set", "wan", "mtu", "9000")
	runCommand(t, "ip", "route", "del", "192.0.2.2/32")
	runCommand(t, "ip", "route", "replace", "default", "dev", "wan", "mtu", "9000")
	runCommand(t, "ip", "route", "replace", "default", "dev", "wan", "mtu", "9000", "table", "600")
	s.Device.Amnezia.S4 = new(256)
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatalf("all possible marks select jumbo defaults: %v", err)
	}
	if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index || got.MTU != link.MTU {
		t.Fatalf("preflight disturbed the serving tunnel: %+v (%v)", got, err)
	}
}

func TestRestartMTUWithChangedPostUp(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
	runCommand(t, "ip", "link", "set", "wan", "mtu", "1500", "up")
	runCommand(t, "ip", "route", "add", "default", "dev", "wan")
	m := testManager(t, t.TempDir())
	const name = "wg-post-mtu"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.Clients[0].ServerEndpoint = new("192.0.2.2:51821")
	link, err := m.StartTunnel(name, "amneziawg", s)
	if err != nil {
		t.Fatal(err)
	}
	requireAmneziaS4(t, m, name)
	s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(16)}
	s.Hooks.PreUp = "ip route add 192.0.2.2/32 dev wan mtu 1340"
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
		t.Fatalf("accepted changed PreUp with automatic MTU and S4: %v", err)
	}
	s.MTU = 1280
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatal(err)
	}
	s.MTU = 0
	s.Hooks.PostUp, s.Hooks.PreUp = s.Hooks.PreUp, ""
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrAutomaticMTU) {
		t.Fatalf("accepted unverified PostUp with automatic MTU and padding: %v", err)
	}
	if got, err := m.Status(name); err != nil || got == nil || !got.Up || got.Index != link.Index || got.MTU != link.MTU {
		t.Fatalf("preflight changed serving tunnel: %+v (%v)", got, err)
	}

	// The narrower table applies only to another destination, even when down
	// hooks force the route scan to consider more than the selected path.
	s.Hooks.PostUp = ""
	s.Hooks.PostDown = "true"
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatal(err)
	}
	if err := m.Recover(name, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatal(err)
	}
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
		t.Skip("compares userspace daemon grammars")
	}
	client, err := wgctrl.New()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, client)
	for _, spec := range []string{"<r 8>", "<c>", "<rc 8>", "<dz 2>"} {
		s.Device.Amnezia.I1 = &spec
		s.Device.Amnezia.PacketFormats = map[string][]string{"I1": map[string][]string{
			"<r 8>": {"modern", "legacy15", "legacy20", "kernel"},
			"<c>":   {"kernel", "legacy15", "legacy20"}, "<rc 8>": {"modern", "kernel", "legacy20"}, "<dz 2>": {"modern"},
		}[spec]}
		saveErr := m.Check(name, false, nil, network.Startup{Device: s.Device})
		restartErr := m.Check(name, false, nil, s)
		// Ask the actual daemon after both checks have finished.
		writeErr := client.ConfigureDevice(name, wgtypes.Config{I1: &spec})
		canSave := writeErr == nil && (control.PacketSyntax != vpn.PacketSyntaxUnknown || spec == "<r 8>")
		if canSave {
			if saveErr != nil || restartErr != nil {
				t.Fatalf("%q: save %v, restart %v, daemon %v", spec, saveErr, restartErr, writeErr)
			}
		} else if !errors.Is(saveErr, vpn.ErrPacketDescription) || !errors.Is(restartErr, vpn.ErrPacketDescription) {
			t.Fatalf("%q: expected signature rejection, got save %v, restart %v, daemon %v", spec, saveErr, restartErr, writeErr)
		}
		if writeErr == nil {
			if err := m.Check(name, false, nil, s); err != nil {
				t.Fatalf("keeping the existing signature %q: %v", spec, err)
			}
		}
	}
}
