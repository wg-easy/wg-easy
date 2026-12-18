//go:build !simhost

package network

import (
	"crypto/rand"
	"errors"
	"fmt"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"golang.org/x/sys/unix"
)

func allowOutbound(t *testing.T, name string) {
	t.Helper()
	for _, tool := range []string{"iptables", "ip6tables"} {
		for _, parent := range []string{"OUTPUT", "FORWARD"} {
			if out, err := exec.Command(tool, "-A", parent, "-o", name, "-j", "ACCEPT").CombinedOutput(); err != nil {
				t.Fatalf("%s %s: %s (%v)", tool, parent, out, err)
			}
		}
	}
}

func assertBlockedFilter(t *testing.T, name string) {
	t.Helper()
	for _, tool := range []string{"iptables", "ip6tables"} {
		chain := "WG_CLIENTS_" + name
		out, err := exec.Command(tool, "-S", chain).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "-N "+chain+"\n-A "+chain+" -j DROP" {
			t.Fatalf("%s blocked chain: %s (%v)", tool, out, err)
		}
		for _, parent := range []string{"INPUT", "FORWARD"} {
			out, err := exec.Command(tool, "-S", parent).CombinedOutput()
			if err != nil {
				t.Fatal(err)
			}
			jump := "-A " + parent + " -i " + name + " -j " + chain
			found := false
			for line := range strings.SplitSeq(string(out), "\n") {
				if line == jump {
					found = true
					break
				}
				if strings.HasPrefix(line, "-A ") && !strings.HasSuffix(line, " -j DROP") {
					t.Fatalf("%s %s precedes the inbound guard: %s", tool, parent, line)
				}
			}
			if !found {
				t.Fatalf("%s missing inbound jump: %s", tool, out)
			}
		}
		for _, parent := range []string{"OUTPUT", "FORWARD"} {
			out, err := exec.Command(tool, "-S", parent).CombinedOutput()
			if err != nil {
				t.Fatal(err)
			}
			rules := strings.Split(strings.TrimSpace(string(out)), "\n")
			guard := slices.Index(rules, fmt.Sprintf(`-A %s -o %s -m comment --comment "wg-easy rebuild %s" -j DROP`, parent, name, name))
			accept := slices.Index(rules, "-A "+parent+" -o "+name+" -j ACCEPT")
			if guard < 0 || accept <= guard || slices.Contains(rules[guard+1:], rules[guard]) {
				t.Fatalf("%s %s expected one outbound guard before ACCEPT: %s", tool, parent, out)
			}
		}
	}
}

func TestUnavailableFilterLinkClosesOwnedPolicy(t *testing.T) {
	EnterNetworkNamespace(t)
	const name = "wg-filter"
	const owner = 42
	allowOutbound(t, name)
	cfg := firewall.Config{
		Enabled: new(true), IPv4CIDR: "10.8.0.1/24", IPv6CIDR: "fd08::1/64",
		DefaultAllowedIPs: []string{"0.0.0.0/0", "::/0"},
		Clients:           []firewall.Client{{ID: 1, IPv4Address: "10.8.0.2", IPv6Address: "fd08::2"}},
	}
	ctx := t.Context()
	if err := firewall.Apply(ctx, name, true, owner, &cfg); err != nil {
		t.Fatal(err)
	}
	if err := firewall.BlockOwned(ctx, ctx, name, true, owner+1); err == nil || !firewall.Matches(ctx, name, true, owner, &cfg) {
		t.Fatalf("wrong owner changed the filter: %v", err)
	}
	// Model an unavailable link with its firewall still attached. Both
	// families must retain a DROP-only policy when no device can be verified.
	m := NewManager(t.TempDir())
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	m.generation(name).runtime = tunnelRuntime{record: &state.HookRecord{Name: name, Filtering: true, FilterID: owner}}
	cfg.Clients = nil
	if err := m.UpdatePeers(name, &cfg, func(func(bool) error) error {
		t.Fatal("attempted to write to an unidentified device")
		return nil
	}); err == nil {
		t.Fatalf("missing lookup error: %v", err)
	}
	assertBlockedFilter(t, name)
	if err := firewall.BlockOwned(ctx, ctx, name, true, owner); err != nil {
		t.Fatal(err)
	}
	assertBlockedFilter(t, name)
}

