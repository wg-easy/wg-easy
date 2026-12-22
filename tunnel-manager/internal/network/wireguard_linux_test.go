//go:build !simhost

package network_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Jipok/wgctrl-go"
	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/api"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/supervisor"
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

func TestUserspaceGlobalEndpointAfterZoneDisappears(t *testing.T) {
	for _, kind := range []string{vpn.WireGuard, vpn.AmneziaWG} {
		t.Run(kind, func(t *testing.T) {
			enterNetworkNamespace(t)
			runCommand(t, "ip", "link", "set", "lo", "up")
			runCommand(t, "ip", "-6", "addr", "add", "2001:db8::2/128", "dev", "lo", "nodad")
			runCommand(t, "ip", "link", "add", "old-wan", "type", "dummy")
			dir := t.TempDir()
			m := testManager(t, dir)
			const name = "wg-old-zone"
			const endpoint = "[2001:db8::2%old-wan]:51821"
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			s.Clients[0].ServerEndpoint = new(endpoint)
			if _, err := network.StartUserspaceForTest(m, name, kind, s); err != nil {
				t.Fatal(err)
			}
			runCommand(t, "ip", "link", "del", "old-wan")
			if err := m.ApplySettings(name, s); err != nil {
				t.Errorf("applying saved endpoint after the zone disappeared: %v", err)
			}
			if err := m.Stop(name); err != nil {
				t.Fatal(err)
			}
			if _, err := network.StartUserspaceForTest(m, name, kind, s); err != nil {
				t.Fatalf("starting with saved endpoint after the zone disappeared: %v", err)
			}
			if file, err := os.ReadFile(filepath.Join(dir, name+".conf")); err != nil || !bytes.Contains(file, []byte("Endpoint = "+endpoint+"\n")) {
				t.Fatalf("saved zone missing from exported configuration: %v", err)
			}
			peers, err := m.PeerStats(t.Context(), name)
			if err != nil || len(peers) != 1 || peers[0].PublicKey.String() != s.Clients[0].PublicKey || peers[0].Endpoint == nil || peers[0].Endpoint.String() != endpoint {
				t.Fatalf("daemon endpoint after cold start: %+v (%v)", peers, err)
			}

			outer, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.ParseIP("2001:db8::2"), Port: 51821})
			if err != nil {
				t.Fatal(err)
			}
			defer closeTestResource(t, outer)
			inner, err := net.Dial("udp4", "10.8.0.2:19000")
			if err != nil {
				t.Fatal(err)
			}
			defer closeTestResource(t, inner)
			if _, err := inner.Write([]byte("start handshake")); err != nil {
				t.Fatal(err)
			}
			if err := outer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			var packet [2048]byte
			n, src, err := outer.ReadFromUDPAddrPort(packet[:])
			if err != nil || n == 0 || src.Port() != s.Device.ListenPort {
				t.Fatalf("received %d bytes from %v on the host route: %v", n, src, err)
			}

			// A link-local endpoint still requires driver-specific scope handling.
			s.Clients[0].ServerEndpoint = new("[fe80::2%lo]:51821")
			err = m.ApplySettings(name, s)
			if kind == vpn.AmneziaWG {
				if err == nil || !strings.Contains(err.Error(), "interface zone") {
					t.Fatalf("AmneziaWG link-local scope: %v", err)
				}
			} else if err != nil {
				t.Fatalf("WireGuard link-local scope: %v", err)
			}
		})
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
		// The test assigns its own link-local source. A second, generated
		// address can win source selection once duplicate detection finishes.
		if kind == vpn.WireGuard {
			runCommand(t, "ip", "link", "set", lan, "addrgenmode", "none")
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
	serverIPv6, clientIPv6 := "fe80::1", "fe80::2"
	ipv6Endpoint := "[fe80::1%client-lan]:51820"
	if kind == vpn.AmneziaWG {
		serverIPv6, clientIPv6 = "fd42::1", "fd42::2"
		ipv6Endpoint = "[fd42::1]:51820"
	}
	serverDir := t.TempDir()
	server := start(serverDir, serverName, "server-lan", "192.0.2.1/24", serverIPv6+"/64", "10.8.0.1/24")
	defer func() { closeManager(serverNS, server) }()
	use(clientNS)
	client := start(t.TempDir(), clientName, "client-lan", "192.0.2.2/24", clientIPv6+"/64", "10.8.0.2/24")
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
		settings := amneziaTrafficSettings(amneziaVersion(read()), testKey(t))
		serverSettings.Amnezia, clientSettings.Amnezia = settings, settings
	}
	use(clientNS)
	serverPeer := vpn.Peer{PublicKey: serverKey.PublicKey().String(), PreSharedKey: &psk, Endpoint: new("192.0.2.1:51820"), AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.8.0.1/32")}}
	clientPeer := vpn.Peer{PublicKey: clientKey.PublicKey().String(), PreSharedKey: &psk, AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.8.0.2/32"), netip.MustParsePrefix("fd00::2/128")}}
	apply := func(m *network.Manager, settings *vpn.DeviceSettings, peers []vpn.Peer) {
		t.Helper()
		name := serverName
		if m == client {
			name = clientName
		}
		if restart, err := vpn.ApplySaved(t.Context(), m, name, *settings, peers, nil); err != nil || restart {
			t.Fatalf("apply %s: restart %t, error %v", name, restart, err)
		}
	}
	apply(client, clientSettings, []vpn.Peer{serverPeer})
	use(serverNS)
	second := vpn.Peer{PublicKey: testKey(t).PublicKey().String(), AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.8.0.3/32")}}
	apply(server, serverSettings, []vpn.Peer{clientPeer, second})
	stats, err := server.PeerStats(t.Context(), serverName)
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
	if _, err := vpn.ApplySaved(t.Context(), server, serverName, *serverSettings, nil, nil); err == nil || len(read().Peers) != 2 {
		t.Fatal("a missing snapshot must leave both peers intact")
	}
	malformed := vpn.Peer{PublicKey: "invalid"}
	if _, err := vpn.ApplySaved(t.Context(), server, serverName, *serverSettings, []vpn.Peer{malformed, clientPeer}, nil); err == nil || !strings.Contains(err.Error(), "public key") {
		t.Fatalf("expected a public key validation error, got %v", err)
	}
	if peers := read().Peers; len(peers) != 1 || peers[0].PublicKey != clientKey.PublicKey() {
		t.Fatal("expected only the enabled client to remain after revocation")
	}
	if _, err := vpn.ApplySaved(t.Context(), network.NewManager(t.TempDir()), serverName, *serverSettings, []vpn.Peer{}, nil); err == nil {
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
	verified, err := vpn.VerifiedSources(t.Context(), server, serverName, []vpn.Peer{clientPeer})
	if err != nil || !verified.ForPeer(clientPeer.PublicKey)(site) {
		t.Fatalf("could not verify ownership of %s: %v", site, err)
	}
	clientPeer.PreSharedKey = nil
	serverPeer.PreSharedKey = nil
	serverPeer.Endpoint = &ipv6Endpoint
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
		t.Fatal("peer stats lost the configured IPv6 endpoint")
	}
	if before.Type == wgtypes.Userspace {
		d, err := reader.Device(clientName)
		if err != nil || len(d.Peers) != 1 || d.Peers[0].Endpoint == nil || d.Peers[0].Endpoint.String() != *serverPeer.Endpoint {
			t.Fatalf("userspace did not retain the configured endpoint (%v)", err)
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
	if endpoint := read().Peers[0].Endpoint; endpoint == nil || !endpoint.IP.Equal(net.ParseIP(clientIPv6)) {
		t.Fatalf("unexpected source for the IPv6 endpoint: got %v, want %s", endpoint, clientIPv6)
	}
	broken := vpn.Peer{PublicKey: testKey(t).PublicKey().String(), Endpoint: new("missing.invalid.:51820"), AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.8.0.3/32")}}
	if _, err := vpn.ApplySaved(t.Context(), server, serverName, *serverSettings, []vpn.Peer{broken}, nil); err == nil || !strings.Contains(err.Error(), "resolve endpoint") {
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
			if !m.Ready(t.Context(), name) {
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
			ready := m.Ready(t.Context(), name)
			elapsed := time.Since(start)
			signalUserspaceDaemon(t, kind, name, unix.SIGCONT)
			if ready {
				t.Fatal("suspended daemon reported ready")
			}
			if elapsed >= 4*time.Second {
				t.Fatalf("readiness took %v, exceeding the container health check deadline", elapsed)
			}
			if !m.Ready(t.Context(), name) {
				t.Fatal("resumed daemon did not recover readiness")
			}
			// A previously opened device redials for subsequent updates.
			device, err := control.Open(t.Context(), name)
			if err != nil {
				t.Fatal(err)
			}
			defer device.Release()
			private := vpn.UserspaceSocketPath(kind, control.Name)
			if err := os.Rename(private, private+".owned"); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.Rename(private+".owned", private); err != nil {
					t.Error(err)
				}
			}()
			if err := os.WriteFile(private, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if m.Ready(t.Context(), name) {
				t.Fatal("ready with a replaced control socket")
			}
			_, statsErr := m.PeerStats(t.Context(), name)
			for _, err := range []error{statsErr, device.SetMark(uint32(device.FirewallMark) ^ 1)} {
				if err == nil || !strings.Contains(err.Error(), "device ownership changed") {
					t.Errorf("replaced control socket: %v", err)
				}
			}
		})
	}
}

func startPreparedDriver(t *testing.T, m *network.Manager, name, kind string, s network.Startup) *network.Status {
	t.Helper()
	ticket, err := m.PrepareStart(name, kind, false, false, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	link, err := m.Activate(name, kind, ticket)
	if err != nil {
		t.Fatal(err)
	}
	return link
}

func TestRestartRechecksUserspaceExecutable(t *testing.T) {
	if os.Getenv("WG_TEST_UNSUPPORTED_AWG") != "" {
		// Answer the supervisor's probe like a daemon with no default H1.
		listener, err := net.FileListener(os.NewFile(4, "uapi"))
		if err != nil {
			t.Fatal(err)
		}
		defer closeTestResource(t, listener)
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer closeTestResource(t, conn)
		var request [7]byte
		if _, err := io.ReadFull(conn, request[:]); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(conn, "errno=0\n\n"); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, kind := range []string{vpn.WireGuard, vpn.AmneziaWG} {
		t.Run(kind, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-driver-check"
			path, err := exec.LookPath(supervisor.Executable(kind))
			if err != nil {
				if kind == vpn.WireGuard && os.Getenv("E2E_WG_DRIVER") == "userspace" {
					t.Fatal(err)
				}
				t.Skipf("requires the userspace executable: %v", err)
			}
			original, err := filepath.Abs(path)
			if err != nil {
				t.Fatal(err)
			}
			binary := filepath.Join(t.TempDir(), "vpn-daemon")
			if err := os.Symlink(original, binary); err != nil {
				t.Fatal(err)
			}
			t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", binary)
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			link := startPreparedDriver(t, m, name, kind, s)
			control, err := m.WireGuardControl(name)
			if err != nil {
				t.Fatal(err)
			}
			if !control.Userspace {
				if kind == vpn.WireGuard && os.Getenv("E2E_WG_DRIVER") == "userspace" {
					t.Fatal("expected the userspace WireGuard driver")
				}
				t.Skip("requires a serving userspace daemon")
			}
			if _, err := m.PrepareRestart(name, nil, s); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(binary); err != nil {
				t.Fatal(err)
			}
			if err := m.Recover(name, true); !errors.Is(err, network.ErrRestartRejected) || !strings.Contains(err.Error(), binary) {
				t.Fatalf("recovery after the prepared executable disappeared: %v", err)
			}
			if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), binary) {
				t.Fatalf("preparing a replacement with a missing executable: %v", err)
			}
			if current, err := m.Status(name); err != nil || current == nil || current.Index != link.Index || !current.Up || !m.Ready(t.Context(), name) {
				t.Fatalf("serving tunnel after rejected restart: %+v (%v)", current, err)
			}
			if peers, err := m.PeerStats(t.Context(), name); err != nil || len(peers) != 1 || peers[0].PublicKey.String() != s.Clients[0].PublicKey {
				t.Fatalf("serving peers after rejected restart: %+v (%v)", peers, err)
			}
			if kind == vpn.AmneziaWG {
				testBinary, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("WG_TEST_UNSUPPORTED_AWG", testBinary)
				script := "#!/bin/sh\nexec \"$WG_TEST_UNSUPPORTED_AWG\" -test.run=^TestRestartRechecksUserspaceExecutable$\n"
				if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, vpn.ErrAmneziaSettings) || !strings.Contains(err.Error(), "upgrade") || !strings.Contains(err.Error(), "amneziawg-go") {
					t.Fatalf("unsupported AmneziaWG daemon needs an upgrade instruction: %v", err)
				}
				if current, err := m.Status(name); err != nil || current == nil || current.Index != link.Index || !m.Ready(t.Context(), name) {
					t.Fatalf("original daemon after rejected upgrade: %+v (%v)", current, err)
				}
				if err := os.Remove(binary); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(original, binary); err != nil {
				t.Fatal(err)
			}
			if _, err := m.PrepareRestart(name, nil, s); err != nil {
				t.Fatalf("preparing a replacement with the restored executable: %v", err)
			}
			t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", "/bin/false")
			if err := m.Recover(name, true); !errors.Is(err, network.ErrRestartRejected) {
				t.Fatalf("recovery accepted a different executable that cannot serve UAPI: %v", err)
			}
			if !m.Ready(t.Context(), name) {
				t.Fatal("serving daemon lost readiness after the replacement executable changed")
			}
			// Even a working executable at a different inode needs a fresh
			// preparation. Recovery must not silently change a selected driver.
			t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", binary)
			if _, err := m.PrepareRestart(name, nil, s); err != nil {
				t.Fatal(err)
			}
			if kind == vpn.AmneziaWG {
				s.Device.Amnezia = &vpn.AmneziaSettings{
					H1: new("10-12"), I3: new("<dz 2>"), PacketFormats: map[string][]string{"I3": {"modern"}},
				}
			}
			copyPath := filepath.Join(t.TempDir(), "replacement")
			runCommand(t, "cp", original, copyPath)
			t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", copyPath)
			if err := m.Recover(name, true); !errors.Is(err, network.ErrRestartRejected) {
				t.Fatalf("recovery switched to a different executable: %v", err)
			}
			if current, err := m.Status(name); err != nil || current == nil || current.Index != link.Index || !m.Ready(t.Context(), name) {
				t.Fatalf("original daemon after rejected switch: %+v (%v)", current, err)
			}
			ticket, err := m.PrepareStart(name, kind, true, true, nil, s)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.Activate(name, kind, ticket); err != nil {
				t.Fatal(err)
			}
			if control, err := m.WireGuardControl(name); err != nil || !control.Userspace || !m.Ready(t.Context(), name) {
				t.Fatalf("new userspace driver: %+v (%v)", control, err)
			}
			if kind == vpn.AmneziaWG {
				device, err := vpn.OpenDevice(t.Context(), m, name)
				if err != nil {
					t.Fatal(err)
				}
				defer device.Release()
				if device.H1.String() != "10-12" || device.I3 != "<dz 2>" {
					t.Fatalf("replacement lost H1 or I3: %v, %q", device.H1, device.I3)
				}
			}
		})
	}
}

func TestReplacementProbeRecoversRefusedSocket(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-probe-test"
	kind, original := userspaceReplacement(t)
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.Hooks.PreDown = "true"
	serving := startPreparedDriver(t, m, name, kind, s)
	control, err := m.WireGuardControl(name)
	if err != nil || !control.Userspace {
		t.Fatalf("serving driver: %+v (%v)", control, err)
	}

	// A different executable needs a real probe before PreDown can run.
	candidate := filepath.Join(t.TempDir(), "candidate")
	runCommand(t, "cp", original, candidate)
	t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", candidate)
	probe := "wgp" + strings.TrimPrefix(control.Name, ":gt")
	private := vpn.UserspaceSocketPath(kind, ":"+probe[1:])
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: private, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	inode, err := os.Lstat(private)
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	t.Cleanup(func() {
		if info, err := os.Lstat(private); err == nil && os.SameFile(inode, info) {
			if err := os.Remove(private); err != nil {
				t.Error(err)
			}
		}
	})
	if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), private+" is still active") {
		t.Fatalf("expected live probe socket rejection: %v", err)
	}
	if info, err := os.Lstat(private); err != nil || !os.SameFile(inode, info) {
		t.Fatalf("lost foreign socket: %v", err)
	}
	if current, err := m.Status(name); err != nil || current == nil || current.Index != serving.Index || !m.Ready(t.Context(), name) {
		t.Fatalf("serving generation after rejection: %+v (%v)", current, err)
	}

	// The same generated slot becomes recoverable when its listener exits.
	closeTestResource(t, listener)
	proposal, err := m.PrepareRestart(name, nil, s)
	if err != nil || proposal == nil {
		t.Fatalf("replacement with a refused probe socket: %v", err)
	}
	if err := m.Recover(name, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Activate(name, kind, proposal.Ticket); err != nil {
		t.Fatal(err)
	}
	if live, err := m.Status(probe); err != nil || live != nil {
		t.Fatalf("leaked probe interface: %+v (%v)", live, err)
	}
	if _, err := os.Lstat(private); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("leaked probe control: %v", err)
	}
	if peers, err := m.PeerStats(t.Context(), name); err != nil || len(peers) != 1 || peers[0].PublicKey.String() != s.Clients[0].PublicKey {
		t.Fatalf("replacement peer: %v", err)
	}
}

func TestRecoverInterruptedReplacementProbe(t *testing.T) {
	const name = "wg-probe-test"
	if dir := os.Getenv("WG_TEST_PROBE_DIR"); dir != "" {
		m := network.NewManager(dir)
		s := testStartup(t)
		startPreparedDriver(t, m, name, os.Getenv("WG_TEST_PROBE_KIND"), s)
		// The candidate inherits the probe TUN and the published listener.
		// Kill the manager before it can read the candidate's capabilities.
		candidate := filepath.Join(dir, "replacement")
		if err := os.WriteFile(candidate, []byte("#!/bin/sh\necho \"$2\" > \"$WG_TEST_PROBE_DIR/probe-name\"\nkill -KILL \"$PPID\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", candidate)
		_, err := m.PrepareRestart(name, nil, s)
		t.Fatalf("replacement probe returned before manager death: %v", err)
	}

	for _, kind := range []string{vpn.WireGuard, vpn.AmneziaWG} {
		for _, publicState := range []string{"owned", "replaced"} {
			t.Run(kind+"/"+publicState, func(t *testing.T) {
				enterNetworkNamespace(t)
				if _, err := netlink.GenlFamilyGet(kind); err == nil {
					t.Skip("replacement selects the available kernel driver")
				}
				if _, err := exec.LookPath(supervisor.Executable(kind)); err != nil {
					t.Skipf("requires the %s userspace daemon: %v", kind, err)
				}
				checkRecoveredProbe(t, kind, publicState == "replaced")
			})
		}
	}
}

func checkRecoveredProbe(t *testing.T, kind string, replacePublic bool) {
	t.Helper()
	dir := t.TempDir()
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRecoverInterruptedReplacementProbe$")
	child.Env = append(os.Environ(), "WG_TEST_PROBE_DIR="+dir, "WG_TEST_PROBE_KIND="+kind)
	out, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected manager SIGKILL during replacement probe: %s (%v)", out, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "probe-name"))
	if err != nil {
		t.Fatal(err)
	}
	probe := strings.TrimSpace(string(data))
	private := vpn.UserspaceSocketPath(kind, ":"+probe[1:])
	public := filepath.Join(filepath.Dir(private), probe+".sock")
	publicInfo, err := os.Lstat(public)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(private); err != nil || info.Mode()&os.ModeSocket == 0 || !os.SameFile(info, publicInfo) {
		t.Fatalf("probe did not publish both socket names: %v", err)
	}
	if replacePublic {
		if err := os.Remove(public); err != nil {
			t.Fatal(err)
		}
		listener, err := net.Listen("unix", public)
		if err != nil {
			t.Fatal(err)
		}
		defer closeTestResource(t, listener)
	}
	m := testManager(t, dir)
	if err := m.Recover("wg-renamed", false); err != nil {
		t.Fatal(err)
	}
	if link, err := m.Status(probe); err != nil || link != nil {
		t.Fatalf("probe interface survived recovery: %+v (%v)", link, err)
	}
	if _, err := os.Lstat(private); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("private probe socket survived recovery: %v", err)
	}
	if replacePublic {
		conn, err := net.Dial("unix", public)
		if err != nil {
			t.Fatalf("recovery removed the replacement listener: %v", err)
		}
		closeTestResource(t, conn)
	} else if _, err := os.Lstat(public); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("public probe socket survived recovery: %v", err)
	}
}

