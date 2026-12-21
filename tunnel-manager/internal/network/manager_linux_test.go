//go:build !simhost

package network_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"
)

func testKey(t *testing.T) wgtypes.Key {
	t.Helper()
	key, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func closeTestResource(t *testing.T, resource io.Closer) {
	t.Helper()
	if err := resource.Close(); err != nil {
		t.Errorf("close %T: %v", resource, err)
	}
}

func withTestJournal(t *testing.T, dir string, edit func(*state.HookJournal)) {
	t.Helper()
	owner := state.Owner{Dir: dir}
	if _, err := owner.Claim(); err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, &owner)
	journal, err := owner.OpenHookJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, journal)
	edit(journal)
}

func testManager(t *testing.T, dir string) *network.Manager {
	t.Helper()
	m := network.NewManager(dir)
	t.Cleanup(func() { closeTestResource(t, m) })
	return m
}

func testStartup(t *testing.T) network.Startup {
	t.Helper()
	key := testKey(t)
	return network.Startup{
		Device:       &vpn.DeviceSettings{PrivateKey: key.String(), ListenPort: 51820},
		Network:      &network.NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd08::/64"},
		Clients:      []network.ClientSettings{},
		Firewall:     &firewall.Config{Enabled: new(false)},
		RoutingTable: "off",
	}
}

func TestSessionEndInterruptsEndpointLookup(t *testing.T) {
	for _, operation := range []string{"start", "apply", "prepare restart"} {
		t.Run(operation, func(t *testing.T) {
			enterNetworkNamespace(t)
			m := testManager(t, t.TempDir())
			const name = "wg-session-dns"
			s := testStartup(t)
			if operation != "start" {
				if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
					t.Fatal(err)
				}
			}
			s.Clients = testClients(testKey(t))
			s.Clients[0].ServerEndpoint = new("blocked.example.test.:51820")

			// End the session inside the first DNS dial so the request is
			// already in flight. Only the lookup's context can unblock it.
			ctx, endSession := context.WithCancel(t.Context())
			defer endSession()
			defer m.BeginSession(ctx)()
			original := net.DefaultResolver
			defer func() { net.DefaultResolver = original }()
			net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(query context.Context, _, _ string) (net.Conn, error) {
				endSession()
				<-query.Done()
				return nil, query.Err()
			}}

			var err error
			switch operation {
			case "start":
				_, err = m.StartTunnel(name, "wireguard", s)
			case "apply":
				err = m.ApplySettings(name, s)
			case "prepare restart":
				_, err = m.PrepareRestart(name, nil, s)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("endpoint lookup did not observe session cancellation: %v", err)
			}
		})
	}
}

func TestExplicitRestartUsesCheckedDNSAnswer(t *testing.T) {
	testStartUsesCheckedDNSAnswer(t, false)
}

func TestColdAddressCommitUsesCheckedDNSAnswer(t *testing.T) {
	testStartUsesCheckedDNSAnswer(t, true)
}

func testStartUsesCheckedDNSAnswer(t *testing.T, cold bool) {
	t.Helper()
	enterNetworkNamespace(t)
	const name, endpoint = "wg-check", "peer.example.test:51821"
	dir := t.TempDir()
	m := testManager(t, dir)
	s := testStartup(t)
	if !cold {
		if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
			t.Fatal(err)
		}
	}
	var dnsRequests sync.WaitGroup
	defer dnsRequests.Wait()
	original := net.DefaultResolver
	defer func() { net.DefaultResolver = original }()
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		dnsRequests.Go(func() {
			defer closeTestResource(t, server)
			var size uint16
			if binary.Read(server, binary.BigEndian, &size) != nil {
				return
			}
			packet := make([]byte, size)
			var msg dnsmessage.Message
			if _, err := io.ReadFull(server, packet); err != nil || msg.Unpack(packet) != nil || len(msg.Questions) != 1 {
				return
			}
			q := msg.Questions[0]
			msg.Response, msg.RecursionAvailable = true, true
			if q.Type == dnsmessage.TypeA {
				msg.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: q.Class},
					Body:   &dnsmessage.AResource{A: [4]byte{192, 0, 2, 42}},
				}}
			}
			answer, err := msg.Pack()
			if err == nil {
				_, _ = server.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(answer))), answer...))
			}
		})
		return client, nil
	}}
	s.Clients = testClients(wgtypes.Key{1})
	s.Clients[0].ServerEndpoint = new(endpoint)
	want := netip.MustParseAddrPort("192.0.2.42:51821")
	s.ResolveEndpoints = cold
	ticket, err := m.PrepareStart(name, "wireguard", !cold, true, nil, s)
	if err != nil || ticket == "" {
		t.Fatalf("prepare: %v", err)
	}
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("DNS is unavailable after preflight")
	}}
	if _, err := m.Activate(name, "wireguard", ticket); err != nil {
		t.Fatal(err)
	}
	peers, err := m.PeerStats(t.Context(), name)
	if err != nil || len(peers) != 1 || peers[0].Endpoint == nil || *peers[0].Endpoint != want {
		t.Fatalf("replacement peers = %v, %v", peers, err)
	}
	config, err := os.ReadFile(filepath.Join(dir, name+".conf"))
	if err != nil || !bytes.Contains(config, []byte("Endpoint = "+endpoint+"\n")) {
		t.Fatalf("export lost the saved endpoint name: %v", err)
	}
}

