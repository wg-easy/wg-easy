//go:build !simhost

package network_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/supervisor"
	"golang.org/x/sys/unix"
)

func TestPostDownRestoresOperatorFilter(t *testing.T) {
	enterNetworkNamespace(t)
	const name, chain = "wg-filter", "WG_CLIENTS_wg-filter"
	dir := t.TempDir()
	rules := filepath.Join(dir, "operator's $TABLE.rules")
	input := hookPath(t, "OPERATOR_RULES", rules)
	m := testManager(t, dir)
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	s.Clients = testClients(testKey(t))
	if err := os.WriteFile(rules, []byte("*filter\n:"+chain+" - [0:0]\n-A "+chain+" -j RETURN\nCOMMIT\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s.Hooks.PostDown = "iptables-restore --noflush < " + input
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	pool := *s.Network
	pool.IPv4CIDR = "10.19.0.0/24"
	s.Network = &pool
	s.AddressChanges = []network.AddressChange{{ID: 1, IPv4Address: new("10.19.0.2")}}
	// Startup checks ownership before it can run even a PreUp that removes the chain.
	s.Hooks = hooks.Commands{PreUp: "iptables -F " + chain + " && iptables -X " + chain}
	_, err := m.RestartTunnel(name, "wireguard", s)
	if err == nil {
		t.Fatal("recovery accepted operator chain before renumbering")
	}
	if !strings.Contains(err.Error(), chain) || errors.Is(err, network.ErrRestartRejected) {
		t.Fatalf("recovery after PostDown restored the operator's chain: %v", err)
	}
	if got := runCommand(t, "iptables", "-S", chain); !strings.Contains(got, "-A "+chain+" -j RETURN") {
		t.Fatal("operator chain changed:", got)
	}
	if live, err := m.Status(name); err != nil || live != nil || m.Ready(t.Context(), name) {
		t.Fatalf("filter conflict also prevents restoring the previous tunnel: %+v (%v)", live, err)
	}
	runCommand(t, "iptables", "-F", chain)
	runCommand(t, "iptables", "-X", chain)
	s.Hooks = hooks.Commands{}
	if err := m.CheckStart(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	// Boot resumes the pending restoration with the original grants. Only
	// an explicit restart can publish the staged pool and its addresses.
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(got, "10.8.0.2/32") || strings.Contains(got, "10.19.0.2/32") {
		t.Fatal("restoration changed the serving grants:", got)
	}
	if _, err := m.RestartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "ip", "-4", "addr", "show", "dev", name); !strings.Contains(got, "10.19.0.1/24") {
		t.Fatal("replacement pool was not installed:", got)
	}
	if got := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(got, "10.19.0.2/32") || strings.Contains(got, "10.8.0.2/32") {
		t.Fatal("replacement peer was not renumbered:", got)
	}
}

func TestDownHookChangesBash(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		preDown, remainingPostDown, oldUp, nextUp bool
	}{
		{"PreDown before replacement PostUp", true, false, false, true},
		{"PreDown before old PostDown", true, true, false, false},
		{"PostDown before replacement PostUp", false, false, false, true},
		{"PostDown with Bash required by both generations", false, false, true, true},
		{"PostDown before empty expanded up hooks", false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-shell"
			dir := t.TempDir()
			bash, err := exec.LookPath("bash")
			if err != nil {
				t.Fatal(err)
			}
			if binary, err := exec.LookPath("wireguard-go"); err == nil {
				t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", binary)
			}
			// Remove only Bash. A retained or renumbered peer still needs the
			// host firewall tools until the new grants have been confirmed.
			for _, tool := range []string{"iptables", "ip6tables", "iptables-restore", "ip6tables-restore"} {
				path, err := exec.LookPath(tool)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path, filepath.Join(dir, tool)); err != nil {
					t.Fatal(err)
				}
			}
			private := filepath.Join(dir, "bash")
			if err := os.Symlink(bash, private); err != nil {
				t.Fatal(err)
			}
			remove, err := exec.LookPath("unlink")
			if err != nil {
				t.Fatal(err)
			}
			down := hookPath(t, "UNLINK", remove) + " " + hookPath(t, "BASH_LINK", private)
			m := testManager(t, dir)
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			if tc.preDown {
				s.Hooks.PreDown = down
				if tc.remainingPostDown {
					s.Hooks.PostDown = "true"
				}
			} else {
				s.Hooks.PostDown = down
			}
			if tc.oldUp {
				s.Network.Uplink = "true"
			}
			s.Hooks.PostUp = "{{device}}"
			serving, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			pool := *s.Network
			pool.IPv4CIDR = "10.19.0.0/24"
			pool.Uplink = "true"
			s.Network = &pool
			s.AddressChanges = []network.AddressChange{{ID: 1, IPv4Address: new("10.19.0.2")}}
			s.Hooks = hooks.Commands{PreUp: "{{mtu}}", PostUp: "{{mtu}}", PostDown: "true"}
			if tc.nextUp {
				s.Hooks.PostUp = "{{device}}"
			}
			t.Setenv("PATH", dir)
			_, err = m.RestartTunnel(name, "wireguard", s)
			if tc.nextUp || tc.remainingPostDown {
				if err == nil || !strings.Contains(err.Error(), "bash") || (m.Outcome(name).Generation == network.Restored) != (!tc.preDown && !tc.oldUp) {
					t.Fatalf("restart after losing Bash: %v", err)
				}
				live, statusErr := m.Status(name)
				if statusErr != nil || tc.oldUp != (live == nil) {
					t.Fatalf("previous tunnel: %+v (%v)", live, statusErr)
				}
				if live != nil {
					if !live.Up || tc.preDown && live.Index != serving.Index || m.Ready(t.Context(), name) == tc.preDown {
						t.Fatalf("previous tunnel after rejected restart: %+v", live)
					}
					peers, err := m.PeerStats(t.Context(), name)
					if err != nil || len(peers) != 1 || peers[0].PublicKey.String() != s.Clients[0].PublicKey {
						t.Fatalf("previous peer missing: %v", err)
					}
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func userspaceReplacement(t *testing.T) (string, string) {
	t.Helper()
	kind := "wireguard"
	if _, err := netlink.GenlFamilyGet(kind); err == nil {
		if os.Getenv("E2E_WG_DRIVER") == "userspace" {
			t.Fatal("expected the packaged userspace WireGuard driver")
		}
		kind = "amneziawg"
	}
	if _, err := netlink.GenlFamilyGet(kind); err == nil {
		t.Skip("both replacements select a kernel driver")
	}
	original, err := exec.LookPath(supervisor.Executable(kind))
	if err != nil {
		if os.Getenv("E2E_WG_DRIVER") != "" {
			t.Fatal(err)
		}
		t.Skipf("requires the %s userspace daemon: %v", kind, err)
	}
	return kind, original
}

func TestDownHookChangesDriver(t *testing.T) {
	// The TUN case changes the view of /dev/net for the hook and subsequent
	// starts. Keep that mount private even when the suite runs on a host.
	kind, original := userspaceReplacement(t)
	if os.Getenv("WG_TEST_DOWN_DRIVER") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDownHookChangesDriver$", "-test.v")
		cmd.Env = append(os.Environ(), "WG_TEST_DOWN_DRIVER=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNS}
		out, err := cmd.CombinedOutput()
		if errors.Is(err, unix.EPERM) && os.Getenv("E2E_WG_DRIVER") == "" {
			t.Skip("mount namespace requires CAP_SYS_ADMIN")
		}
		if err != nil {
			t.Fatalf("isolated driver check: %v\n%s", err, out)
		}
		t.Log(string(out))
		return
	}
	// A marker left in the environment cannot establish mount isolation.
	parent, err := os.Stat(fmt.Sprintf("/proc/%d/ns/mnt", os.Getppid()))
	if err != nil {
		t.Fatal(err)
	}
	current, err := os.Stat("/proc/self/ns/mnt")
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(parent, current) {
		t.Fatal("driver fixture shares the parent mount namespace")
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		phase, change string
	}{
		{"PreDown", "executable"}, {"PostDown", "executable"},
		{"PostDown", "previous executable"}, {"PreDown", "repaired by PostDown"},
		{"PreDown", "TUN"}, {"PostDown", "TUN"},
		{"PreDown", "wrong TUN device"}, {"PostDown", "wrong TUN device"},
	} {
		t.Run(tc.phase+"/"+tc.change, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-check-driver"
			dir := t.TempDir()
			private := filepath.Join(dir, "selected-driver")
			if err := os.Symlink(original, private); err != nil {
				t.Fatal(err)
			}
			t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", private)
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			driver := hookPath(t, "DRIVER_LINK", private)
			restore := "ln -sf " + hookPath(t, "DRIVER_SOURCE", original) + " " + driver
			command := "ln -sf /bin/false " + driver
			expected := "executable changed"
			switch tc.change {
			case "repaired by PostDown":
				s.Hooks.PostDown = restore
			case "previous executable":
				command = restore
			case "TUN", "wrong TUN device":
				netDir := t.TempDir()
				if tc.change == "wrong TUN device" {
					if err := os.Symlink("/dev/null", filepath.Join(netDir, "tun")); err != nil {
						t.Fatal(err)
					}
				}
				command = "mount --bind " + hookPath(t, "NET_DIR", netDir) + " /dev/net"
				expected = "/dev/net/tun"
				t.Cleanup(func() {
					if err := unix.Unmount("/dev/net", 0); err != nil && !errors.Is(err, unix.EINVAL) {
						t.Error(err)
					}
				})
			}
			if tc.phase == "PreDown" {
				s.Hooks.PreDown = command
			} else {
				s.Hooks.PostDown = command
			}
			m := testManager(t, dir)
			serving, err := m.StartTunnel(name, kind, s)
			if err != nil {
				t.Fatal(err)
			}
			if tc.change == "previous executable" {
				// Check a distinct working daemon. The down hook then restores
				// the executable that actually ran the previous generation.
				candidate := filepath.Join(dir, "next-driver")
				runCommand(t, "cp", original, candidate)
				runCommand(t, "ln", "-sf", candidate, private)
			}
			s.Hooks = hooks.Commands{}
			device := *s.Device
			device.ListenPort++
			s.Device = &device
			_, err = m.RestartTunnel(name, kind, s)
			if tc.change == "repaired by PostDown" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			retained := tc.phase == "PreDown" || tc.change == "previous executable"
			if err == nil || !strings.Contains(err.Error(), expected) || (m.Outcome(name).Generation == network.Restored) != (tc.change == "previous executable") {
				t.Fatalf("recovery after %s changed %s: %v", tc.phase, tc.change, err)
			}
			live, statusErr := m.Status(name)
			if statusErr != nil || (live != nil) != retained {
				t.Fatalf("previous tunnel: %+v (%v)", live, statusErr)
			}
			if retained {
				if !live.Up || tc.phase == "PreDown" && live.Index != serving.Index || m.Ready(t.Context(), name) != (tc.phase == "PostDown") {
					t.Fatalf("unexpected serving link: %+v", live)
				}
				control, err := m.WireGuardControl(name)
				if err != nil || !control.Userspace {
					t.Fatalf("previous driver: %+v (%v)", control, err)
				}
				stats, err := m.PeerStats(t.Context(), name)
				if err != nil || len(stats) != 1 || stats[0].PublicKey.String() != s.Clients[0].PublicKey {
					t.Fatalf("previous peer missing: %v", err)
				}
			}
		})
	}
}

// Restrict one syscall on this test thread only. Keep the extra lock so Go
// discards the thread, and its filter, after leaving the network namespace.
func denySyscallArgument(t *testing.T, call, argument, value uint32) {
	t.Helper()
	runtime.LockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	// The 64-bit syscall arguments start at byte 16 of seccomp_data.
	offset := 16 + 8*argument
	if binary.NativeEndian.Uint16([]byte{0, 1}) == 1 {
		offset += 4
	}
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: call, Jf: 3},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: offset},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: value, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	if _, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, 0, uintptr(unsafe.Pointer(&program))); errno != 0 {
		t.Fatal(errno)
	}
}

func TestRestartRequiresTUNCreation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ioctl uint32
	}{
		{"TUNGETFEATURES", unix.TUNGETFEATURES},
		{"TUNSETIFF", unix.TUNSETIFF},
		{"TUNSETOWNER", unix.TUNSETOWNER},
		{"TUNSETGROUP", unix.TUNSETGROUP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			kind, _ := userspaceReplacement(t)
			const name = "wg-tun-check"
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			original := startPreparedDriver(t, m, name, kind, s)
			denySyscallArgument(t, unix.SYS_IOCTL, 1, tc.ioctl)
			_, err := m.RestartTunnel(name, kind, s)
			if tc.ioctl != unix.TUNGETFEATURES {
				if !errors.Is(err, unix.EPERM) {
					t.Fatalf("admitted a driver without permission to create a TUN: %v", err)
				}
				if got, err := m.Status(name); err != nil || got == nil || got.Index != original.Index {
					t.Fatalf("original interface after rejection: %+v (%v)", got, err)
				}
			} else if err != nil {
				t.Fatalf("optional TUN query blocked preparation: %v", err)
			}
			if !m.Ready(t.Context(), name) {
				t.Fatal("serving tunnel lost readiness")
			}
			if peers, err := m.PeerStats(t.Context(), name); err != nil || len(peers) != 1 || peers[0].PublicKey.String() != s.Clients[0].PublicKey {
				t.Fatalf("serving peer after restart: %+v (%v)", peers, err)
			}
			links, err := netlink.LinkList()
			if err != nil {
				t.Fatal(err)
			}
			for _, link := range links {
				if link.Type() == "tuntap" && link.Attrs().Name != name {
					t.Fatalf("leaked TUN %q", link.Attrs().Name)
				}
			}
		})
	}
}