func TestReplacementDriverAcceptsAvailableKernel(t *testing.T) {
	for _, kind := range []string{vpn.WireGuard, vpn.AmneziaWG} {
		t.Run(kind, func(t *testing.T) {
			enterNetworkNamespace(t)
			if _, err := netlink.GenlFamilyGet(kind); err != nil {
				t.Skipf("requires the %s kernel module: %v", kind, err)
			}
			if _, err := exec.LookPath(supervisor.Executable(kind)); err != nil {
				t.Skipf("requires a %s userspace daemon: %v", kind, err)
			}
			const name = "wg-driver-swap"
			runCommand(t, "ip", "link", "add", "wan", "type", "dummy")
			runCommand(t, "ip", "link", "set", "wan", "up")
			runCommand(t, "ip", "-6", "route", "add", "default", "dev", "wan")
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.MTU = 1400
			s.Clients = testClients(testKey(t))
			s.Hooks.PreDown, s.Hooks.PostDown = "true", "true"
			old, err := network.StartUserspaceForTest(m, name, kind, s)
			if err != nil {
				t.Fatal(err)
			}
			if kind == vpn.AmneziaWG {
				// This signature is accepted by the modern daemon alone. A running
				// copy on that daemon cannot confirm kernel compatibility.
				s.Device.Amnezia = &vpn.AmneziaSettings{I1: new("<dz 2>"), PacketFormats: map[string][]string{"I1": {"modern"}}}
				if err := m.ApplySettings(name, s); err != nil {
					t.Fatal(err)
				}
				if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, vpn.ErrPacketDescription) {
					t.Fatalf("kernel replacement accepted a userspace-only signature: %v", err)
				}
				s.Device.Amnezia = nil
				s.Clients[0].ServerEndpoint = new("[fe80::2%wan]:51821")
				if _, err := m.PrepareRestart(name, nil, s); err != nil {
					t.Fatalf("kernel replacement supports an AmneziaWG link-local scope: %v", err)
				}
			}
			// A kernel socket honors a global zone. The userspace sender ignores
			// it, including a zone that names the departing tunnel itself.
			s.Clients[0].ServerEndpoint = new("[2001:db8:5::99%" + name + "]:51821")
			if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, network.ErrRouteConflict) {
				t.Fatalf("kernel replacement accepted a departing scope: %v", err)
			}
			if link, err := m.Status(name); err != nil || link == nil || link.Index != old.Index || !m.Ready(t.Context(), name) {
				t.Fatalf("original daemon after rejected restart: %+v, %v", link, err)
			}
			if peers, err := m.PeerStats(t.Context(), name); err != nil || len(peers) != 1 || peers[0].PublicKey.String() != s.Clients[0].PublicKey {
				t.Fatalf("serving peers after rejected restart: %+v, %v", peers, err)
			}
			// This endpoint is inside the proposed pool. Only the replacement's
			// bound socket can rely on the uplink, including after both down hooks.
			t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", filepath.Join(t.TempDir(), "missing"))
			s.Network.IPv6CIDR = "2001:db8:5::/64"
			s.Clients[0].IPv6Address = "2001:db8:5::2"
			s.Clients[0].ServerEndpoint = new("[2001:db8:5::99%wan]:51821")
			proposal, err := m.PrepareRestart(name, nil, s)
			if err != nil {
				t.Fatalf("kernel replacement scoped to the uplink: %v", err)
			}
			if err := m.Recover(name, true); err != nil {
				t.Fatalf("kernel scope across down hooks: %v", err)
			}
			if _, err := m.Activate(name, kind, proposal.Ticket); err != nil {
				t.Fatal(err)
			}
			if control, err := m.WireGuardControl(name); err != nil || control.Userspace || !m.Ready(t.Context(), name) {
				t.Fatalf("replacement driver: %+v, %v", control, err)
			}
		})
	}
}