func testClients(key wgtypes.Key, sites ...string) []network.ClientSettings {
	return []network.ClientSettings{{
		ID: 1, PublicKey: key.PublicKey().String(),
		IPv4Address: "10.8.0.2", IPv6Address: "fd08::2", ServerAllowedIPs: sites,
	}}
}

func TestForeignInterface(t *testing.T) {
	m := testManager(t, t.TempDir())
	link, err := m.Status("lo")
	if err != nil || link == nil || link.Owned {
		t.Fatalf("loopback status = %+v, %v", link, err)
	}
	if _, err := m.StartTunnel("lo", "wireguard", testStartup(t)); err == nil {
		t.Fatal("started a foreign link")
	}
	if err := m.Stop("lo"); err == nil {
		t.Fatal("removed a foreign link")
	}
}

func TestRecoverPreservesUntrackedKernelWireGuard(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-custom"
	link := &netlink.GenericLink{Name: name, LinkType: "wireguard"}
	if err := netlink.LinkAdd(link); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			t.Skip("requires kernel WireGuard")
		}
		t.Fatal(err)
	}
	m := testManager(t, t.TempDir())
	if _, err := m.StartTunnel(name, "wireguard", testStartup(t)); !errors.Is(err, network.ErrLinkExists) {
		t.Fatalf("start on occupied name: %v", err)
	}
	for _, manual := range []bool{false, true} {
		if err := m.Recover(name, manual); !errors.Is(err, network.ErrForeignLink) {
			t.Fatalf("recovery of untracked kernel link (manual %t): %v", manual, err)
		}
	}
	if err := m.Stop(name); !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("stop on occupied name: %v", err)
	}
	if status, err := m.Status(name); err != nil || status == nil || status.Owned || status.Index != link.Attrs().Index {
		t.Fatalf("existing tunnel after recovery: %+v, %v", status, err)
	}
}

func TestRecoverPreservesUntrackedTUNWithPublicSocket(t *testing.T) {
	enterNetworkNamespace(t)
	name := "wg" + rand.Text()[:10]
	socket := filepath.Join("/var/run/wireguard", name+".sock")
	if err := os.MkdirAll(filepath.Dir(socket), 0755); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, listener)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			var request [7]byte
			if _, err := io.ReadFull(conn, request[:]); err == nil && string(request[:]) == "get=1\n\n" {
				_, _ = io.WriteString(conn, "errno=0\n\n")
			}
			_ = conn.Close()
		}
	}()

	// The socket remains visible after entering a different network namespace.
	enterNetworkNamespace(t)
	if _, err := vpn.ProbeUserspace(t.Context(), socket, nil); err != nil {
		t.Fatal(err)
	}
	m := testManager(t, t.TempDir())
	for _, mode := range []netlink.TuntapMode{netlink.TUNTAP_MODE_TUN, netlink.TUNTAP_MODE_TAP} {
		link := &netlink.Tuntap{Name: name, Mode: mode}
		if err := netlink.LinkAdd(link); err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENODEV) {
				t.Skip("requires /dev/net/tun")
			}
			t.Fatal(err)
		}
		status, err := m.Status(name)
		if err != nil || status == nil || status.Owned {
			t.Fatalf("status of untracked %s: %+v, %v", mode, status, err)
		}
		for _, manual := range []bool{false, true} {
			if err := m.Recover(name, manual); !errors.Is(err, network.ErrForeignLink) {
				t.Fatalf("recovery of untracked %s (manual %t): %v", mode, manual, err)
			}
		}
		if err := netlink.LinkDel(link); err != nil {
			t.Fatalf("untracked %s was disturbed: %v", mode, err)
		}
	}
}

