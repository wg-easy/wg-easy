//go:build !simhost

package network

import (
	"context"
	"errors"
	"math"
	"net/netip"
	"os/exec"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/netlinkctx"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"golang.org/x/sys/unix"
)

// FailNextMTUWrite sends an invalid MTU to the real kernel for one write.
func FailNextMTUWrite(m *Manager) {
	m.writeMTU = func(link *Status, _ int) error {
		m.writeMTU = m.setMTU
		return m.setMTU(link, math.MaxInt32)
	}
}

// Inspect the driver at the instant a live change reaches the link.
func BeforeNextMTUWrite(m *Manager, inspect func(int) error) {
	m.writeMTU = func(link *Status, mtu int) error {
		m.writeMTU = m.setMTU
		if err := inspect(mtu); err != nil {
			return err
		}
		return m.setMTU(link, mtu)
	}
}

func TestMTUReadCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	paths := routeEndpoints{endpoints: []netip.AddrPort{netip.MustParseAddrPort("192.0.2.1:51820")}}
	check := func(operation string, err error) {
		t.Helper()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s ignored operation cancellation: %v", operation, err)
		}
	}
	_, err := paths.mtuInputs(1, 16).detect(ctx, "wg-mtu", false)
	check("link dump", err)
	_, err = paths.lookupRoute(ctx, paths.endpoints[0], 0)
	check("UDP path", err)
	_, err = endpointZoneLink(ctx, "lo")
	check("scoped link", err)
	_, err = readMTURoutes(ctx, nil, nil, unix.AF_INET, policy.PrefixLookups{}, 0, true)
	check("route dump", err)
	_, err = (routeTable{id: mainTable}).readAfterTeardown(ctx, 0, hookRouteChanges{}, true)
	check("replacement routes", err)
	_, err = readMTUSources(ctx, nil, nil, unix.AF_INET6)
	check("source addresses", err)
	_, _, err = (mtuPaths{{}}).afterRemoval(ctx, policy.PrefixLookups{}, policy.SocketRules{}, mtuEndpoint{}, &mtuInputs{})
	check("post-removal matching", err)
	_, err = (mtuPaths{{}}).smallest(ctx, policy.PrefixLookups{}, nil, true)
	check("fallback matching", err)
	_, err = readNexthops(ctx)
	check("nexthop objects", err)
	_, err = policy.LookupPrefixes(ctx, false, nil, nil, 0)
	check("policy prefixes", err)
	_, err = policy.SocketMarks(ctx, true, true)
	check("socket marks", err)
	_, err = paths.departingGateway.SocketRules(ctx, false)
	check("socket rules", err)
}