func TestActivationReleasesPartiallyCreatedTUN(t *testing.T) {
	enterNetworkNamespace(t)
	kind, _ := userspaceReplacement(t)
	const name = "wg-partial-tun"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	prepared, err := m.PrepareStart(name, kind, s)
	if err != nil {
		t.Fatal(err)
	}
	// The driver has the descriptor but hasn't marked the new link yet.
	denySyscallArgument(t, unix.SYS_IOCTL, 1, unix.TUNSETOWNER)
	if _, err := prepared(); !errors.Is(err, unix.EPERM) {
		t.Fatalf("creation after permission was withdrawn: %v", err)
	}
	if link, err := m.Status(name); err != nil || link != nil {
		t.Fatalf("partial TUN survived failed creation: %+v (%v)", link, err)
	}
}

func TestPreparedStartReportsDriverInspectionFailure(t *testing.T) {
	for _, path := range []string{"filtering", "address change"} {
		t.Run(path, func(t *testing.T) {
			enterNetworkNamespace(t)
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			if path == "filtering" {
				s.Firewall.Enabled = new(true)
			} else {
				s.Clients = testClients(testKey(t))
				s.AddressChanges = []network.AddressChange{{ID: 1, IPv4Address: new("10.8.0.3")}}
			}
			t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", "/missing-vpn-driver")
			denySyscallArgument(t, unix.SYS_SOCKET, 2, unix.NETLINK_GENERIC)
			_, err := m.StartTunnel("wg-driver", "wireguard", s)
			if !errors.Is(err, unix.EPERM) || errors.Is(err, os.ErrNotExist) {
				t.Fatalf("driver inspection denied: %v", err)
			}
		})
	}
}
