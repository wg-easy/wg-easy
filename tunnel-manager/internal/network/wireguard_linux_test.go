package network_test

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jipok/wgctrl-go"
	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/api"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
)

// Each side has a separate routing table. The only path between the tunnel
// addresses is encrypted UDP over the veth pair.
func TestWireGuardPeerTraffic(t *testing.T) {
	for _, kind := range []string{"wireguard", "amneziawg"} {
		t.Run(kind, func(t *testing.T) { testPeerTraffic(t, kind) })
	}
}

func testPeerTraffic(t *testing.T, kind string) {
	enterNetworkNamespace(t)
	serverNS, err := netns.Get()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, &serverNS)
	clientNS, err := netns.New()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, &clientNS)
	use := func(ns netns.NsHandle) {
		t.Helper()
		if err := netns.Set(ns); err != nil {
			t.Fatal(err)
		}
	}
	use(serverNS)
	veth := netlink.NewVeth(netlink.LinkAttrs{Name: "server-lan"})
	veth.PeerName, veth.PeerNamespace = "client-lan", netlink.NsFd(clientNS)
	if err := netlink.LinkAdd(veth); err != nil {
		t.Fatal(err)
	}
	start := func(dir, name, lan, ipv4Address, ipv6Address, gateway string) *network.Manager {
		t.Helper()
		loopback, err := netlink.LinkByName("lo")
		if err != nil {
			t.Fatal(err)
		}
		if err := netlink.LinkSetUp(loopback); err != nil {
			t.Fatal(err)
		}
		link, err := netlink.LinkByName(lan)
		if err != nil {
			t.Fatal(err)
		}
		if err := netlink.LinkSetUp(link); err != nil {
			t.Fatal(err)
		}
		for _, address := range []string{ipv4Address, ipv6Address} {
			addr, err := netlink.ParseAddr(address)
			if err != nil {
				t.Fatal(err)
			}
			addr.Flags = unix.IFA_F_NODAD
			if err := netlink.AddrAdd(link, addr); err != nil {
				t.Fatal(err)
			}
		}
		m := network.NewManager(dir)
		s := testStartup(t)
		s.Network.IPv4CIDR = gateway
		if _, err := m.StartTunnel(name, kind, s); err != nil {
			closeTestResource(t, m)
			if errors.Is(err, unix.EOPNOTSUPP) {
				t.Skipf("requires kernel %s", kind)
			}
			t.Fatal(err)
		}
		return m
	}
	closeManager := func(ns netns.NsHandle, m *network.Manager) {
		use(ns)
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	}
	// Network namespaces share the filesystem containing the public UAPI sockets.
	serverName, clientName := "wgs"+rand.Text()[:10], "wgc"+rand.Text()[:10]
	serverDir := t.TempDir()
	server := start(serverDir, serverName, "server-lan", "192.0.2.1/24", "fe80::1/64", "10.8.0.1/24")
	defer func() { closeManager(serverNS, server) }()
	use(clientNS)
	client := start(t.TempDir(), clientName, "client-lan", "192.0.2.2/24", "fe80::2/64", "10.8.0.2/24")
	defer closeManager(clientNS, client)

	serverKey, clientKey, psk := testKey(t), testKey(t), testKey(t).String()
	serverSettings := &vpn.DeviceSettings{PrivateKey: serverKey.String(), ListenPort: 51820}
	clientSettings := &vpn.DeviceSettings{PrivateKey: clientKey.String(), ListenPort: 51821}
	use(serverNS)
	reader, err := wgctrl.New()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, reader)
	read := func() *wgtypes.Device {
		t.Helper()
		d, err := reader.Device(serverName)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if kind == "amneziawg" {
		settings := amneziaTrafficSettings(read().AmneziaVersion, testKey(t))
		serverSettings.Amnezia, clientSettings.Amnezia = settings, settings
	}
	use(clientNS)
	serverPeer := vpn.Peer{PublicKey: serverKey.PublicKey().String(), PreSharedKey: &psk, Endpoint: new("192.0.2.1:51820"), AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.8.0.1/32")}}
	if kind == vpn.AmneziaWG {
		// An unscoped first handshake would follow the more-specific route to
		// this unrelated interface. The server has no learned endpoint yet.
		runCommand(t, "ip", "link", "add", "other-lan", "type", "dummy")
		runCommand(t, "ip", "link", "set", "other-lan", "up")
		runCommand(t, "ip", "-6", "route", "add", "fe80::1/128", "dev", "other-lan")
		serverPeer.Endpoint = new("[fe80::1%client-lan]:51820")
	}
	clientPeer := vpn.Peer{PublicKey: clientKey.PublicKey().String(), PreSharedKey: &psk, AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.8.0.2/32"), netip.MustParsePrefix("fd00::2/128")}}
	apply := func(m *network.Manager, settings *vpn.DeviceSettings, peers []vpn.Peer) {
		t.Helper()
		name := serverName
		if m == client {
			name = clientName
		}
		if restart, err := vpn.ApplySaved(t.Context(), m, name, *settings, peers, nil, nil); err != nil || restart {
			t.Fatalf("apply %s: restart %t, error %v", name, restart, err)
		}
	}
	apply(client, clientSettings, []vpn.Peer{serverPeer})
	use(serverNS)
	second := vpn.Peer{PublicKey: testKey(t).PublicKey().String(), AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.8.0.3/32")}}
	apply(server, serverSettings, []vpn.Peer{clientPeer, second})
	stats, err := server.PeerStats(serverName)
	if err != nil || len(stats) != 2 {
		t.Fatalf("initial peer stats: %v, %v", stats, err)
	}
	for _, p := range stats {
		if p.Endpoint != nil || p.LatestHandshakeAt != nil || p.TransferRx != 0 || p.TransferTx != 0 {
			t.Fatalf("unexpected stats before first handshake: %+v", p)
		}
	}
	if len(read().Peers) != 2 {
		t.Fatal("expected both peers from the initial apply")
	}
	if _, err := vpn.ApplySaved(t.Context(), server, serverName, *serverSettings, nil, nil, nil); err == nil || len(read().Peers) != 2 {
		t.Fatal("a missing snapshot must leave both peers intact")
	}
	malformed := vpn.Peer{PublicKey: "invalid"}
	if _, err := vpn.ApplySaved(t.Context(), server, serverName, *serverSettings, []vpn.Peer{malformed, clientPeer}, nil, nil); err == nil || !strings.Contains(err.Error(), "public key") {
		t.Fatalf("expected a public key validation error, got %v", err)
	}
	if peers := read().Peers; len(peers) != 1 || peers[0].PublicKey != clientKey.PublicKey() {
		t.Fatal("expected only the enabled client to remain after revocation")
	}
	if _, err := vpn.ApplySaved(t.Context(), network.NewManager(t.TempDir()), serverName, *serverSettings, []vpn.Peer{}, nil, nil); err == nil {
		t.Fatal("a foreign manager was allowed to revoke peers")
	}
	use(clientNS)
	if err := tunnelPing(t, time.Now().Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	use(serverNS)
	if kind == vpn.WireGuard {
		s := testStartup(t)
		s.Device = serverSettings
		s.Clients = testClients(clientKey)
		s.Clients[0].PreSharedKey = &psk
		before, err := server.Status(serverName)
		if err != nil {
			t.Fatal(err)
		}
		s.MTU = before.MTU - 20
		network.FailNextMTUWrite(server)
		if err := server.ApplySettings(serverName, s); !errors.Is(err, unix.EINVAL) {
			t.Fatalf("expected rejected netlink MTU write: %v", err)
		}
		if got, err := server.Status(serverName); err != nil || got == nil || got.Index != before.Index || !got.Up || got.MTU != before.MTU {
			t.Fatalf("failed MTU save changed link: %+v (%v)", got, err)
		}
		use(clientNS)
		if err := tunnelPing(t, time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		use(serverNS)
		if err := server.ApplySettings(serverName, s); err != nil {
			t.Fatalf("retry MTU save: %v", err)
		}
		if got, err := server.Status(serverName); err != nil || got == nil || got.MTU != s.MTU {
			t.Fatalf("retry did not apply MTU: %+v (%v)", got, err)
		}
	}
	before := read()
	if before.ListenPort != 51820 || len(before.Peers) != 1 || before.Peers[0].LastHandshakeTime.IsZero() {
		t.Fatal("expected an active handshake on the configured device")
	}
	if s := serverSettings.Amnezia; s != nil {
		if before.Jc != *s.Jc || before.S1 != *s.S1 || before.H1.String() != *s.H1 {
			t.Fatal("kernel did not retain the requested AmneziaWG headers and padding")
		}
		if s.I1 != nil && (before.S4 != *s.S4 || before.I1 != *s.I1) {
			t.Fatal("kernel did not retain the requested AmneziaWG custom packet")
		}
		if s.HeaderProtectionKey != nil && (before.HeaderProtectionKey == nil || wgtypes.Key(*before.HeaderProtectionKey).String() != *s.HeaderProtectionKey ||
			before.RekeyTimeout == nil || before.RekeyTimeout.String() != *s.RekeyTimeout) {
			t.Fatal("kernel did not retain the requested AmneziaWG key and timing range")
		}
		if s.RandomTrailers != nil && !before.RandomTrailers {
			t.Fatal("kernel did not enable AmneziaWG random trailers")
		}
	}
	apply(server, serverSettings, []vpn.Peer{clientPeer})
	after := read()
	if len(after.Peers) != 1 || !after.Peers[0].LastHandshakeTime.Equal(before.Peers[0].LastHandshakeTime) ||
		after.Peers[0].ReceiveBytes < before.Peers[0].ReceiveBytes || after.Peers[0].Endpoint.String() != before.Peers[0].Endpoint.String() {
		t.Fatal("reapplying peers disturbed the live session")
	}
	// Rotate and clear credentials and move site prefixes without rebuilding
	// the device. Include a mapped IPv6 prefix with its full 128-bit mask.
	clientPeer.PreSharedKey = new(testKey(t).String())
	site := netip.MustParsePrefix("::ffff:198.51.100.7/120")
	clientPeer.AllowedIPs = []netip.Prefix{netip.MustParsePrefix("10.8.0.2/32"), netip.MustParsePrefix("::ffff:192.0.2.7/128"), site}
	apply(server, serverSettings, []vpn.Peer{clientPeer})
	edited := read().Peers[0]
	if edited.PresharedKey.String() != *clientPeer.PreSharedKey || len(edited.AllowedIPs) != len(clientPeer.AllowedIPs) {
		t.Fatal("peer key or allowed IP edit was lost")
	}
	mapped := false
	for _, ip := range edited.AllowedIPs {
		bits, size := ip.Mask.Size()
		mapped = mapped || (size == 128 && bits == 128 && ip.IP.Equal(net.IPv4(192, 0, 2, 7)))
	}
	if !mapped {
		t.Fatal("mapped allowed IP lost its IPv6 family")
	}
	verified, err := vpn.VerifiedSources(server, serverName, []vpn.Peer{clientPeer})
	if err != nil || !verified.ForPeer(clientPeer.PublicKey)(site) {
		t.Fatalf("could not verify ownership of %s: %v", site, err)
	}
	clientPeer.PreSharedKey = nil
	serverPeer.PreSharedKey = nil
	serverPeer.Endpoint = new("[fe80::1%client-lan]:51820")
	apply(server, serverSettings, []vpn.Peer{clientPeer})
	if read().Peers[0].PresharedKey != (wgtypes.Key{}) {
		t.Fatal("cleared preshared key is still active")
	}
	use(clientNS)
	apply(client, clientSettings, []vpn.Peer{serverPeer})
	var reply bytes.Buffer
	statsRequest := fmt.Sprintf(`{"id":1,"method":"tunnel.peerStats","params":{"name":%q}}`, clientName)
	if err := api.Serve(io.NopCloser(strings.NewReader(statsRequest)), &reply, client); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(&reply)
	// Reject unexpected peer fields, including any secret from the device dump.
	var envelope struct {
		ID    uint64 `json:"id"`
		Peers []struct {
			PublicKey         string  `json:"publicKey"`
			Endpoint          *string `json:"endpoint"`
			LatestHandshakeAt *int64  `json:"latestHandshakeAt"`
			TransferRx        uint64  `json:"transferRx"`
			TransferTx        uint64  `json:"transferTx"`
		} `json:"result"`
	}
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Peers) != 1 || envelope.Peers[0].PublicKey != serverPeer.PublicKey ||
		envelope.Peers[0].Endpoint == nil || *envelope.Peers[0].Endpoint != *serverPeer.Endpoint {
		t.Fatal("peer stats lost the scoped IPv6 endpoint")
	}
	if before.Type == wgtypes.Userspace {
		d, err := reader.Device(clientName)
		if err != nil || len(d.Peers) != 1 || d.Peers[0].Endpoint == nil || d.Peers[0].Endpoint.String() != *serverPeer.Endpoint {
			t.Fatalf("userspace did not retain the scoped endpoint (%v)", err)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := tunnelPing(t, time.Now().Add(time.Second))
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) || time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	use(serverNS)
	if endpoint := read().Peers[0].Endpoint; endpoint == nil || !endpoint.IP.IsLinkLocalUnicast() {
		t.Fatal("did not receive the ping over the scoped IPv6 endpoint")
	}
	broken := vpn.Peer{PublicKey: testKey(t).PublicKey().String(), Endpoint: new("missing.invalid.:51820"), AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.8.0.3/32")}}
	if _, err := vpn.ApplySaved(t.Context(), server, serverName, *serverSettings, []vpn.Peer{broken}, nil, nil); err == nil || !strings.Contains(err.Error(), "resolve endpoint") {
		t.Fatalf("expected endpoint lookup failure, got %v", err)
	}
	if len(read().Peers) != 0 {
		t.Fatal("unrelated DNS failure prevented revocation")
	}
	use(clientNS)
	if err := tunnelPing(t, time.Now().Add(300*time.Millisecond)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("ping after revocation: got %v, want timeout", err)
	}
	use(serverNS)
	if before.Type == wgtypes.Userspace {
		old, err := server.Status(serverName)
		if err != nil {
			t.Fatal(err)
		}
		signalUserspaceDaemon(t, kind, serverName, unix.SIGKILL)
		// Even with no pending Node requests, daemon death ends the session.
		in, out := io.Pipe()
		defer closeTestResource(t, out)
		timeout := time.AfterFunc(5*time.Second, func() { _ = out.Close() })
		err = api.Serve(in, io.Discard, server)
		if !timeout.Stop() {
			t.Fatal("timed out waiting for daemon death to end the idle IPC session")
		}
		if err == nil {
			t.Fatal("daemon crash did not terminate the idle IPC session")
		}
		if err := server.Close(); err != nil {
			t.Fatal(err)
		}
		if status, err := server.Status(serverName); err != nil || status != nil {
			t.Fatalf("crash teardown left interface %+v (%v)", status, err)
		}
		server = network.NewManager(serverDir)
		next, err := server.StartTunnel(serverName, kind, testStartup(t))
		if err != nil {
			t.Fatal(err)
		}
		if next.Index == old.Index {
			t.Fatal("crash reused the old interface")
		}
		freshKey := testKey(t)
		serverSettings.PrivateKey = freshKey.String()
		serverPeer.PublicKey = freshKey.PublicKey().String()
		serverSettings.ListenPort = 51900
		apply(server, serverSettings, []vpn.Peer{clientPeer})
		use(clientNS)
		serverPeer.Endpoint = new("192.0.2.1:51900")
		apply(client, clientSettings, []vpn.Peer{serverPeer})
		if err := tunnelPing(t, time.Now().Add(10*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDaemonReadiness(t *testing.T) {
	for _, kind := range []string{vpn.WireGuard, vpn.AmneziaWG} {
		t.Run(kind, func(t *testing.T) {
			enterNetworkNamespace(t)
			m := testManager(t, t.TempDir())
			name := "wgr" + rand.Text()[:10]
			if _, err := m.StartTunnel(name, kind, testStartup(t)); err != nil {
				t.Fatal(err)
			}
			if !m.Ready(name) {
				t.Fatal("started tunnel is not ready")
			}
			control, err := m.WireGuardControl(name)
			if err != nil {
				t.Fatal(err)
			}
			if want := os.Getenv("E2E_WG_DRIVER"); kind == vpn.WireGuard && want != "" {
				driver := "kernel"
				if control.Userspace {
					driver = "userspace"
				}
				if driver != want {
					t.Fatalf("running WireGuard driver %s, expected %s", driver, want)
				}
			}
			if !control.Userspace {
				t.Skip("requires a userspace daemon")
			}
			signalUserspaceDaemon(t, kind, name, unix.SIGSTOP)
			start := time.Now()
			ready := m.Ready(name)
			elapsed := time.Since(start)
			signalUserspaceDaemon(t, kind, name, unix.SIGCONT)
			if ready {
				t.Fatal("suspended daemon reported ready")
			}
			if elapsed >= 4*time.Second {
				t.Fatalf("readiness took %v, exceeding the container health check deadline", elapsed)
			}
			if !m.Ready(name) {
				t.Fatal("resumed daemon did not recover readiness")
			}
		})
	}
}

// Only signal the foreground child started by this test's locked OS thread.
func signalUserspaceDaemon(t *testing.T, kind, name string, signal unix.Signal) {
	t.Helper()
	children, err := os.ReadFile("/proc/thread-self/children")
	if err != nil {
		t.Fatal(err)
	}
	executable := cmp.Or(os.Getenv("WG_QUICK_USERSPACE_IMPLEMENTATION"), kind+"-go")
	for child := range strings.FieldsSeq(string(children)) {
		args, err := os.ReadFile(filepath.Join("/proc", child, "cmdline"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(args, []byte(executable+"\x00-f\x00"+name+"\x00")) {
			continue
		}
		pid, err := strconv.Atoi(child)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Kill(pid, signal); err != nil {
			t.Fatal(err)
		}
		if signal == unix.SIGSTOP {
			// A running UAPI handler can reply before the stop takes effect.
			if err := unix.Waitid(unix.P_PID, pid, nil, unix.WSTOPPED, nil); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	t.Fatal("could not find the supervised daemon")
}

func amneziaTrafficSettings(version wgtypes.AmneziaVersion, key wgtypes.Key) *vpn.AmneziaSettings {
	s := &vpn.AmneziaSettings{
		Jc: new(2), Jmin: new(32), Jmax: new(64),
		S1: new(16), S2: new(24),
		H1: new("100"), H2: new("200"), H3: new("300"), H4: new("400"),
	}
	if version >= wgtypes.AWG20 {
		s.H1, s.H4 = new("100-110"), new("400-410")
		s.PacketFormats = map[string][]string{"I1": {"kernel", "modern", "legacy15", "legacy20"}}
		s.S3, s.S4, s.I1 = new(32), new(20), new("<b 0x0102>")
	}
	if version >= wgtypes.AWG30 {
		s.HeaderProtectionKey = new(key.String())
		s.ContentPaddingAddition = new("1-8")
		s.RekeyAfterTime, s.RekeyTimeout = new("100-120"), new("4-6")
		s.RejectAfterTime, s.KeepaliveTimeout = new("160-180"), new("10")
		s.MaxHandshakeAttempts = new("15-18")
	}
	if version >= wgtypes.AWG31 {
		s.RandomTrailers, s.DisableCookies = new(true), new(false)
	}
	return s
}

func tunnelPing(t *testing.T, deadline time.Time) error {
	t.Helper()
	conn, err := icmp.ListenPacket("ip4:icmp", "10.8.0.2")
	if err != nil {
		return err
	}
	defer closeTestResource(t, conn)
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	echo := &icmp.Echo{ID: 42, Seq: 1, Data: []byte("wg-easy")}
	b, err := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: echo}).Marshal(nil)
	if err != nil {
		return err
	}
	if _, err := conn.WriteTo(b, &net.IPAddr{IP: net.IPv4(10, 8, 0, 1)}); err != nil {
		return err
	}
	buf := make([]byte, 1500)
	n, src, err := conn.ReadFrom(buf)
	if err != nil {
		return err
	}
	reply, err := icmp.ParseMessage(1, buf[:n])
	if err != nil {
		return err
	}
	got, ok := reply.Body.(*icmp.Echo)
	if !ok || reply.Type != ipv4.ICMPTypeEchoReply || src.String() != "10.8.0.1" || got.ID != echo.ID || got.Seq != echo.Seq || !bytes.Equal(got.Data, echo.Data) {
		return fmt.Errorf("unexpected ICMP reply from %s", src)
	}
	return nil
}