func leaveUserspaceForRecovery(t *testing.T, dir, name string, s network.Startup) string {
	t.Helper()
	original := testManager(t, dir)
	if _, err := network.StartUserspaceForTest(original, name, vpn.WireGuard, s); err != nil {
		t.Fatal(err)
	}
	control, err := original.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	session, disconnect := context.WithCancel(t.Context())
	disconnect()
	end := original.BeginSession(session)
	err = original.Close()
	end()
	if !errors.Is(err, hooks.ErrNotStarted) {
		t.Fatalf("interrupted shutdown = %v", err)
	}
	// The unfinished PreDown leaves the verified TUN and its daemon alive
	// after Close released the volume lease. Retire it with its creator.
	t.Cleanup(func() {
		if err := original.Stop(name); err != nil {
			t.Error(err)
		}
	})
	if link, err := netlink.LinkByName(name); err != nil || link.Attrs().Flags&net.FlagUp != 0 {
		t.Fatalf("interrupted PreDown did not suspend the userspace link: %v (%v)", link, err)
	}
	return vpn.UserspaceSocketPath(control.Kind, control.Name)
}

func restoreTestSocket(t *testing.T, path, suffix string) {
	t.Helper()
	t.Cleanup(func() {
		if err := os.Rename(path+suffix, path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	})
}

func TestInterruptedPreDownChecksInheritedSocket(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	name := "wgc" + rand.Text()[:10]
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	// A pending withdrawal can switch PostDown to a private snapshot.
	log, post := filepath.Join(dir, "effects"), filepath.Join(dir, "post.conf")
	output := hookPath(t, "HOOK_LOG", log)
	s.Hooks.PreDown = `ip link set "$INTERFACE" up
echo pre >> ` + output + `
mv "$WG_TEST_PRIVATE" "$WG_TEST_PRIVATE.original"
kill -KILL "$PPID"`
	s.Hooks.PostDown = `echo post >> ` + output + ` && cp "$CONFIG_FILE" ` + hookPath(t, "POST_CONFIG", post)
	private := leaveUserspaceForRecovery(t, dir, name, s)
	restoreTestSocket(t, private, ".original")
	t.Setenv("WG_TEST_PRIVATE", private)
	before, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		fresh := network.NewManager(dir)
		err := fresh.Recover(name, false)
		outcome := fresh.Outcome(name)
		closeTestResource(t, fresh)
		if !errors.Is(err, hooks.ErrUnconfirmedGroup) || !errors.Is(err, network.ErrForeignLink) ||
			!outcome.InspectionHold || outcome.Generation != network.Unknown || outcome.AccessConfirmed {
			t.Errorf("recovery trusted the public socket after interruption: %+v (%v)", outcome, err)
		}
		link, err := netlink.LinkByName(name)
		if err != nil || link.Attrs().Index != before.Attrs().Index || link.Attrs().Group != before.Attrs().Group || link.Attrs().Flags&net.FlagUp == 0 {
			t.Errorf("changed an unverified userspace interface: %+v (%v)", link, err)
		}
		if peers := runCommand(t, "wg", "show", name, "peers"); peers != s.Clients[0].PublicKey {
			t.Errorf("changed unverified peer set: %s", peers)
		}
	}
	fresh := testManager(t, dir)
	if err := network.BootHeldForTest(t, fresh, name, vpn.WireGuard, s); !errors.Is(err, hooks.ErrUnconfirmedGroup) || !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("expected a held boot with an unverified control socket: %v", err)
	}
	retry := func(up bool) {
		t.Helper()
		_, err := fresh.Reconcile(network.ReconcileRequest{Name: name, Intent: "maintain", RevokedKeys: []string{s.Clients[0].PublicKey}})
		outcome := fresh.Outcome(name)
		if !errors.Is(err, hooks.ErrUnconfirmedGroup) || !outcome.InspectionHold || outcome.AccessConfirmed || outcome.AccessProof != nil {
			t.Fatalf("pending removal acknowledged the hold or claimed proof: %+v (%v)", outcome, err)
		}
		link, err := netlink.LinkByName(name)
		if err != nil || link.Attrs().Index != before.Attrs().Index || link.Attrs().Group != before.Attrs().Group || (link.Attrs().Flags&net.FlagUp != 0) != up {
			t.Fatalf("expected inherited generation up=%t after held retry: %+v (%v)", up, link, err)
		}
	}
	retry(true)
	if peers := runCommand(t, "wg", "show", name, "peers"); peers != s.Clients[0].PublicKey {
		t.Fatalf("held retry changed the unverified peer set: %s", peers)
	}
	if err := os.Rename(private+".original", private); err != nil {
		t.Fatal(err)
	}
	// Socket repair permits suspension. Teardown still requires acknowledgement.
	retry(false)
	if err := fresh.Recover(name, true); !errors.Is(err, network.ErrHookHold) {
		t.Fatalf("lost interrupted PreDown: %v", err)
	}
	if err := fresh.Recover(name, true); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "cat", log); got != "pre\npost" {
		t.Fatalf("hook effects after socket repair: %q", got)
	}
	if data, err := os.ReadFile(post); err != nil || !bytes.Contains(data, []byte("[Interface]")) || bytes.Contains(data, []byte(s.Clients[0].PublicKey)) {
		t.Fatalf("PostDown did not receive the interface without the retired peer: %v", err)
	}
}

