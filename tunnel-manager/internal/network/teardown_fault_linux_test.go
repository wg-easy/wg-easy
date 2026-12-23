//go:build !simhost

package network

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"golang.org/x/sys/unix"
)

func TestDeletionInvalidatesExportCheck(t *testing.T) {
	const name = "wg-export"
	dir := t.TempDir()
	target := filepath.Join(dir, name+".conf")
	block := func() error {
		if err := os.Remove(target); err != nil {
			return err
		}
		return os.Mkdir(target, 0700)
	}
	testDeletionBlocker(t, dir, name, unix.EISDIR, block, func() error { return os.Remove(target) })
}

// The serving link legitimately occupied this socket at admission. A
// template that expands to nothing cannot reclaim it after link deletion.
func TestDeletionInvalidatesPortCheck(t *testing.T) {
	var holder *net.UDPConn
	block := func() error {
		var err error
		holder, err = net.ListenUDP("udp4", &net.UDPAddr{Port: 51820})
		if err == nil {
			t.Cleanup(func() { _ = holder.Close() })
		}
		return err
	}
	testDeletionBlocker(t, t.TempDir(), "wg-handoff", unix.EADDRINUSE, block, func() error { return holder.Close() })
}

// Even without a PostDown command, admission from the live link is stale.
func testDeletionBlocker(t *testing.T, dir, name string, blocked error, block, correct func() error) {
	t.Helper()
	EnterNetworkNamespace(t)
	m := NewManager(dir)
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	input := Startup{Settings: Settings{
		Network:  &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd08::/64"},
		Device:   &vpn.DeviceSettings{PrivateKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAE=", ListenPort: 51820},
		Firewall: &firewall.Config{Enabled: new(false)}, RoutingTable: "off",
		Clients: []ClientSettings{{ID: 1, PublicKey: "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", IPv4Address: "10.8.0.2", IPv6Address: "fd08::2"}},
	}}
	original, err := m.StartTunnel(name, vpn.WireGuard, input)
	if err != nil {
		t.Fatal(err)
	}
	input.Hooks.PreUp = "{{mtu}}"
	input.AddressPlan = strings.Repeat("b", 64)
	input.AddressChanges = []AddressChange{{ID: 1, IPv4Address: new("10.8.0.42")}}
	proposal, err := m.PrepareRestart(name, input)
	if err != nil {
		t.Fatal(err)
	}
	steps := lifecycleSteps()
	for i, step := range steps {
		if step.name == "delete" {
			steps[i].down = func(x *teardown) error {
				if err := step.down(x); err != nil {
					return err
				}
				if err := block(); err != nil {
					t.Fatalf("cannot install blocker: %v", err)
				}
				return nil
			}
		}
	}
	x := teardown{m: m, name: name, mode: manualTeardown, replacement: name, proposal: proposal}
	if err := x.execute(steps); !errors.Is(err, blocked) {
		t.Fatalf("expected %v after deletion, got %v", blocked, err)
	}
	if link, err := m.Status(name); err != nil || link != nil || m.Ready(t.Context(), name) {
		t.Fatalf("serving after deletion: %+v (%v)", link, err)
	}
	if plan, err := m.StartedPlan(name); err != nil || plan != nil {
		t.Fatalf("unexpected publication after deletion: %+v (%v)", plan, err)
	}
	if err := correct(); err != nil {
		t.Fatal(err)
	}
	current, err := m.RestartTunnel(name, vpn.WireGuard, input)
	if err != nil || current == nil || current.group == original.group || current.AddressPlan != input.AddressPlan || !m.ServingReady(t.Context(), name) {
		t.Fatalf("incorrect generation after retry: %+v (%v)", current, err)
	}
	assertTeardownPeer(t, name, input.Clients[0].PublicKey)
}

// Break either a warm teardown or recovery of an inherited generation at
// each boundary. Drop the volume lease without running Close, so a fresh
// manager has only the journal and the actual kernel resources to go on.
func TestTeardownStepFailures(t *testing.T) {
	for index, step := range lifecycleSteps() {
		if step.down == nil {
			continue
		}
		for _, path := range []string{"restart", "recovery"} {
			for _, when := range []string{"before", "after"} {
				t.Run(path+"/"+step.name+"/"+when, func(t *testing.T) {
					testTeardownFailure(t, index, path, when)
				})
			}
		}
	}
}

func testTeardownFailure(t *testing.T, index int, path, when string) {
	EnterNetworkNamespace(t)
	name := "wgt" + rand.Text()[:10] // Socket directories are shared across network namespaces.
	const key = "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	dir := t.TempDir()
	log := filepath.Join(dir, "effects")
	t.Setenv("WG_TEST_HOOK_LOG", log)
	m := NewManager(dir)
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	reopen := func() {
		if err := m.owner.Close(); err != nil {
			t.Fatal(err)
		}
		m = NewManager(dir)
	}
	cmd := func(phase string) string { return fmt.Sprintf(`echo %s >> "$WG_TEST_HOOK_LOG"`, phase) }
	input := Startup{Settings: Settings{
		Network:  &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd08::/64"},
		Device:   &vpn.DeviceSettings{PrivateKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAE=", ListenPort: 51820},
		Firewall: &firewall.Config{Enabled: new(true)}, RoutingTable: "off",
		Clients: []ClientSettings{{ID: 1, PublicKey: key, IPv4Address: "10.8.0.42", IPv6Address: "fd08::2"}},
		Hooks:   hooks.Commands{PreUp: cmd("PreUp"), PostUp: cmd("PostUp"), PreDown: cmd("PreDown"), PostDown: cmd("PostDown")},
	}}
	original, err := m.StartTunnel(name, vpn.WireGuard, input)
	if err != nil || !m.Ready(t.Context(), name) {
		t.Fatalf("failed to start original: %v", err)
	}
	input.Hooks = hooks.Commands{}
	x := teardown{name: name, replacement: name, mode: automaticTeardown}
	if path == "recovery" {
		if m.generation(name).runtime.daemon != nil {
			t.Skip("only a kernel link survives the manager")
		}
		reopen()
	} else {
		x.mode = manualTeardown
		x.proposal, err = m.PrepareRestart(name, input)
		if err != nil || x.proposal == nil {
			t.Fatalf("warm restart preparation: %v", err)
		}
	}
	x.m = m
	steps := lifecycleSteps()
	step := steps[index]
	injected := errors.New("interrupted teardown")
	steps[index].down = func(x *teardown) error {
		if when == "after" {
			if err := step.down(x); err != nil {
				return err
			}
		}
		return injected
	}
	if err := x.execute(steps); !errors.Is(err, injected) || m.Ready(t.Context(), name) {
		t.Fatalf("expected interrupted, unready teardown: %v", err)
	}
	done := map[string]bool{step.name: when == "after"}
	for _, previous := range steps[:index] {
		done[previous.name] = true
	}
	want := "PreUp\nPostUp\n"
	if done["preDown"] {
		want += "PreDown\n"
	}
	if done["postDown"] {
		want += "PostDown\n"
	}
	if got, err := os.ReadFile(log); err != nil || string(got) != want {
		t.Fatalf("effects at interruption: %q, want %q (%v)", got, want, err)
	}
	check := func(deleted, withdrawn, released bool) {
		t.Helper()
		link, err := lookup(name)
		if err != nil || (link == nil) != deleted {
			t.Fatalf("link after interruption: %+v (%v)", link, err)
		}
		if link != nil {
			if link.Index != original.Index || link.group != original.group || !link.Up {
				t.Fatalf("unexpected survivor: %+v, original %+v", link, original)
			}
			assertTeardownPeer(t, name, key)
		}
		for _, tool := range []string{"iptables", "ip6tables"} {
			rules, err := exec.Command(tool, "-S").CombinedOutput()
			if err != nil || strings.Contains(string(rules), "-N WG_CLIENTS_"+name) == withdrawn ||
				(withdrawn && strings.Contains(string(rules), name)) {
				t.Fatalf("remaining %s rules: %s (%v)", tool, rules, err)
			}
		}
		_, err = os.Stat(filepath.Join(dir, ".wg-easy", "go-hooks-"+name))
		if (released && !errors.Is(err, os.ErrNotExist)) || (!released && err != nil) {
			t.Fatalf("released=%t, journal: %v", released, err)
		}
		if _, err := os.Stat(filepath.Join(dir, ".wg-easy", "failed-post-up")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("teardown created a legacy marker: %v", err)
		}
	}
	check(done["delete"], done["withdraw"], done["release"])
	if m.generation(name).runtime.daemon == nil {
		reopen()
		if path == "recovery" && step.name == "delete" {
			defer checkInterruptedOwnership(t, m, original, done["delete"])()
			check(done["delete"], false, false)
		}
	}
	for range 2 {
		if err := m.Recover(name, false); err != nil {
			t.Fatal(err)
		}
		check(true, true, true)
	}
	next, err := m.StartTunnel(name, vpn.WireGuard, input)
	if err != nil || next.group == original.group || !m.Ready(t.Context(), name) {
		t.Fatalf("failed to replace generation: %+v (%v)", next, err)
	}
	assertTeardownPeer(t, name, key)
	if got, err := os.ReadFile(log); err != nil || string(got) != "PreUp\nPostUp\nPreDown\nPostDown\n" {
		t.Fatalf("original hook effects after retry: %q (%v)", got, err)
	}
}

func assertTeardownPeer(t *testing.T, name, key string) {
	t.Helper()
	out, err := exec.Command("wg", "show", name, "allowed-ips").CombinedOutput()
	fields := strings.Fields(strings.ReplaceAll(string(out), ",", " "))
	if err != nil || len(fields) != 3 || fields[0] != key || !slices.Contains(fields, "10.8.0.42/32") || !slices.Contains(fields, "fd08::2/128") {
		t.Fatalf("live peer: %s (%v)", out, err)
	}
}

// Before deletion a changed marker invalidates the still-live link. After
// deletion even a kernel VPN with the old name and index is a new device.
func checkInterruptedOwnership(t *testing.T, m *Manager, original *Status, deleted bool) func() {
	t.Helper()
	name := original.Name
	foreign := &netlink.GenericLink{Name: name, Index: original.Index, LinkType: original.Kind}
	if deleted {
		if err := netlink.LinkAdd(foreign); err != nil {
			t.Fatal(err)
		}
	} else if err := netlink.LinkSetGroup(foreign, 0); err != nil {
		t.Fatal(err)
	}
	public := filepath.Join("/var/run", vpn.AmneziaWG, name+".sock")
	if err := os.MkdirAll(filepath.Dir(public), 0755); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", public)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	inode, err := os.Lstat(public)
	if err != nil {
		t.Fatal(err)
	}
	rules := func() string {
		t.Helper()
		out, err := exec.Command("iptables", "-S").CombinedOutput()
		if err != nil {
			t.Fatalf("read filter: %s (%v)", out, err)
		}
		return string(out)
	}
	if out, err := exec.Command("iptables", "-A", "OUTPUT", "-o", "operator0", "-j", "ACCEPT").CombinedOutput(); err != nil {
		t.Fatalf("install operator rule: %s (%v)", out, err)
	}
	before := rules()
	for _, manual := range []bool{false, true} {
		if err := m.Recover(name, manual); !errors.Is(err, ErrForeignLink) {
			t.Fatalf("recovery accepted a reused generation: %v", err)
		}
		now, err := lookup(name)
		if err != nil || now == nil || now.Index != original.Index || now.group != 0 || now.Kind != original.Kind || now.Up == deleted || rules() != before {
			t.Fatalf("collision changed link or rules: %+v (%v)", now, err)
		}
	}
	if deleted {
		err = netlink.LinkDel(foreign)
	} else {
		err = netlink.LinkSetGroup(foreign, int(original.group))
	}
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if got, err := os.Lstat(public); err != nil || !os.SameFile(inode, got) {
			t.Errorf("operator socket changed: %v", err)
		}
		if out, err := exec.Command("iptables", "-C", "OUTPUT", "-o", "operator0", "-j", "ACCEPT").CombinedOutput(); err != nil {
			t.Errorf("lost operator rule: %s (%v)", out, err)
		}
	}
}
