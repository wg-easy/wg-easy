package network_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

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
	m := testManager(t, dir)
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	s.Clients = testClients(testKey(t))
	rules := filepath.Join(dir, "operator.rules")
	if err := os.WriteFile(rules, []byte("*filter\n:"+chain+" - [0:0]\n-A "+chain+" -j RETURN\nCOMMIT\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s.Hooks.PostDown = fmt.Sprintf("iptables-restore --noflush < %q", rules)
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	pool := *s.Network
	pool.IPv4CIDR = "10.19.0.0/24"
	s.Network = &pool
	s.ReplacementClients = append([]network.ClientSettings(nil), s.Clients...)
	s.ReplacementClients[0].IPv4Address = "10.19.0.2"
	// Startup checks ownership before it can run even a PreUp that removes the chain.
	s.Hooks = hooks.Commands{PreUp: "iptables -F " + chain + " && iptables -X " + chain}
	if _, err := m.PrepareRestart(name, nil, s); err != nil {
		t.Fatal(err)
	}
	err := m.Recover(name, true)
	if err == nil {
		s.Clients = s.ReplacementClients
		_, startErr := m.StartTunnel(name, "wireguard", s)
		t.Fatalf("recovery accepted operator chain before renumbering; replacement start returned %v", startErr)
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
	s.Clients = s.ReplacementClients
	s.Hooks = hooks.Commands{}
	if err := m.CheckStart(name, "wireguard", nil, s); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(got, "10.19.0.2/32") {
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
			private := filepath.Join(dir, "bash")
			if err := os.Symlink(bash, private); err != nil {
				t.Fatal(err)
			}
			remove, err := exec.LookPath("unlink")
			if err != nil {
				t.Fatal(err)
			}
			down := fmt.Sprintf("%q %q", remove, private)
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
			s.ReplacementClients = append([]network.ClientSettings(nil), s.Clients...)
			s.ReplacementClients[0].IPv4Address = "10.19.0.2"
			s.Hooks = hooks.Commands{PreUp: "{{mtu}}", PostUp: "{{mtu}}", PostDown: "true"}
			if tc.nextUp {
				s.Hooks.PostUp = "{{device}}"
			}
			t.Setenv("PATH", dir)
			if _, err := m.PrepareRestart(name, nil, s); err != nil {
				t.Fatal(err)
			}
			err = m.Recover(name, true)
			if tc.nextUp || tc.remainingPostDown {
				if err == nil || !strings.Contains(err.Error(), "bash") || errors.Is(err, network.ErrRestartRejected) == tc.oldUp {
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
				s.Clients = s.ReplacementClients
				if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
					t.Fatalf("startup with only a down hook: %v", err)
				}
			}
		})
	}
}

func TestDownHookChangesDriver(t *testing.T) {
	// The TUN case changes the view of /dev/net for the hook and subsequent
	// starts. Keep that mount private even when the suite runs on a host.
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
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		t.Fatal(err)
	}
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
			m := testManager(t, dir)
			command := fmt.Sprintf("ln -sf /bin/false %q", private)
			expected := "executable changed"
			switch tc.change {
			case "repaired by PostDown":
				s.Hooks.PostDown = fmt.Sprintf("ln -sf %q %q", original, private)
			case "previous executable":
				command = fmt.Sprintf("ln -sf %q %q", original, private)
			case "TUN", "wrong TUN device":
				netDir := t.TempDir()
				if tc.change == "wrong TUN device" {
					if err := os.Symlink("/dev/null", filepath.Join(netDir, "tun")); err != nil {
						t.Fatal(err)
					}
				}
				command = fmt.Sprintf("mount --bind %q /dev/net", netDir)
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
			if _, err := m.PrepareRestart(name, nil, s); err != nil {
				t.Fatal(err)
			}
			err = m.Recover(name, true)
			if tc.change == "repaired by PostDown" {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := m.StartTunnel(name, kind, s); err != nil {
					t.Fatalf("replacement with the restored executable: %v", err)
				}
				return
			}
			retained := tc.phase == "PreDown" || tc.change == "previous executable"
			if err == nil || !strings.Contains(err.Error(), expected) || errors.Is(err, network.ErrRestartRejected) != retained {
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
