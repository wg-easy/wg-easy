package network

import (
	"errors"
	"net/netip"
	"os/exec"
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
	ip("route", "add", "default", "dev", "wan", "mtu", "1400")
	ip("-6", "route", "add", "default", "dev", "wan", "mtu", "1500")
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
