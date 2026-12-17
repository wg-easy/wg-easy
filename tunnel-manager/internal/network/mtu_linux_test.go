//go:build !simhost

package network

import (
	"errors"
	"net/netip"
	"os/exec"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// FailNextMTUWrite sends an invalid MTU to the real kernel for one write.
func FailNextMTUWrite(m *Manager) {
	m.writeMTU = func(link *Status, _ int) error {
		m.writeMTU = m.setMTU
		return m.setMTU(link, -1)
	}
}

func TestMTUFallbackEndpointScope(t *testing.T) {
	vrfs := map[int]uint32{10: 1001, 20: 1002}
	links := map[int]*netlink.LinkAttrs{11: {MasterIndex: 10}, 21: {MasterIndex: 20}}
	blue := fallbackEndpoint(netip.MustParseAddr("2001:db8:1::2%10"), vrfs, links)
	red := fallbackEndpoint(netip.MustParseAddr("2001:db8:2::2%20"), vrfs, links)
	linkLocal := fallbackEndpoint(netip.MustParseAddr("fe80::2%11"), vrfs, links)
	endpoints := []mtuEndpoint{blue, red, linkLocal}
	for _, tc := range []struct {
		prefix    string
		table     uint32
		index     int
		vrf, want bool
	}{
		{"2001:db8:1::/64", 1001, 11, true, true},
		{"2001:db8:1::/64", 1002, 21, true, false},
		{"2001:db8:2::/64", 1001, 11, true, false},
		{"2001:db8:1::/64", 1002, 21, false, true}, // Explicit policy rule.
		{"fe80::/64", 1001, 11, true, true},
		{"fe80::/64", 1001, 12, true, false},
	} {
		route := mtuRoute{prefix: netip.MustParsePrefix(tc.prefix), table: tc.table}
		if got := route.matchesEndpoint(endpoints, tc.index, func(ep mtuEndpoint) bool { return !tc.vrf || ep.vrf == tc.table }); got != tc.want {
			t.Errorf("%s in table %d on link %d (l3mdev %t): got %t", tc.prefix, tc.table, tc.index, tc.vrf, got)
		}
	}
}

func TestPassiveMTUUsesUsableDefaultsPerFamily(t *testing.T) {
	EnterNetworkNamespace(t)
	ip := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %v: %s (%v)", args, out, err)
		}
	}
	ip("link", "add", "wan", "type", "dummy")
	ip("link", "set", "wan", "up")
	ip("route", "add", "default", "dev", "wan", "mtu", "1500")
	ip("-6", "route", "add", "default", "dev", "wan", "mtu", "1500")
	ip("route", "add", "default", "tos", "0x10", "dev", "wan", "mtu", "1300")
	if got, err := (routeEndpoints{}).mtuInputs(1, 64).detect("wg-mtu", false); err != nil || got != 1356 {
		t.Fatalf("TOS-specific route changed passive MTU: %d (%v), want 1356", got, err)
	}
	ip("route", "replace", "default", "dev", "wan", "mtu", "1400")
	ip("-6", "route", "add", "default", "from", "2001:db8:55::/64", "dev", "wan", "mtu", "1280")
	inputs := routeEndpoints{}.mtuInputs(1, 60)
	if got, err := inputs.detect("wg-mtu", false); err != nil || got != 1280 {
		t.Fatalf("passive inner MTU = %d (%v), want 1280", got, err)
	}
	ip("-6", "addr", "add", "2001:db8:55::1/64", "dev", "wan", "nodad")
	if _, err := inputs.detect("wg-mtu", false); !errors.Is(err, ErrAutomaticMTU) {
		t.Fatalf("missed usable source-specific default: %v", err)
	}
}

func TestMTUPreflightUsesVRFDefault(t *testing.T) {
	EnterNetworkNamespace(t)
	ip := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %v: %s (%v)", args, out, err)
		}
	}
	for i, vrf := range []string{"blue", "red"} {
		if err := netlink.LinkAdd(&netlink.Vrf{LinkAttrs: netlink.LinkAttrs{Name: vrf}, Table: uint32(1001 + i)}); err != nil {
			if errors.Is(err, unix.EOPNOTSUPP) {
				t.Skip("requires kernel VRF support")
			}
			t.Fatal(err)
		}
		ip("link", "set", vrf, "up")
		wan := vrf + "-wan"
		ip("link", "add", wan, "type", "dummy")
		ip("link", "set", wan, "master", vrf)
		ip("link", "set", wan, "up")
		ip("-6", "addr", "add", "2001:db8:1::1/64", "dev", wan, "nodad")
	}
	const dst = "2001:db8::2/128"
	ip("-6", "route", "add", dst, "vrf", "blue", "dev", "blue-wan")
	ip("-6", "route", "add", "default", "vrf", "red", "dev", "red-wan", "mtu", "1280")
	// MTU detection only reads link attributes. A dummy stands in for a
	// kernel tunnel even on hosts that run WireGuard in userspace.
	const name = "wg-vrf-mtu"
	if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}); err != nil {
		t.Fatal(err)
	}
	paths := routeEndpoints{endpoints: []netip.AddrPort{netip.MustParseAddrPort("[2001:db8::2%blue]:51820")}}
	inputs := paths.mtuInputs(1, 64)
	inputs.routesMayDisappear = true
	if mtu, err := inputs.detect(name, false); err != nil || mtu != 1356 {
		t.Fatalf("default in an unrelated VRF affected MTU: %d (%v)", mtu, err)
	}
	inputs.unknownEndpoint = true
	if _, err := inputs.detect(name, false); !errors.Is(err, ErrAutomaticMTU) {
		t.Fatalf("unknown endpoint missed the narrow default: %v", err)
	}
	ip("-6", "route", "del", "default", "vrf", "red", "dev", "red-wan")
	ip("-6", "route", "add", "2001:db8::/64", "vrf", "red", "dev", "red-wan", "mtu", "1280")
	if mtu, err := inputs.detect(name, false); err != nil || mtu != 1356 {
		t.Fatalf("unknown endpoint let an unrelated specific route constrain MTU: %d (%v)", mtu, err)
	}
	inputs.unknownEndpoint = false
	for _, prefix := range []string{"default", "2001:db8::/64"} {
		ip("-6", "route", "add", prefix, "vrf", "blue", "dev", "blue-wan", "mtu", "1280")
		if _, err := inputs.detect(name, false); !errors.Is(err, ErrAutomaticMTU) {
			t.Fatalf("preflight missed the VRF member's narrow %s: %v", prefix, err)
		}
		ip("-6", "route", "del", prefix, "vrf", "blue", "dev", "blue-wan")
	}
}

