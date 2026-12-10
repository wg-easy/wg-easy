package network_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"golang.org/x/sys/unix"
)

func TestColdConfigExportTarget(t *testing.T) {
	for _, target := range []string{"directory", "bind mount", "symlink to directory"} {
		t.Run(target, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-export"
			dir := t.TempDir()
			path := filepath.Join(dir, name+".conf")
			m := testManager(t, dir)
			s := testStartup(t)
			s.Hooks.PreUp = "true"
			var want error
			switch target {
			case "directory":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
				want = unix.EISDIR
			case "bind mount":
				if err := os.WriteFile(path, []byte("operator file"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := unix.Mount(path, path, "", unix.MS_BIND, ""); err != nil {
					if errors.Is(err, unix.EPERM) && os.Getenv("E2E_WG_DRIVER") == "" {
						t.Skip("bind mount requires CAP_SYS_ADMIN")
					}
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := unix.Unmount(path, 0); err != nil {
						t.Error(err)
					}
				})
				want = state.ErrConfigBusy
			case "symlink to directory":
				if err := os.Symlink(dir, path); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.CheckStart(name, "wireguard", nil, s); !errors.Is(err, want) {
				t.Fatalf("check before renumbering: %v, want %v", err, want)
			}
			if target == "symlink to directory" {
				if got, err := os.Readlink(path); err != nil || got != dir {
					t.Fatalf("check changed the export: %q, %v", got, err)
				}
				if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
					t.Fatal(err)
				}
				if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
					t.Fatalf("start did not replace the symlink: %v", err)
				}
			}
		})
	}
}

func TestDownHookChangesConfigExport(t *testing.T) {
	for _, phase := range []string{"after preparation", "PreDown blocks", "PostDown blocks", "PostDown repairs", "PreDown repairs"} {
		t.Run(phase, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-export"
			dir := t.TempDir()
			path := filepath.Join(dir, name+".conf")
			m := testManager(t, dir)
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			block := fmt.Sprintf("rm %q && mkdir %q", path, path)
			repair := fmt.Sprintf("rmdir %q", path)
			switch phase {
			case "PreDown blocks":
				s.Hooks.PreDown = block
			case "PostDown blocks":
				s.Hooks.PostDown = block
			case "PostDown repairs":
				s.Hooks.PreDown, s.Hooks.PostDown = block, repair
			case "PreDown repairs":
				s.Hooks.PreDown = repair
			}
			original, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			if phase == "PreDown repairs" {
				runCommand(t, "sh", "-ec", block)
			}
			pool := *s.Network
			pool.IPv4CIDR = "10.19.0.0/24"
			s.Network = &pool
			s.ReplacementClients = append([]network.ClientSettings(nil), s.Clients...)
			s.ReplacementClients[0].IPv4Address = "10.19.0.2"
			s.Hooks = hooks.Commands{PreUp: "true"}
			if _, err := m.PrepareRestart(name, nil, s); err != nil {
				t.Fatal(err)
			}
			if phase == "after preparation" {
				runCommand(t, "sh", "-ec", block)
			}
			err = m.Recover(name, true)
			if strings.HasSuffix(phase, "repairs") {
				if err != nil {
					t.Fatal(err)
				}
				s.Clients = s.ReplacementClients
				if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
					t.Fatal(err)
				}
				return
			}
			retained := phase != "PostDown blocks"
			if !errors.Is(err, unix.EISDIR) || errors.Is(err, network.ErrRestartRejected) != retained {
				t.Fatalf("restart after %s: %v", phase, err)
			}
			link, err := m.Status(name)
			if err != nil {
				t.Fatal(err)
			}
			if retained {
				if link == nil || !link.Up || link.Index != original.Index || m.Ready(t.Context(), name) != (phase == "after preparation") {
					t.Fatalf("lost serving link: %+v", link)
				}
				if peers := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(peers, s.Clients[0].PublicKey) || !strings.Contains(peers, "10.8.0.2/32") {
					t.Fatalf("lost serving peer: %s", peers)
				}
			} else if link != nil {
				t.Fatalf("reported serving link after PostDown: %+v", link)
			}
		})
	}
}