func TestRecoverLegacyWildcardName(t *testing.T) {
	enterNetworkNamespace(t)
	const old = "wg-old+"
	dir := t.TempDir()
	m := testManager(t, dir)
	if _, err := m.StartTunnel(old, "wireguard", testStartup(t)); err == nil {
		t.Fatal("new tunnel accepted an iptables wildcard")
	}
	// Assemble a ready journal from an older installation with a literal link.
	var tag string
	withTestJournal(t, dir, func(journal *state.HookJournal) {
		link := &netlink.GenericLink{Name: old, LinkType: "wireguard"}
		if err := netlink.LinkAdd(link); err != nil {
			if errors.Is(err, unix.EOPNOTSUPP) {
				t.Skip("requires kernel WireGuard")
			}
			t.Fatal(err)
		}
		if err := netlink.LinkSetUp(link); err != nil {
			t.Fatal(err)
		}
		ns, err := os.Readlink("/proc/thread-self/ns/net")
		if err != nil {
			t.Fatal(err)
		}
		boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			t.Fatal(err)
		}
		record := &state.HookRecord{Name: old, Index: link.Attrs().Index,
			Namespace: strings.TrimSpace(string(boot)) + "/" + ns, Filtering: true, Env: hooks.Environment{DisableIPv6: true},
			PreDown: `ip -o link show dev "$INTERFACE" | grep 'state DOWN' >/dev/null`}
		if err := journal.Save(record, state.HookReady); err != nil {
			t.Fatal(err)
		}
		tag = "wg-easy-go-" + record.Owner + "-" + old
	})
	const next = "wg+new"
	untracked := &netlink.GenericLink{Name: next, LinkType: "wireguard"}
	if err := netlink.LinkAdd(untracked); err != nil {
		t.Fatal(err)
	}
	for _, manual := range []bool{false, true} {
		if err := m.Recover(next, manual); !errors.Is(err, network.ErrForeignLink) {
			t.Fatalf("recovered an unmarked link using a legacy record: %v", err)
		}
		if got, err := netlink.LinkByName(next); err != nil || got.Attrs().Index != untracked.Index {
			t.Fatalf("failed recovery disturbed the untracked replacement: %+v (%v)", got, err)
		}
	}
	runCommand(t, "ip", "link", "property", "add", "dev", old, "altname", tag)
	if err := m.Recover(next, false); !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("expected a collision after recovering the old link: %v", err)
	}
	if _, err := netlink.LinkByName(old); err == nil {
		t.Fatal("legacy link survived recovery")
	}
	if got, err := netlink.LinkByName(next); err != nil || got.Attrs().Index != untracked.Index {
		t.Fatalf("legacy recovery disturbed the untracked replacement: %+v (%v)", got, err)
	}
	if err := netlink.LinkDel(untracked); err != nil {
		t.Fatal(err)
	}
	if err := m.Recover(next, false); err != nil {
		t.Fatalf("recovery after the owner released the name: %v", err)
	}
}

func TestRecoverReusedVPNIndex(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-reused"
	s := testStartup(t)
	s.Hooks.PreDown = `touch "${CONFIG_FILE}.ran-down"`
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "link", "del", name)
	replacement := &netlink.GenericLink{Name: name, Index: original.Index, LinkType: "wireguard"}
	if err := netlink.LinkAdd(replacement); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := netlink.LinkDel(replacement); err != nil {
			t.Error(err)
		}
	})
	// Close releases the volume lease but keeps the journal when it sees the replacement.
	if err := m.Close(); !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("closed original generation: %v", err)
	}
	fresh := testManager(t, dir)
	if err := fresh.Recover(name, true); !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("recovered a different generation: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, name+".conf.ran-down")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ran the old generation's hook: %v", err)
	}
	if got, err := netlink.LinkByName(name); err != nil || got.Attrs().Index != original.Index || got.Attrs().Group != replacement.Group {
		t.Fatalf("replacement was disturbed: %+v (%v)", got, err)
	}
}