func TestCancelDuringRouteScan(t *testing.T) {
	EnterNetworkNamespace(t)
	if out, err := exec.Command("ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
		t.Fatalf("bring up loopback: %s (%v)", out, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observed := false
	err := netlinkctx.WalkRouteTable(ctx, unix.AF_INET, unix.RT_TABLE_LOCAL, func([]byte) bool {
		observed = true
		cancel()
		return true
	})
	if !observed || !errors.Is(err, context.Canceled) {
		t.Fatalf("route scan observed=%t: %v", observed, err)
	}
	local := routeTable{id: unix.RT_TABLE_LOCAL}
	if live, err := local.read(t.Context(), 0, true); err != nil || len(live) == 0 {
		t.Fatalf("fresh route scan after cancellation: %v (%v)", live, err)
	}
}

func TestMTUFallbackEndpointScope(t *testing.T) {
	vrfs := map[int]uint32{10: 1001, 20: 1002}
	links := map[int]*netlink.LinkAttrs{11: {MasterIndex: 10}, 21: {MasterIndex: 20}}
	blue := fallbackEndpoint(t.Context(), netip.MustParseAddr("2001:db8:1::2%10"), vrfs, links)
	red := fallbackEndpoint(t.Context(), netip.MustParseAddr("2001:db8:2::2%20"), vrfs, links)
	member := fallbackEndpoint(t.Context(), netip.MustParseAddr("2001:db8:1::2%11"), vrfs, links)
	if member.index != 11 || member.vrf != blue.vrf {
		t.Fatal("VRF member lost its OIF or table:", member)
	}
	source := netip.MustParsePrefix("2001:db8:3::/64")
	sources := []mtuSource{{source.Addr().Next(), red.vrf}}
	if sourceMatches(sources, source, links[11], vrfs) || !sourceMatches(sources, source, links[21], vrfs) {
		t.Fatal("source-specific route crossed a VRF boundary")
	}
	linkLocal := fallbackEndpoint(t.Context(), netip.MustParseAddr("fe80::2%11"), vrfs, links)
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

func TestPaddedMTUAfterTerminalRoute(t *testing.T) {
	EnterNetworkNamespace(t)
	ip := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %v: %s (%v)", args, out, err)
		}
	}
	for _, dev := range []string{"wan", "departing"} {
		ip("link", "add", dev, "type", "dummy")
		ip("link", "set", dev, "up")
	}
	ip("addr", "add", "192.0.2.1/24", "dev", "wan")
	ip("route", "add", "default", "dev", "wan")
	ip("route", "add", "198.51.100.77/32", "dev", "departing")
	link, err := netlink.LinkByName("departing")
	if err != nil {
		t.Fatal(err)
	}
	paths := routeEndpoints{
		endpoints:      []netip.AddrPort{netip.MustParseAddrPort("198.51.100.77:51821")},
		departingIndex: link.Attrs().Index, listenPort: 51820,
	}
	inputs := paths.mtuInputs(1, 64)
	for _, action := range []string{"blackhole", "prohibit", "unreachable"} {
		ip("route", "add", action, "198.51.100.0/24")
		if _, err := inputs.detect(t.Context(), "departing", false); !errors.Is(err, ErrAutomaticMTU) {
			t.Fatalf("masked %s route accepted: %v", action, err)
		}
		ip("route", "del", action, "198.51.100.0/24")
	}
	if mtu, err := inputs.detect(t.Context(), "departing", false); err != nil || mtu != 1376 {
		t.Fatalf("surviving default: %d (%v)", mtu, err)
	}
	// A reply can have a selected IPv4 source. The first lookup does
	// not, so the narrow reply path alone cannot prove reachability.
	ip("rule", "add", "pref", "100", "from", "192.0.2.1", "lookup", "500")
	ip("route", "add", "default", "table", "500", "dev", "wan", "mtu", "1410")
	if mtu, err := inputs.detect(t.Context(), "departing", false); err != nil || mtu != 1286 {
		t.Errorf("reply path via selected source: %d (%v)", mtu, err)
	}
	// The set of local addresses can change during replacement. Keep
	// the candidate reply MTU even for a source not currently assigned.
	ip("rule", "del", "pref", "100")
	ip("rule", "add", "pref", "100", "from", "192.0.2.99", "lookup", "500")
	if mtu, err := inputs.detect(t.Context(), "departing", false); err != nil || mtu != 1286 {
		t.Errorf("possible reply source: %d (%v)", mtu, err)
	}
	ip("route", "del", "default", "dev", "wan")
	if _, err := inputs.detect(t.Context(), "departing", false); !errors.Is(err, ErrAutomaticMTU) {
		t.Errorf("reply path hid missing initial route: %v", err)
	}
	ip("rule", "del", "pref", "100")
	ip("route", "add", "default", "dev", "wan")
	ip("route", "add", "throw", "198.51.100.0/24")
	ip("route", "add", "198.51.100.0/24", "table", "600", "dev", "wan", "mtu", "1450")
	checkRule := func(rule string, want int) {
		t.Helper()
		ip(append([]string{"rule", "add", "pref", "39999"}, strings.Fields(rule)...)...)
		mtu, err := inputs.detect(t.Context(), "departing", false)
		ip("rule", "del", "pref", "39999")
		if want == 0 {
			if !errors.Is(err, ErrAutomaticMTU) {
				t.Errorf("%s: got MTU %d (%v), want a reachability error", rule, mtu, err)
			}
		} else if err != nil || mtu != want {
			t.Errorf("%s: got MTU %d (%v), want %d", rule, mtu, err, want)
		}
	}
	// Linux inverts the whole selector. Suppression is applied separately
	// to the result, and a route realm only labels that result.
	checkRule("not ipproto tcp oif wan lookup 600", 1326)
	checkRule("not ipproto tcp oif wan lookup 600 suppress_ifgroup 0", 0)
	checkRule("not ipproto tcp oif wan lookup 600 suppress_ifgroup 1", 1326)
	checkRule("not ipproto udp oif wan lookup 600", 1326)
	checkRule("lookup 600 realms 1", 1326)
	ip("route", "replace", "198.51.100.0/24", "table", "600", "mtu", "1450",
		"nexthop", "via", "192.0.2.2", "dev", "wan", "nexthop", "via", "192.0.2.3", "dev", "wan")
	checkRule("lookup 600 suppress_ifgroup 1", 1326)
	checkRule("lookup 600 suppress_ifgroup 0", 0)
	ip("route", "replace", "198.51.100.0/24", "table", "600", "dev", "wan", "mtu", "1450")
	ip("rule", "add", "pref", "40000", "lookup", "600")
	if mtu, err := inputs.detect(t.Context(), "departing", false); err != nil || mtu != 1326 {
		t.Fatalf("throw did not reach later table: %d (%v)", mtu, err)
	}
	ip("rule", "add", "pref", "41000", "unreachable")
	checkRule("goto 41000", 0)
	checkRule("ipproto tcp goto 41000", 1326)
	checkRule("unreachable", 0)
	checkRule("nop", 1326)
	// A no-op remains a valid jump target after table 600.
	ip("rule", "add", "pref", "40001", "nop")
	checkRule("goto 40001", 0)
	ip("rule", "del", "pref", "40001")
	// A possible jump to a terminal rule cannot be rescued by a later
	// lookup, whether that lookup is skipped or succeeds on another branch.
	ip("rule", "add", "pref", "39998", "not", "oif", "wan", "goto", "41000")
	checkRule("goto 41000", 0)
	checkRule("lookup 500", 0)
	ip("rule", "del", "pref", "39998")
	// Jumping to the very next rule and jumping to a missing target
	// both leave the lookup in table 600 unavoidable.
	checkRule("oif wan goto 40000", 1326)
	checkRule("goto 40005", 1326)
	// The initial IPv4 socket has no bound output device.
	checkRule("not oif wan goto 41000", 0)
	checkRule("not oif wan unreachable", 0)
	checkRule("not oif wan lookup 500", 1286)
	ip("route", "add", "unreachable", "198.51.100.0/24", "table", "700")
	checkRule("not oif wan lookup 700", 0)
	checkRule("lookup 700 suppress_prefixlength 24", 0)
	// Linux suppresses only a successful winner. A less specific
	// unreachable route stays hidden behind a suppressed unicast.
	ip("route", "add", "unreachable", "198.51.0.0/16", "table", "700")
	ip("route", "replace", "198.51.100.0/24", "table", "700", "dev", "wan", "mtu", "1410")
	checkRule("lookup 700 suppress_prefixlength 24", 1326)
	// Retaining this table for winner selection must not expose its
	// suppressed default to a roaming peer sharing the route dump.
	ip("route", "add", "default", "table", "700", "dev", "wan", "mtu", "100")
	inputs.unknownEndpoint = true
	checkRule("lookup 700 suppress_prefixlength 24", 1326)
	inputs.unknownEndpoint = false
	ip("route", "del", "default", "table", "700")
	ip("route", "replace", "throw", "198.51.100.0/24", "table", "700")
	checkRule("not oif wan lookup 700", 1326)
	// Either the jump reaches 600 or the intermediate rule runs. A
	// successful intermediate lookup still contributes its narrower MTU.
	ip("rule", "add", "pref", "39998", "oif", "wan", "goto", "40000")
	checkRule("ipproto tcp unreachable", 1326)
	checkRule("lookup 700", 1326)
	checkRule("lookup 500", 1286)
	checkRule("goto 41000", 0)
	// One branch ends without any route after the final throw.
	ip("rule", "del", "pref", "41000")
	ip("rule", "add", "pref", "41000", "lookup", "700")
	checkRule("goto 41000", 0)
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
	if got, err := (routeEndpoints{}).mtuInputs(1, 64).detect(t.Context(), "wg-mtu", false); err != nil || got != 1356 {
		t.Fatalf("TOS-specific route changed passive MTU: %d (%v), want 1356", got, err)
	}
	ip("route", "replace", "default", "dev", "wan", "mtu", "1400")
	ip("-6", "route", "add", "default", "from", "2001:db8:55::/64", "dev", "wan", "mtu", "1280")
	inputs := routeEndpoints{}.mtuInputs(1, 60)
	if got, err := inputs.detect(t.Context(), "wg-mtu", false); err != nil || got != 1280 {
		t.Fatalf("passive inner MTU = %d (%v), want 1280", got, err)
	}
	ip("-6", "addr", "add", "2001:db8:55::1/64", "dev", "wan", "nodad")
	if _, err := inputs.detect(t.Context(), "wg-mtu", false); !errors.Is(err, ErrAutomaticMTU) {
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
	for _, zone := range []string{"blue", "blue-wan"} {
		ep := netip.MustParseAddrPort("[2001:db8::2%" + zone + "]:51821")
		paths := routeEndpoints{endpoints: []netip.AddrPort{ep}, listenPort: 51820}
		wanted := map[netip.Prefix]bool{netip.MustParsePrefix("2001:db8::/64"): true}
		if blocked := (routeSnapshot{}).siteEndpointConflicts(t.Context(), 0, wanted, paths, routeTable{mainTable, true}); len(blocked) != 0 {
			t.Errorf("site deferred despite VRF uplink for %s: %v", ep, blocked)
		}
	}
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
	if mtu, err := inputs.detect(t.Context(), name, false); err != nil || mtu != 1356 {
		t.Fatalf("default in an unrelated VRF affected MTU: %d (%v)", mtu, err)
	}
	inputs.unknownEndpoint = true
	if _, err := inputs.detect(t.Context(), name, false); !errors.Is(err, ErrAutomaticMTU) {
		t.Fatalf("unknown endpoint missed the narrow default: %v", err)
	}
	ip("-6", "route", "del", "default", "vrf", "red", "dev", "red-wan")
	ip("-6", "route", "add", "2001:db8::/64", "vrf", "red", "dev", "red-wan", "mtu", "1280")
	if mtu, err := inputs.detect(t.Context(), name, false); err != nil || mtu != 1356 {
		t.Fatalf("unknown endpoint let an unrelated specific route constrain MTU: %d (%v)", mtu, err)
	}
	inputs.unknownEndpoint = false
	ip("-6", "addr", "add", "2001:db8:3::1/64", "dev", "red-wan", "nodad")
	ip("-6", "route", "add", "default", "from", "2001:db8:3::/64", "vrf", "blue", "dev", "blue-wan", "mtu", "1280")
	if mtu, err := inputs.detect(t.Context(), name, false); err != nil || mtu != 1356 {
		t.Fatalf("a source in another VRF constrained MTU: %d (%v)", mtu, err)
	}
	ip("-6", "addr", "add", "2001:db8:3::2/64", "dev", "blue-wan", "nodad")
	if _, err := inputs.detect(t.Context(), name, false); !errors.Is(err, ErrAutomaticMTU) {
		t.Fatalf("missed matching source in the selected VRF: %v", err)
	}
	ip("-6", "route", "del", "default", "from", "2001:db8:3::/64", "vrf", "blue", "dev", "blue-wan")
	for _, prefix := range []string{"default", "2001:db8::/64"} {
		ip("-6", "route", "add", prefix, "vrf", "blue", "dev", "blue-wan", "mtu", "1280")
		if _, err := inputs.detect(t.Context(), name, false); !errors.Is(err, ErrAutomaticMTU) {
			t.Fatalf("preflight missed the VRF member's narrow %s: %v", prefix, err)
		}
		ip("-6", "route", "del", prefix, "vrf", "blue", "dev", "blue-wan")
	}
}

func TestMTUAfterRemovalWithUnspecifiedIPv6Source(t *testing.T) {
	EnterNetworkNamespace(t)
	ip := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %v: %s (%v)", args, out, err)
		}
	}
	for _, dev := range []string{"wan", "departing"} {
		ip("link", "add", dev, "type", "dummy")
		ip("link", "set", dev, "up")
	}
	ip("-6", "addr", "add", "fd08::1/64", "dev", "departing", "nodad")
	ip("-6", "addr", "add", "fd11::1/64", "dev", "wan", "nodad")
	link, err := netlink.LinkByName("departing")
	if err != nil {
		t.Fatal(err)
	}
	peer := netip.MustParseAddrPort("[fd08::77]:51821")
	inputs := routeEndpoints{endpoints: []netip.AddrPort{peer}, listenPort: 51820}.mtuInputs(1, 64)
	inputs.departingIndex = link.Attrs().Index
	// A later lookup with a selected address can use this route, but
	// it cannot make the first lookup succeed.
	ip("-6", "route", "add", "fd08::/48", "from", "fd11::/64", "dev", "wan")
	if mtu, err := inputs.detect(t.Context(), "departing", false); !errors.Is(err, ErrAutomaticMTU) {
		t.Errorf("selected-source route hid missing initial path, got MTU %d (%v)", mtu, err)
	}
	ip("-6", "route", "add", "default", "dev", "wan")
	ip("-6", "route", "add", "unreachable", "fd08::/48", "from", "::/1")
	if mtu, err := inputs.detect(t.Context(), "departing", false); !errors.Is(err, ErrAutomaticMTU) {
		t.Errorf("initial UDP lookup ignored terminal route, got MTU %d (%v)", mtu, err)
	}
	ip("-6", "route", "del", "unreachable", "fd08::/48", "from", "::/1")
	ip("-6", "route", "add", "fd08::/48", "from", "::/1", "dev", "wan", "mtu", "1280")
	for _, departing := range []bool{true, false} {
		if !departing {
			ip("link", "del", "departing")
			inputs.departingIndex = 0
		}
		if mtu, err := inputs.detect(t.Context(), "departing", false); !errors.Is(err, ErrAutomaticMTU) {
			t.Errorf("departing=%t: initial UDP lookup missed narrow route, got MTU %d (%v)", departing, mtu, err)
		}
	}
	ip("-6", "route", "replace", "unreachable", "fd08::/48", "from", "::/1")
	ip("-6", "route", "get", "fd08::77", "from", "fd11::1", "ipproto", "udp", "sport", "51820", "dport", "51821")
	out, err := exec.Command("ip", "-6", "route", "get", "fd08::77", "ipproto", "udp", "sport", "51820", "dport", "51821").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "unreachable") {
		t.Fatalf("initial UDP lookup after removal: %s (%v)", out, err)
	}
}