func TestColdRecoveryReadsSurvivingUserspaceDaemon(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	name := "wgc" + rand.Text()[:10]
	s := testStartup(t)
	s.Hooks.PreDown = "true"
	s.Clients = testClients(testKey(t))
	private := leaveUserspaceForRecovery(t, dir, name, s)
	const endpoint = "198.51.100.27:51821"
	runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", endpoint)
	fresh := network.NewManager(dir)
	defer closeTestResource(t, fresh)
	session, disconnect := context.WithCancel(t.Context())
	disconnect()
	end := fresh.BeginSession(session)
	err := fresh.Recover(name, false)
	end()
	if !errors.Is(err, hooks.ErrNotStarted) {
		t.Fatalf("cold recovery before the pending PreDown: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, ".wg-easy", "go-learned-"+name)); err != nil || !bytes.Contains(data, []byte(endpoint)) {
		t.Fatalf("cold recovery did not save the serving daemon's new endpoint: %s (%v)", data, err)
	}

	// A second socket at the private pathname does not authenticate the
	// same generation, even while the public daemon still responds.
	if err := os.Rename(private, private+".original"); err != nil {
		t.Fatal(err)
	}
	restoreTestSocket(t, private, ".original")
	if err := fresh.Recover(name, true); !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("manual recovery trusted only the public socket: %v", err)
	}
	replacement, err := net.Listen("unix", private)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replacement.Close() })
	if err := fresh.Recover(name, false); !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("recovery read a different private control: %v", err)
	}
	closeTestResource(t, replacement)
	if err := os.Rename(private+".original", private); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Recover(name, true); err != nil {
		t.Fatalf("recovery of the original daemon: %v", err)
	}
	if current, err := fresh.Status(name); err != nil || current != nil {
		t.Fatalf("inherited daemon survived recovery: %+v (%v)", current, err)
	}
}

