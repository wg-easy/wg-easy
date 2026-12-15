package network_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/api"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"golang.org/x/sys/unix"
)

func TestRestartChecksNewLinkIPv6(t *testing.T) {
	const name = "wg-v6-default"
	t.Run("cold renumber check", func(t *testing.T) {
		enterNetworkNamespace(t)
		setNamespaceSysctl(t, "sys/net/ipv6/conf/default/disable_ipv6", "1")
		m := testManager(t, t.TempDir())
		s := testStartup(t)
		for _, tc := range []struct {
			preUp, postUp     string
			ipv4Only, allowed bool
		}{
			{"{{mtu}}", "", false, false},
			{"", "true", false, false},
			{"true", "", false, true},
			{"", "", true, true},
		} {
			s.DisableIPv6, s.Hooks.PreUp, s.Hooks.PostUp = tc.ipv4Only, tc.preUp, tc.postUp
			params, err := json.Marshal(struct {
				network.Startup
				Name string `json:"name"`
				Kind string `json:"kind"`
			}{s, name, "wireguard"})
			if err != nil {
				t.Fatal(err)
			}
			request := fmt.Sprintf(`{"id":1,"method":"tunnel.prepare","params":%s}`, params)
			var reply struct {
				Error  string
				Result string
			}
			// EOF cancels the userspace driver probe. Keep the session open
			// until the manager has replied, as the real caller does.
			server, client := net.Pipe()
			result := make(chan error, 1)
			go func() {
				defer client.Close()
				if _, err := fmt.Fprintln(client, request); err != nil {
					result <- err
					return
				}
				result <- json.NewDecoder(client).Decode(&reply)
			}()
			if err := api.Serve(server, server, m); err != nil {
				t.Fatal(err)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if (reply.Result != "") != tc.allowed || (!tc.allowed && !strings.Contains(reply.Error, "disable_ipv6")) {
				t.Fatalf("cold check %+v: %+v", tc, reply)
			}
		}
	})
	for _, phase := range []string{"prepare", "recover", "PreDown", "PostDown"} {
		t.Run(phase, func(t *testing.T) {
			enterNetworkNamespace(t)
			proc := writableIPv6Conf(t)
			dir := t.TempDir()
			m := testManager(t, dir)
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			log := filepath.Join(dir, "down-hooks")
			switch phase {
			case "PreDown":
				s.Hooks.PreDown = fmt.Sprintf("echo 1 > %q && echo ran >> %q", filepath.Join(proc, "default/disable_ipv6"), log)
			case "PostDown":
				s.Hooks.PostDown = fmt.Sprintf("echo 1 > %q && echo ran >> %q", filepath.Join(proc, "default/disable_ipv6"), log)
			}
			original, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			s.Hooks.PreDown, s.Hooks.PostDown = "", ""
			s.Hooks.PreUp, s.Hooks.PostUp = "{{mtu}}", "true"
			originalLink, err := netlink.LinkByName(name)
			if err != nil {
				t.Fatal(err)
			}
			group := originalLink.Attrs().Group
			pools := *s.Network
			pools.IPv6CIDR = "fd09::/64"
			s.Network = &pools
			s.ReplacementClients = append([]network.ClientSettings(nil), s.Clients...)
			s.ReplacementClients[0].IPv6Address = "fd09::2"
			if phase == "prepare" {
				setNamespaceSysctl(t, "sys/net/ipv6/conf/default/disable_ipv6", "1")
			}
			_, err = m.PrepareRestart(name, nil, s)
			if phase != "prepare" {
				if err != nil {
					t.Fatal(err)
				}
				if phase == "recover" {
					setNamespaceSysctl(t, "sys/net/ipv6/conf/default/disable_ipv6", "1")
				}
				err = m.Recover(name, true)
			}
			if err == nil || !strings.Contains(err.Error(), "disable_ipv6") {
				t.Fatalf("%s accepted a replacement that cannot assign its IPv6 address: %v", phase, err)
			}
			if phase != "prepare" && errors.Is(err, network.ErrRestartRejected) != (phase != "PostDown") {
				t.Fatalf("wrong serving-state result after %s: %v", phase, err)
			}
			checkRejected := func() {
				t.Helper()
				live, err := m.Status(name)
				if err != nil {
					t.Fatal(err)
				}
				if phase == "PostDown" {
					if live != nil || m.Ready(t.Context(), name) {
						t.Fatalf("reported a serving generation after PostDown: %+v", live)
					}
				} else {
					// PreDown may have changed forwarding on the serving link.
					ready := m.Ready(t.Context(), name)
					if live == nil || !live.Owned || !live.Up || live.Index != original.Index || ready != (phase != "PreDown") {
						t.Fatalf("lost serving link: %+v", live)
					}
					if link, err := netlink.LinkByName(name); err != nil || link.Attrs().Group != group {
						t.Fatalf("changed generation on rejection: %+v (%v)", link, err)
					}
					if got := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(got, s.Clients[0].PublicKey) || !strings.Contains(got, "fd08::2/128") || strings.Contains(got, "fd09::2") {
						t.Fatalf("serving peer addresses changed: %s", got)
					}
				}
			}
			checkRejected()
			if phase == "PreDown" || phase == "PostDown" {
				warm := phase == "PreDown"
				if !warm {
					s.Clients = s.ReplacementClients
				}
				if _, err := m.PrepareStart(name, "wireguard", warm, true, nil, s); err == nil || !strings.Contains(err.Error(), "disable_ipv6") {
					t.Fatalf("second rejection after %s: %v", phase, err)
				}
				checkRejected()
				if data, err := os.ReadFile(log); err != nil || string(data) != "ran\n" {
					t.Fatalf("down hook after two rejections = %q (%v)", data, err)
				}
				setNamespaceSysctl(t, "sys/net/ipv6/conf/default/disable_ipv6", "0")
				ticket, err := m.PrepareStart(name, "wireguard", warm, true, nil, s)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := m.Activate(name, "wireguard", ticket); err != nil {
					t.Fatal(err)
				}
				if link, err := netlink.LinkByName(name); err != nil || link.Attrs().Group == group || !m.Ready(t.Context(), name) {
					t.Fatalf("replacement did not start: %+v (%v)", link, err)
				}
				if got := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(got, s.Clients[0].PublicKey) || !strings.Contains(got, "fd09::2/128") || strings.Contains(got, "fd08::2") {
					t.Fatalf("incorrect replacement peer: %s", got)
				}
				if data, err := os.ReadFile(log); err != nil || string(data) != "ran\n" {
					t.Fatalf("down hook on retry = %q (%v)", data, err)
				}
			}
		})
	}
	for _, mode := range []string{"IPv4 only", "cold PreUp enables IPv6", "PreUp enables IPv6", "PreDown restores default", "PostDown restores default"} {
		t.Run(mode, func(t *testing.T) {
			enterNetworkNamespace(t)
			proc := writableIPv6Conf(t)
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			knob := filepath.Join(proc, "default/disable_ipv6")
			switch mode {
			case "PreDown restores default":
				s.Hooks.PreDown = fmt.Sprintf("echo 0 > %q", knob)
			case "PostDown restores default":
				s.Hooks.PreDown = fmt.Sprintf("echo 1 > %q", knob)
				s.Hooks.PostDown = fmt.Sprintf("echo 0 > %q", knob)
			}
			warm := mode != "cold PreUp enables IPv6"
			if warm {
				if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "PostDown restores default" {
				setNamespaceSysctl(t, "sys/net/ipv6/conf/default/disable_ipv6", "1")
			}
			s.Hooks.PreDown, s.Hooks.PostDown = "", ""
			switch mode {
			case "IPv4 only":
				s.DisableIPv6 = true
			case "PreUp enables IPv6", "cold PreUp enables IPv6":
				s.Hooks.PreUp = fmt.Sprintf("echo 0 > %q", filepath.Join(proc, "%i/disable_ipv6"))
			}
			ticket, err := m.PrepareStart(name, "wireguard", warm, true, nil, s)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.Activate(name, "wireguard", ticket); err != nil {
				t.Fatal(err)
			}
			if addrs := runCommand(t, "ip", "-6", "addr", "show", "dev", name); strings.Contains(addrs, "fd08::1/64") == s.DisableIPv6 {
				t.Fatalf("unexpected replacement addresses: %s", addrs)
			}
		})
	}
}

// Hooks run as separate processes and also need a writable view of the
// namespace's per-interface sysctls when Docker mounts /proc/sys read-only.
func writableIPv6Conf(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := unix.Mount("proc", dir, "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(dir, 0); err != nil {
			t.Error(err)
		}
	})
	return filepath.Join(dir, "sys/net/ipv6/conf")
}