func TestMTUAfterRemovalUsesScopedIPv6Metrics(t *testing.T) {
	EnterNetworkNamespace(t)
	ip := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %v: %s (%v)", args, out, err)
		}
	}
	for _, name := range []string{"wide", "narrow", "departing"} {
		ip("link", "add", name, "type", "dummy")
		ip("link", "set", name, "up")
	}
	ip("-6", "addr", "add", "fd08::1/64", "dev", "departing", "nodad")
	ip("-6", "addr", "add", "2001:db8:1::1/64", "dev", "wide", "nodad")
	ip("-6", "addr", "add", "2001:db8:2::1/64", "dev", "narrow", "nodad")
	ip("link", "set", "narrow", "mtu", "1280")
	ip("-6", "addr", "add", "fd09::1/64", "dev", "departing", "nodad")
	ip("-6", "route", "add", "fd09::/48", "metric", "100", "mtu", "1480", "nexthop", "via", "2001:db8:1::2", "dev", "wide", "nexthop", "via", "2001:db8:2::2", "dev", "narrow")
	ip("-6", "route", "add", "fd08::/48", "dev", "narrow", "metric", "200", "mtu", "1280")
	ip("-6", "route", "add", "fd08::/48", "dev", "wide", "metric", "100", "mtu", "1500")
	link, err := netlink.LinkByName("departing")
	if err != nil {
		t.Fatal(err)
	}
	for _, departing := range []bool{true, false} {
		if !departing {
			ip("link", "del", "departing")
		}
		for _, tc := range []struct {
			address string
			narrow  bool
		}{
			{"fd08::77", false},
			{"fd08::77%narrow", true},
			{"fd09::77%wide", false},
			{"fd09::77%narrow", true},
			{"fd09::77", true},
		} {
			peer := netip.AddrPortFrom(netip.MustParseAddr(tc.address), 51821)
			inputs := routeEndpoints{endpoints: []netip.AddrPort{peer}, listenPort: 51820}.mtuInputs(1, 16)
			wantNarrow := tc.narrow
			wantWide := 1404
			if strings.HasPrefix(tc.address, "fd09:") {
				wantWide = 1384 // The ECMP route MTU is below the 1500-byte fallback.
			}
			if departing {
				inputs.departingIndex = link.Attrs().Index
			} else if tc.address == "fd09::77" {
				// Preflight allows for both equal-cost paths. After removal the
				// kernel hashes this particular flow to one of them.
				out, err := exec.Command("ip", "-6", "route", "get", tc.address, "ipproto", "udp", "sport", "51820", "dport", "51821").CombinedOutput()
				if err != nil || !strings.Contains(string(out), "dev narrow") && !strings.Contains(string(out), "dev wide") {
					t.Fatalf("independent ECMP lookup: %s (%v)", out, err)
				}
				wantNarrow = strings.Contains(string(out), "dev narrow")
			}
			mtu, err := inputs.detect("departing", false)
			if wantNarrow && !errors.Is(err, ErrAutomaticMTU) || !wantNarrow && (err != nil || mtu != wantWide) {
				t.Fatalf("departing=%t %s: got MTU %d (%v)", departing, peer, mtu, err)
			}
		}
	}
}

// LoseNextMTUAck lets the kernel change the live link before reporting an
// error. The observer sees the device immediately before any rollback write.
func LoseNextMTUAck(m *Manager, beforeRollback func(int) error) {
	m.writeMTU = func(link *Status, mtu int) error {
		m.writeMTU = func(current *Status, restore int) error {
			m.writeMTU = m.setMTU
			if err := beforeRollback(restore); err != nil {
				return err
			}
			return m.setMTU(current, restore)
		}
		if err := m.setMTU(link, mtu); err != nil {
			return err
		}
		return unix.EIO
	}
}