func TestUserspaceShutdownWithStalledReads(t *testing.T) {
	testUserspaceShutdown(t, "")
}

func TestUserspaceShutdownWithStalledApply(t *testing.T) {
	testUserspaceShutdown(t, "serving")
}

func TestUserspaceShutdownWithStalledRestartCheck(t *testing.T) {
	testUserspaceShutdown(t, "restart")
}

func TestUserspaceShutdownWithStalledRecovery(t *testing.T) {
	testUserspaceShutdown(t, "recover")
}

func TestUserspaceStopSharesShutdownDeadline(t *testing.T) {
	for _, disconnected := range []bool{false, true} {
		t.Run(fmt.Sprintf("disconnected=%t", disconnected), func(t *testing.T) {
			testUserspaceStopDeadline(t, disconnected)
		})
	}
}

func testUserspaceStopDeadline(t *testing.T, disconnected bool) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	hookLog := filepath.Join(dir, "post-down")
	output := hookPath(t, "HOOK_LOG", hookLog)
	m := testManager(t, dir)
	name := "wgs" + rand.Text()[:10]
	s := testStartup(t)
	s.Hooks.PostDown = "echo PostDown >> " + output
	if _, err := network.StartUserspaceForTest(m, name, vpn.WireGuard, s); err != nil {
		t.Fatal(err)
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	signalUserspaceDaemon(t, control.Kind, name, unix.SIGSTOP)

	// Close inherits the parent's remaining budget. The stopped daemon cannot
	// handle its interrupt. If there's still time to attempt PostDown, fail
	// execve synchronously (Linux limits each string to 32 pages). Starting
	// a supervisor and waiting for it to report a broken Bash can race the
	// deadline, leaving the hook unconfirmed instead of safe to retry.
	const blocker = "WG_TEST_BLOCK_HOOK_EXEC"
	t.Setenv(blocker, strings.Repeat("x", 32*os.Getpagesize()))
	// Reading peers from the stopped daemon can use 250ms. Leave time
	// for SIGKILL and reaping, still well below the normal 2s interrupt.
	const budget = 750 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	end := m.BeginSession(ctx)
	start := time.Now()
	if disconnected {
		// Serve ends the session before the executable calls Close.
		cancel()
		end()
	}
	err = m.Close()
	if !disconnected {
		end()
	}
	if !errors.Is(err, hooks.ErrNotStarted) {
		t.Fatalf("Close with pending PostDown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("stopping the daemon with %v remaining took %v", budget, elapsed)
	}
	t.Setenv(blocker, "")
	if link, err := m.Status(name); err != nil || link != nil {
		t.Fatalf("tunnel after close = %+v, %v", link, err)
	}
	for _, alias := range []string{control.Name, name} {
		path := vpn.UserspaceSocketPath(control.Kind, alias)
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("socket after close at %s: %v", path, err)
		}
	}
	fresh := testManager(t, dir)
	if disconnected {
		// A new link can take the name while PostDown is pending. Recovery
		// must leave both the link and the command alone until it is free.
		runCommand(t, "ip", "link", "add", name, "type", "dummy")
		foreign := runCommand(t, "ip", "link", "show", name)
		if err := fresh.Recover(name, false); !errors.Is(err, network.ErrForeignLink) {
			t.Fatalf("recovery with reused name: %v", err)
		}
		if got := runCommand(t, "ip", "link", "show", name); got != foreign {
			t.Errorf("foreign link changed: %s", got)
		}
		if _, err := os.Stat(hookLog); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("PostDown ran with the reused name: %v", err)
		}
		runCommand(t, "ip", "link", "del", name)
	}
	if err := fresh.Recover(name, false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(hookLog); err != nil || string(got) != "PostDown\n" {
		t.Errorf("recovered PostDown = %q, %v", got, err)
	}
}