func TestPendingTeardownRetriesOwnedFilter(t *testing.T) {
	EnterNetworkNamespace(t)
	name := "wgp" + rand.Text()[:9]
	const owner = 42
	allowOutbound(t, name)
	ctx := t.Context()
	cfg := firewall.Config{
		Enabled: new(true), IPv4CIDR: "10.8.0.1/24", IPv6CIDR: "fd08::1/64",
		DefaultAllowedIPs: []string{"0.0.0.0/0", "::/0"},
		Clients:           []firewall.Client{{ID: 1, IPv4Address: "10.8.0.2", IPv6Address: "fd08::2"}},
	}
	if err := firewall.Apply(ctx, name, true, owner, &cfg); err != nil {
		t.Fatal(err)
	}
	// A replacement at the recorded index prevents both suspension and teardown.
	replacement := &netlink.Tuntap{Name: name, Mode: netlink.TUNTAP_MODE_TUN}
	if err := netlink.LinkAdd(replacement); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(replacement); err != nil {
		t.Fatal(err)
	}
	ns, err := networkNamespace()
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(t.TempDir())
	if _, err := m.owner.Claim(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.owner.Close(); err != nil {
			t.Error(err)
		}
	})
	r := &state.HookRecord{Name: name, Namespace: ns, Index: replacement.Index, LinkGroup: 77, Filtering: true, FilterID: owner}
	j, err := m.owner.OpenHookJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.Release()
	if err := j.Save(r, state.HookReady); err != nil {
		t.Fatal(err)
	}
	generation := managedLink{index: r.Index, group: r.LinkGroup, inheritedTUN: true}
	m.generation(name).link = generation
	m.generation(name).runtime = tunnelRuntime{record: r}
	if err := m.stop(name, automaticTeardown); !errors.Is(err, ErrForeignLink) || m.generation(name).runtime.record != nil {
		t.Fatalf("expected unfinished teardown: %v", err)
	}
	if err := m.ReconcileAccess(name, Startup{}, nil); !errors.Is(err, ErrForeignLink) || !firewall.Matches(ctx, name, true, owner, &cfg) {
		t.Fatalf("changed policy on a replacement link: %v", err)
	}
	// Restore the tracked marker with an unreadable userspace control socket.
	// Suspension still cannot be confirmed, but the owned filter can be closed.
	if err := netlink.LinkSetGroup(replacement, int(r.LinkGroup)); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join("/var/run/wireguard", name+".sock")
	if err := os.MkdirAll(filepath.Dir(socket), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(socket), socket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(socket); err != nil {
			t.Error(err)
		}
	})
	// A saved record belonging to another generation or namespace cannot
	// authorize altering the local filter, even if its anchor is present.
	r.Namespace = "another namespace"
	if err := m.ReconcileAccess(name, Startup{}, nil); !errors.Is(err, ErrForeignLink) || !firewall.Matches(ctx, name, true, owner, &cfg) {
		t.Fatalf("retry with a foreign namespace: %v", err)
	}
	r.Namespace = ns
	m.generation(name).link = managedLink{index: r.Index, group: r.LinkGroup + 1}
	if err := m.ReconcileAccess(name, Startup{}, nil); !errors.Is(err, ErrForeignLink) || !firewall.Matches(ctx, name, true, owner, &cfg) {
		t.Fatalf("retry with a foreign generation: %v", err)
	}
	m.generation(name).link = generation
	if err := m.ReconcileAccess(name, Startup{}, nil); !errors.Is(err, unix.ELOOP) {
		t.Fatalf("access retry did not close the owned policy: %v", err)
	}
	assertBlockedFilter(t, name)
	if err := firewall.Apply(ctx, name, true, owner, &cfg); err != nil {
		t.Fatal(err)
	}
	m.generation(name).base = configuredTunnel{kind: "wireguard", rebuild: true}
	if err := m.RecoverServing(name, Startup{Network: &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd00::/64"}, Device: &vpn.DeviceSettings{}, Clients: []ClientSettings{}, RoutingTable: "off", Firewall: &cfg}); !errors.Is(err, unix.ELOOP) {
		t.Fatalf("rebuild retry did not close the owned policy: %v", err)
	}
	assertBlockedFilter(t, name)
	if link, err := lookup(name); err != nil || link == nil || !link.Up || len(link.altNames) != 0 {
		t.Fatalf("changed unverified interface: %+v (%v)", link, err)
	}
	// The tracked index can remain unreadable after a rename, while a
	// different device becomes visible at the filter's original name.
	renamed := name + "-r"
	if err := netlink.LinkSetDown(replacement); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetName(replacement, renamed); err != nil {
		t.Fatal(err)
	}
	renamedSocket := filepath.Join(filepath.Dir(socket), renamed+".sock")
	if err := os.Symlink(filepath.Base(socket), renamedSocket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(renamedSocket); err != nil {
			t.Error(err)
		}
	})
	if err := firewall.Apply(ctx, name, true, owner, &cfg); err != nil {
		t.Fatal(err)
	}
	for _, reused := range []bool{false, true} {
		if reused {
			if err := netlink.LinkAdd(&netlink.Dummy{Name: name}); err != nil {
				t.Fatal(err)
			}
		}
		if err := netlink.LinkSetUp(replacement); err != nil {
			t.Fatal(err)
		}
		if err := m.ReconcileAccess(name, Startup{}, nil); !errors.Is(err, ErrForeignLink) || !firewall.Matches(ctx, name, true, owner, &cfg) {
			t.Fatalf("changed the filter after a rename (reused=%t): %v", reused, err)
		}
		if l, err := lookupIndex(r.Index); err != nil || l == nil || l.Name != renamed || l.Up {
			t.Fatalf("renamed TUN still serving (reused=%t): %+v (%v)", reused, l, err)
		}
	}
}