func TestMTUAfterRemovalWithSelectedIPv6Source(t *testing.T) {
	EnterNetworkNamespace(t)
	ip := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("ip", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("ip %v: %s (%v)", args, out, err)
		}
		return string(out)
	}
	for _, dev := range []string{"wan", "departing"} {
		ip("link", "add", dev, "type", "dummy")
		ip("link", "set", dev, "up")
	}
	ip("-6", "addr", "add", "fd08::1/64", "dev", "departing", "nodad")
	ip("-6", "addr", "add", "fd09::1/64", "dev", "departing", "nodad")
	ip("-6", "addr", "add", "fd11::1/64", "dev", "wan", "nodad")
	ip("-6", "route", "add", "default", "dev", "wan")
	// The initial lookup sees a wide path. A reply from fd11::1 can
	// reach a narrow path in the same table or via a later rule.
	ip("-6", "route", "add", "fd08::/48", "from", "::/1", "dev", "wan", "mtu", "1500")
	ip("-6", "route", "add", "fd08::/40", "dev", "wan", "mtu", "1280")
	ip("-6", "route", "add", "throw", "fd09::/48", "from", "fd11::/64")
	ip("-6", "rule", "add", "pref", "40000", "lookup", "600")
	ip("-6", "route", "add", "fd09::/48", "table", "600", "dev", "wan", "mtu", "1280")
	link, err := netlink.LinkByName("departing")
	if err != nil {
		t.Fatal(err)
	}
	peers := []string{"fd08::77", "fd09::77"}
	for _, addr := range peers {
		peer := netip.AddrPortFrom(netip.MustParseAddr(addr), 51821)
		inputs := routeEndpoints{endpoints: []netip.AddrPort{peer}, listenPort: 51820}.mtuInputs(1, 64)
		inputs.departingIndex = link.Attrs().Index
		if mtu, err := inputs.detect(t.Context(), "departing", false); !errors.Is(err, ErrAutomaticMTU) {
			t.Errorf("%s: selected source missed narrow path, got MTU %d (%v)", addr, mtu, err)
		}
	}
	ip("link", "del", "departing")
	for _, addr := range peers {
		out := ip("-6", "route", "get", addr, "from", "fd11::1", "ipproto", "udp", "sport", "51820", "dport", "51821")
		if !strings.Contains(out, "mtu 1280") {
			t.Errorf("selected source after removal: %s", out)
		}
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
			mtu, err := inputs.detect(t.Context(), "departing", false)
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