func TestRecoverStagedKernelLink(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".wg-easy"), 0700); err != nil {
		t.Fatal(err)
	}
	// A recorded installation with a link left between RTM_NEWLINK and
	// installation of the permanent alternate name.
	const owner = "0123456789abcdef0123456789abcdef"
	const public, temporary = "wg-stage", "wgt54037d41efee"
	const group = 2416972943
	if err := os.WriteFile(filepath.Join(dir, ".wg-easy/go-link-owner"), []byte(owner), 0600); err != nil {
		t.Fatal(err)
	}
	m := testManager(t, dir)
	for _, tc := range []struct {
		kind  string
		group uint32
		owned bool
	}{
		{"dummy", group, false},
		{"wireguard", 0, false},
		{"wireguard", group, true},
	} {
		link := &netlink.GenericLink{Name: temporary, Group: tc.group, LinkType: tc.kind}
		if err := netlink.LinkAdd(link); err != nil {
			if tc.kind == "wireguard" && errors.Is(err, unix.EOPNOTSUPP) {
				t.Skip("requires kernel WireGuard")
			}
			t.Fatal(err)
		}
		err := m.Recover(public, false)
		if tc.owned {
			if err != nil {
				t.Fatal(err)
			}
			_, err := netlink.LinkByName(temporary)
			if _, missing := errors.AsType[netlink.LinkNotFoundError](err); !missing {
				t.Fatalf("staged tunnel survived recovery: %v", err)
			}
		} else {
			if err != nil {
				t.Fatalf("unrelated %s with group %d blocked recovery: %v", tc.kind, tc.group, err)
			}
			if err := netlink.LinkDel(link); err != nil {
				t.Fatalf("foreign link was disturbed: %v", err)
			}
		}
	}
}