func TestAccessSuspensionVerifiesGeneration(t *testing.T) {
	EnterNetworkNamespace(t)
	const name = "wg-serving"
	m := NewManager(t.TempDir())
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := m.createDown(name, "wireguard", nil); err != nil {
		t.Fatal(err)
	}
	if err := m.raise(name); err != nil {
		t.Fatal(err)
	}
	track := m.generation(name).link
	other := track
	other.group ^= 1
	m.generation(name).link = other
	if err := m.suspendGeneration(name, nil); !errors.Is(err, ErrForeignLink) {
		t.Errorf("accepted a different generation: %v", err)
	}
	m.generation(name).link = track
	link, err := netlink.LinkByIndex(track.index)
	if err != nil {
		t.Fatal(err)
	}
	if !linkStatus(link).Up {
		t.Fatal("suspended a different generation")
	}
	if err := netlink.LinkSetDown(link); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetName(link, "renamed"); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	if err := m.suspendGeneration(name, nil); err != nil {
		t.Fatal(err)
	}
	status, err := lookupIndex(track.index)
	if err != nil || status == nil || status.Name != "renamed" || status.Up || len(status.altNames) != 0 {
		t.Fatalf("suspension of the tracked generation: %+v (%v)", status, err)
	}
	if err := netlink.LinkSetName(link, name); err != nil {
		t.Fatal(err)
	}
}

func TestSuspendRecordedLegacyGeneration(t *testing.T) {
	EnterNetworkNamespace(t)
	const name = "wg-legacy"
	m := NewManager(t.TempDir())
	owner, err := m.owner.Claim()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	link := &netlink.GenericLink{Name: name, LinkType: "wireguard"}
	if err := netlink.LinkAdd(link); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			t.Skip("requires kernel WireGuard")
		}
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	ns, err := networkNamespace()
	if err != nil {
		t.Fatal(err)
	}
	r := &state.HookRecord{Name: name, Owner: owner, Index: link.Index, Namespace: ns}
	if err := m.suspendGeneration(name, r); !errors.Is(err, ErrForeignLink) {
		t.Fatalf("suspended a link without the legacy generation marker: %v", err)
	}
	tag := "wg-easy-go-" + owner + "-" + name
	if err := netlink.LinkAddAltName(link, tag); err != nil {
		t.Fatal(err)
	}
	if err := m.suspendGeneration(name, r); err != nil {
		t.Fatal(err)
	}
	got, err := lookupIndex(link.Index)
	if err != nil || got == nil || got.Up || len(got.altNames) != 1 || got.altNames[0] != tag {
		t.Fatalf("legacy generation after suspension: %+v (%v)", got, err)
	}
}
