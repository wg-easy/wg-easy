//go:build !simhost

package network_test

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Serve the supervisor's inherited UAPI listener. Fail one request at the
// driver boundary while the real TUN and netlink MTU writes remain observable.
func serveTransportFault(t *testing.T, fault string) {
	listener, err := net.FileListener(os.NewFile(4, "uapi"))
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, listener)
	pad, key := "0", ""
	observeMTU := func() {
		link, err := netlink.LinkByName("wg-mtu-verify")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(os.Getenv("WG_TEST_MTU_OBSERVATION"), []byte(fmt.Sprint(link.Attrs().MTU)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for {
		c, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		input := bufio.NewScanner(c)
		reply := "errno=0\n\n"
		for input.Scan() && input.Text() != "" {
			k, v, _ := strings.Cut(input.Text(), "=")
			switch k {
			case "private_key":
				key = "private_key=" + v + "\n"
			case "get":
				reply = key + "listen_port=51820\nh1=1\nh2=2\nh3=3\nh4=4\ns4=" + pad + "\n" + reply
				if pad == "16" && fault == "verification" {
					observeMTU()
					reply, fault = "", ""
				}
			case "s4":
				if v != "16" || fault == "verification" || fault == "" {
					pad = v
				} else {
					observeMTU()
					switch fault {
					case "reject":
						reply = "errno=-22\n\n"
					case "lost acknowledgement":
						pad, reply = v, ""
					case "ignored":
						// The driver acknowledges the write but retains S4.
					}
					fault = ""
				}
			}
		}
		_, _ = fmt.Fprint(c, reply)
		_ = c.Close()
	}
}

func TestTransportFailureBeforeMTUIncrease(t *testing.T) {
	if fault := os.Getenv("WG_TEST_TRANSPORT_FAULT"); fault != "" {
		serveTransportFault(t, fault)
		return
	}
	for _, fault := range []string{"reject", "lost acknowledgement", "verification", "ignored"} {
		t.Run(fault, func(t *testing.T) {
			enterNetworkNamespace(t)
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			driver := filepath.Join(t.TempDir(), "driver")
			if err := os.WriteFile(driver, []byte("#!/bin/sh\nexec \"$WG_TEST_BINARY\" -test.run=^TestTransportFailureBeforeMTUIncrease$\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("WG_TEST_BINARY", binary)
			t.Setenv("WG_TEST_TRANSPORT_FAULT", fault)
			observation := filepath.Join(t.TempDir(), "mtu")
			t.Setenv("WG_TEST_MTU_OBSERVATION", observation)
			t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", driver)
			const name = "wg-mtu-verify"
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.MTU = 1300
			if fault == "lost acknowledgement" {
				s.MTU = 0
				s.Hooks.PostUp = "ip link set {{interface}} mtu 1300"
			}
			original, err := network.StartUserspaceForTest(m, name, vpn.AmneziaWG, s)
			if err != nil {
				t.Fatal(err)
			}
			s.Device.Amnezia = &vpn.AmneziaSettings{S4: new(100)}
			if err := m.ApplySettings(name, s); err != nil {
				t.Fatal(err)
			}
			s.MTU, s.Device.Amnezia = 1400, &vpn.AmneziaSettings{S4: new(16)}
			if err := m.ApplySettings(name, s); err == nil {
				t.Errorf("accepted an unverified transport change")
			}
			if got, err := os.ReadFile(observation); err != nil || string(got) != "1300" {
				t.Fatalf("live MTU at fault injection was %q (%v), want 1300", got, err)
			}
			check := func(mtu, pad int, next network.Action) {
				t.Helper()
				d, err := vpn.OpenDevice(t.Context(), m, name)
				if err != nil {
					t.Fatal(err)
				}
				d.Release()
				link, err := m.Status(name)
				if err != nil || link == nil || link.Index != original.Index || link.MTU != mtu || d.S4 != pad {
					t.Fatalf("live link %+v (%v), S4=%d, want MTU %d S4=%d", link, err, d.S4, mtu, pad)
				}
				if got := m.Outcome(name); !got.Ready || got.Next != next {
					t.Fatalf("after transport change: %+v", got)
				}
			}
			check(1300, 100, network.Sync)
			if fault == "lost acknowledgement" {
				// An unrelated automatic save must preserve the PostUp override.
				s.MTU, s.Device.Amnezia = 0, &vpn.AmneziaSettings{S4: new(100)}
				if err := m.ApplySettings(name, s); err != nil {
					t.Fatal(err)
				}
				check(1300, 100, network.Maintain)
				s.MTU, s.Device.Amnezia = 1400, &vpn.AmneziaSettings{S4: new(16)}
			}
			if err := m.ApplySettings(name, s); err != nil {
				t.Fatal(err)
			}
			check(1400, 16, network.Maintain)
		})
	}
}