func TestPrepareRestartAfterSocketCleanupFailure(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	const name = "wg-retry"
	m := testManager(t, dir)
	s := testStartup(t)
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	// The other backend's generated slot is needed even on a kernel restart.
	owner, err := os.ReadFile(filepath.Join(dir, ".wg-easy", "go-link-owner"))
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("wg-easy-go-" + string(owner) + "-" + name))
	obstacle := vpn.UserspaceSocketPath(vpn.AmneziaWG, fmt.Sprintf(":gt%x", hash[:6]))
	if err := os.MkdirAll(filepath.Dir(obstacle), 0755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(obstacle, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	closeTestResource(t, f)
	t.Cleanup(func() { _ = os.Remove(obstacle) })
	if err := m.Recover(name, false); err == nil || !strings.Contains(err.Error(), obstacle) {
		t.Fatalf("expected socket cleanup failure: %v", err)
	}
	if link, err := m.Status(name); err != nil || link == nil || link.Index != original.Index || link.Up {
		t.Fatalf("recovery must suspend the generation before blocked cleanup: %+v (%v)", link, err)
	}
	// The link can disappear independently while recovery is interrupted.
	// An absent link does not prove that the socket was removed too.
	runCommand(t, "ip", "link", "del", name)
	if err := m.Recover(name, false); err == nil || !strings.Contains(err.Error(), obstacle) {
		t.Fatalf("expected socket cleanup failure after link disappeared: %v", err)
	}
	if link, err := m.Status(name); err != nil || link != nil {
		t.Fatalf("link survived partial teardown: %+v (%v)", link, err)
	}
	if err := os.Remove(obstacle); err != nil {
		t.Fatal(err)
	}
	if checked, err := m.PrepareRestart(name, nil, s); err != nil || checked != nil {
		t.Fatalf("preflight tried to read the deleted device: %v (%v)", checked, err)
	}
	if err := m.Recover(name, false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
}

func TestRestartChecksUserspaceSocketMounts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		foreign  bool
		postDown string
		want     error
	}{
		{"owned socket before PostDown", false, "true", unix.EBUSY},
		{"foreign public name before startup", true, "", os.ErrExist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-mnt-sock"
			dir := t.TempDir()
			public := "/var/run/amneziawg/" + name + ".sock"
			source := public
			if tc.foreign {
				source = filepath.Join(dir, "operator")
				if err := os.WriteFile(source, []byte("operator"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			marker := filepath.Join(dir, "mount-socket")
			once := hookPath(t, "MARKER", marker)
			src := hookPath(t, "SOURCE", source)
			dst := hookPath(t, "SOCKET", public)
			m := testManager(t, dir)
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			s.Hooks.PreDown = fmt.Sprintf("if test -f %[1]s; then rm %[1]s && mount -o bind %[2]s %[3]s; fi", once, src, dst)
			s.Hooks.PostDown = tc.postDown
			link, err := m.StartTunnel(name, vpn.AmneziaWG, s)
			if err != nil {
				t.Fatal(err)
			}
			control, err := m.WireGuardControl(name)
			if err != nil {
				t.Fatal(err)
			}
			if !control.Userspace {
				t.Skip("requires userspace AmneziaWG")
			}
			t.Cleanup(func() {
				// Preparation can fail before PreDown consumes the marker.
				// Disarm it before the manager runs its shutdown hooks.
				if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Error(err)
				}
				if err := unix.Unmount(public, 0); err != nil && err != unix.EINVAL && err != unix.ENOENT {
					t.Error(err)
				}
			})
			if err := os.WriteFile(marker, nil, 0600); err != nil {
				t.Fatal(err)
			}
			s.Hooks = hooks.Commands{}
			if _, err := m.PrepareRestart(name, nil, s); err != nil {
				t.Fatal(err)
			}
			err = m.Recover(name, true)
			if !errors.Is(err, tc.want) || !errors.Is(err, network.ErrRestartRejected) {
				t.Fatalf("recovery = %v, want retained generation and %v", err, tc.want)
			}
			current, err := m.Status(name)
			if err != nil || current == nil || !current.Up || current.Index != link.Index {
				t.Fatalf("serving tunnel = %+v, %v", current, err)
			}
			if err := unix.Unmount(public, 0); err != nil {
				t.Fatal(err)
			}
			if got := runCommand(t, "awg", "show", name, "peers"); got != s.Clients[0].PublicKey {
				t.Fatalf("serving peer = %s", got)
			}
			if _, err := m.PrepareRestart(name, nil, s); err != nil {
				t.Fatal(err)
			}
			if err := m.Recover(name, true); err != nil {
				t.Fatal(err)
			}
			if _, err := m.StartTunnel(name, vpn.AmneziaWG, s); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestKernelWireGuardLifecycle(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	name := "wgt" + strings.ToLower(rand.Text()[:10])
	s := testStartup(t)
	link, err := m.StartTunnel(name, "wireguard", s)
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EOPNOTSUPP) {
		t.Skipf("requires NET_ADMIN and kernel WireGuard: %v", err)
	}
	if err != nil {
		state, inspectErr := m.Status(name)
		t.Fatalf("start: %v; current link: %+v (%v)", err, state, inspectErr)
	}
	if link.Name != name || link.Kind != "wireguard" || link.Index <= 0 || !link.Up || !link.Owned {
		t.Fatalf("unexpected link: %+v", link)
	}
	if live, err := netlink.LinkByName(name); err != nil || len(live.Attrs().AltNames) != 0 {
		t.Fatalf("expected only the configured interface name: %v (%v)", live, err)
	}
	foreign := testManager(t, t.TempDir())
	competing := network.NewManager(dir)
	s.MTU = 1400
	for range 2 {
		if err := m.ApplySettings(name, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := foreign.SetMTU(name, 1500); err == nil {
		t.Error("a separate installation was allowed to set the MTU")
	}
	if err := foreign.Recover(name, false); !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("recovery by a separate installation: %v", err)
	}
	if err := competing.SetMTU(name, 1500); err == nil {
		t.Error("a second manager was allowed to set the MTU")
	}
	current, err := m.Status(name)
	if err != nil || current == nil || current.MTU != 1400 || current.Index != link.Index || !current.Up {
		t.Fatalf("link after MTU requests = %+v, %v", current, err)
	}
	if err := competing.Stop(name); err == nil {
		t.Fatal("a second process removed the active manager's link")
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	if state, err := m.Status(name); err != nil || state != nil {
		t.Fatalf("status after stop = %+v, %v", state, err)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if state, err := m.Status(name); err != nil || state != nil {
		t.Fatalf("status after close = %+v, %v", state, err)
	}
}

func TestFailedCloseReleasesLinkOwnership(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-close"
	s := testStartup(t)
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatal(err)
	}

	// Teardown must leave the link for recovery if it cannot trust the journal.
	journalDir := filepath.Join(dir, ".wg-easy")
	if err := os.Chmod(journalDir, 0755); err != nil {
		t.Fatal(err)
	}
	closeErr := m.Close()
	if err := os.Chmod(journalDir, 0700); err != nil {
		t.Fatal(err)
	}
	if closeErr == nil {
		t.Fatal("close succeeded with an unsafe journal directory")
	}
	// Reacquiring the volume for a different name cannot reactivate the old link.
	if err := m.Stop("wg-absent"); err != nil {
		t.Fatal(err)
	}
	if err := m.SetMTU(name, 1400); err == nil {
		t.Fatal("updated the old link under a new lease")
	}
	if err := m.Recover(name, false); err != nil {
		t.Fatalf("recover after journal repair: %v", err)
	}
	if _, err := m.StartTunnel(name, "amneziawg", s); err != nil {
		t.Fatalf("restart after journal repair: %v", err)
	}
}

func TestRestartChecksStagedListenPort(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-port"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.DisableIPv6 = true
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Check(name, false, nil, s); err != nil {
		t.Fatalf("restart on the current port: %v", err)
	}
	for _, family := range []string{"udp4", "udp6"} {
		listener, err := net.ListenUDP(family, &net.UDPAddr{})
		if err != nil {
			t.Fatal(err)
		}
		s.Device.ListenPort = listener.LocalAddr().(*net.UDPAddr).AddrPort().Port()
		if err := m.ApplySettings(name, s); err != nil {
			closeTestResource(t, listener)
			t.Fatalf("stage port: %v", err)
		}
		err = m.Check(name, false, nil, s)
		closeTestResource(t, listener)
		if !errors.Is(err, unix.EADDRINUSE) {
			t.Fatalf("restart on occupied %s port: %v", family, err)
		}
		if link, err := m.Status(name); err != nil || link == nil || !link.Up || link.Index != original.Index {
			t.Fatalf("original tunnel after blocked restart: %+v (%v)", link, err)
		}
		if err := m.Check(name, false, nil, s); err != nil {
			t.Fatalf("restart after releasing %s port: %v", family, err)
		}
	}
	if err := m.Recover(name, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatalf("start on released port: %v", err)
	}
}

func TestListenPortTakenAfterPreparation(t *testing.T) {
	for _, kind := range []string{"wireguard", "amneziawg"} {
		t.Run(kind, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-bind"
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			s.Clients[0].IPv4Address = "10.8.0.42"
			if _, err := m.StartTunnel(name, kind, s); err != nil {
				t.Fatal(err)
			}
			s.AddressPlan = strings.Repeat("a", 64)
			s.Device.ListenPort = 51901
			s.Network.IPv4CIDR = "10.91.0.0/24"
			s.ReplacementClients = append([]network.ClientSettings(nil), s.Clients...)
			s.ReplacementClients[0].IPv4Address = "10.91.0.2"
			ticket, err := m.PrepareStart(name, kind, true, true, nil, s)
			if err != nil || ticket == "" {
				t.Fatalf("prepare: %v", err)
			}
			// Preparation has released both the old link and the probe socket.
			holder, err := net.ListenUDP("udp4", &net.UDPAddr{Port: 51901})
			if err != nil {
				t.Fatal(err)
			}
			_, err = m.Activate(name, kind, ticket)
			closeTestResource(t, holder)
			if !errors.Is(err, unix.EADDRINUSE) || !strings.Contains(err.Error(), "51901") {
				t.Errorf("missing bind failure for the proposed port: %v", err)
			}
			if o := m.Outcome(name); o.Operation != "activate" || o.Generation != network.Absent || o.Ready || !o.RestartRequired || o.Next != network.Recover {
				t.Fatalf("failed activation: %+v", o)
			}
			if link, err := m.Status(name); err != nil || link != nil {
				t.Fatalf("link after bind failure: %+v (%v)", link, err)
			}
			if plan, err := m.StartedPlan(name); err != nil || plan != nil {
				t.Fatalf("confirmed failed activation: %+v (%v)", plan, err)
			}
			s.Clients, s.ReplacementClients = s.ReplacementClients, nil
			ticket, err = m.PrepareStart(name, kind, false, true, nil, s)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.Activate(name, kind, ticket); err != nil {
				t.Fatal(err)
			}
			if o := m.Outcome(name); o.Generation != network.Started || !o.Ready || o.RestartRequired || o.Next != network.Maintain {
				t.Fatalf("corrected retry: %+v", o)
			}
			if plan, err := m.StartedPlan(name); err != nil || plan == nil || !plan.Managed || plan.AddressPlan != s.AddressPlan {
				t.Fatalf("unconfirmed corrected retry: %+v (%v)", plan, err)
			}
		})
	}
}