func testUserspaceShutdown(t *testing.T, settingsMethod string) {
	t.Helper()
	enterNetworkNamespace(t)
	dir := t.TempDir()
	hookLog := filepath.Join(dir, "down-hooks")
	output := hookPath(t, "HOOK_LOG", hookLog)
	m := testManager(t, dir)
	name := "wgs" + rand.Text()[:10]
	s := testStartup(t)
	s.Clients = testClients(testKey(t)) // A passive peer makes Close refresh its endpoint hint.
	s.Hooks.PreDown = "echo PreDown >> " + output
	s.Hooks.PostDown = "echo PostDown >> " + output
	// Public reads and live changes target an acknowledged generation.
	// Recovery deliberately starts with an unacknowledged one.
	if settingsMethod != "recover" {
		network.StartPublishedForTest(t, m, name, vpn.AmneziaWG, s)
	} else if _, err := network.StartUserspaceForTest(m, name, vpn.AmneziaWG, s); err != nil {
		t.Fatal(err)
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	if !control.Userspace {
		t.Skip("requires a userspace daemon")
	}

	const endpoint = "198.51.100.99:51821"
	runCommand(t, "awg", "set", name, "peer", s.Clients[0].PublicKey, "endpoint", endpoint)
	if err := m.MaintainRoutes(name); err != nil {
		t.Fatal(err)
	}
	signalUserspaceDaemon(t, control.Kind, name, unix.SIGSTOP)
	// Observe the stopped daemon's real accept queue in the test namespace.
	socketTable := fmt.Sprintf("/proc/self/task/%d/net/unix", unix.Gettid())
	staging := filepath.Join("/var/run", control.Kind, ".wg-easy", "w"+control.Name[1:])
	input, sender := io.Pipe()
	eof := make(chan time.Time, 1)
	methods := []string{"tunnel.peerStats", "tunnel.ready"}
	if settingsMethod != "" {
		methods = []string{settingsMethod}
		if settingsMethod != "recover" {
			s.Clients = []network.ClientSettings{} // Revoke the peer on the unfiltered link.
		}
	}
	replies := sessionOutput{token: make(chan string, 1), stopped: make(chan struct{})}
	params, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		defer func() {
			sent := time.Now()
			closeTestResource(t, sender)
			eof <- sent
		}()
		for i, method := range methods {
			if settingsMethod != "" {
				operation := settingsMethod
				if operation == "restart" {
					operation = "replacement"
				}
				if err := replies.send(sender, name, operation, control.Kind, s); err != nil {
					t.Error(err)
					return
				}
			} else if _, err := fmt.Fprintf(sender, "{\"id\":%d,\"method\":%q,\"params\":%s}\n", i+1, method, params); err != nil {
				t.Error(err)
				return
			}
		}
		for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
			rows, err := os.ReadFile(socketTable)
			if err != nil {
				t.Error(err)
				return
			}
			queued := 0
			for line := range strings.SplitSeq(string(rows), "\n") {
				fields := strings.Fields(line)
				if len(fields) == 8 && fields[5] == "02" && fields[6] == "0" && fields[7] == staging {
					queued++
				}
			}
			if queued >= len(methods) {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Error("requests did not reach the stopped daemon")
	}()
	err = api.Serve(input, &replies, m)
	close(replies.stopped)
	sent := <-eof
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(sent); elapsed >= 800*time.Millisecond {
		t.Errorf("stalled %v took %v to drain after EOF", methods, elapsed)
	}
	if settingsMethod != "" {
		var reply struct {
			ID      uint64
			Error   string
			Outcome *network.Outcome
		}
		if err := json.Unmarshal(replies.Bytes(), &reply); err != nil || reply.ID != 1 || reply.Outcome == nil ||
			reply.Outcome.SyncPending != (settingsMethod != "recover") || !strings.Contains(reply.Error, "context canceled") {
			t.Errorf("stalled %s reply = %s, %v", settingsMethod, &replies, err)
		}
		if link, err := m.Status(name); err != nil || (link != nil && link.Up) {
			t.Fatalf("unfiltered link after failed revocation = %+v, %v", link, err)
		}
	}
	// A stalled final hint refresh must leave time for down hooks and daemon exit.
	start := time.Now()
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed >= 4*time.Second {
		t.Errorf("shutdown with a stalled hint refresh took %v", elapsed)
	}
	if link, err := m.Status(name); err != nil || link != nil {
		t.Fatalf("tunnel after close = %+v, %v", link, err)
	}
	if hooks, err := os.ReadFile(hookLog); err != nil || string(hooks) != "PreDown\nPostDown\n" {
		t.Fatalf("shutdown hooks = %q, %v", hooks, err)
	}
	if hints, err := os.ReadFile(filepath.Join(dir, ".wg-easy", "go-learned-"+name)); err != nil || !bytes.Contains(hints, []byte(endpoint)) {
		t.Fatalf("shutdown lost the previous endpoint hint: %v", err)
	}
}

// Only signal the foreground child started by this test's locked OS thread.
func signalUserspaceDaemon(t *testing.T, kind, name string, signal unix.Signal) {
	t.Helper()
	children, err := os.ReadFile("/proc/thread-self/children")
	if err != nil {
		t.Fatal(err)
	}
	executable := supervisor.Executable(kind)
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
		s.PacketFormats = map[string][]string{"I1": {"kernel", "modern"}}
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
	echo := &icmp.Echo{ID: 42, Seq: 1, Data: []byte(rand.Text())}
	b, err := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: echo}).Marshal(nil)
	if err != nil {
		return err
	}
	if _, err := conn.WriteTo(b, &net.IPAddr{IP: net.IPv4(10, 8, 0, 1)}); err != nil {
		return err
	}
	buf := make([]byte, 1500)
	for {
		n, src, err := conn.ReadFrom(buf)
		if err != nil {
			return err
		}
		reply, err := icmp.ParseMessage(1, buf[:n])
		if err != nil {
			return err
		}
		// A delayed reply from a timed-out attempt can reach this socket.
		got, ok := reply.Body.(*icmp.Echo)
		if ok && reply.Type == ipv4.ICMPTypeEchoReply && src.String() == "10.8.0.1" && got.ID == echo.ID && got.Seq == echo.Seq && bytes.Equal(got.Data, echo.Data) {
			return nil
		}
	}
}

func TestStopChecksUserspaceOwnershipAfterPreDown(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "hooks")
	output := hookPath(t, "HOOK_LOG", log)
	m := testManager(t, dir)
	name := "wgd" + rand.Text()[:10]
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.Hooks.PreDown = "echo pre >> " + output + ` && ip link set dev "$INTERFACE" group 0`
	s.Hooks.PostDown = "echo post >> " + output
	original, err := network.StartUserspaceForTest(m, name, vpn.WireGuard, s)
	if err != nil {
		t.Fatal(err)
	}
	link, err := netlink.LinkByIndex(original.Index)
	if err != nil {
		t.Fatal(err)
	}

	repaired := false
	t.Cleanup(func() {
		if repaired {
			return
		}
		current, err := netlink.LinkByIndex(original.Index)
		if err == nil && current.Attrs().Name == name && current.Type() == link.Type() && current.Attrs().Group == 0 {
			if err := netlink.LinkSetGroup(current, int(link.Attrs().Group)); err != nil {
				t.Error(err)
			}
		}
	})
	if err := m.Stop(name); !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("stop after marker changed: %v", err)
	}
	current, err := netlink.LinkByName(name)
	if err != nil || current.Attrs().Index != original.Index || current.Attrs().Group != 0 {
		t.Fatalf("changed link after failed stop: %+v (%v)", current, err)
	}
	if got := runCommand(t, "wg", "show", name, "peers"); got != s.Clients[0].PublicKey {
		t.Fatalf("unexpected peers after failed stop: %s", got)
	}
	if got, err := os.ReadFile(log); err != nil || string(got) != "pre\n" {
		t.Fatalf("down hooks at rejection: %q (%v)", got, err)
	}
	if err := netlink.LinkSetGroup(current, int(link.Attrs().Group)); err != nil {
		t.Fatal(err)
	}
	repaired = true
	// The link marker is repaired, but the control name now belongs to
	// another process. Keep the supervised daemon until both match again.
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	private := vpn.UserspaceSocketPath(control.Kind, control.Name)
	if err := os.Rename(private, private+".owned"); err != nil {
		t.Fatal(err)
	}
	restoreTestSocket(t, private, ".owned")
	if err := os.WriteFile(private, []byte("operator"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(name); !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("stop after control replacement: %v", err)
	}
	if got, err := os.ReadFile(private); err != nil || string(got) != "operator" {
		t.Fatalf("replaced control was modified: %q (%v)", got, err)
	}
	if got := runCommand(t, "wg", "show", name, "peers"); got != s.Clients[0].PublicKey {
		t.Fatalf("unexpected peers after control replacement: %s", got)
	}
	if err := os.Rename(private+".owned", private); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(log); err != nil || string(got) != "pre\npost\n" {
		t.Fatalf("down hooks after correction: %q (%v)", got, err)
	}
}

func TestLinkMTUFieldWidth(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("MTU fits the netlink field")
	}
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-mtu-width"
	link, err := m.StartTunnel(name, vpn.WireGuard, testStartup(t))
	if err != nil {
		t.Fatal(err)
	}
	tooBig := int64(1<<32) + 1400
	if err := m.SetMTU(name, int(tooBig)); err == nil {
		t.Fatal("accepted a truncated MTU")
	}
	if got, err := m.Status(name); err != nil || got == nil || got.MTU != link.MTU {
		t.Fatal("out-of-range MTU changed the link")
	}
	if err := m.SetMTU(name, 1400); err != nil {
		t.Fatal(err)
	}
}
