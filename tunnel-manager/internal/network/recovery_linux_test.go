package network

import (
	"errors"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"golang.org/x/sys/unix"
)

func EnterNetworkNamespace(t *testing.T) {
	t.Helper()
	runtime.LockOSThread()
	original, err := os.Open("/proc/thread-self/ns/net")
	if err != nil {
		runtime.UnlockOSThread()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := original.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
		runtime.UnlockOSThread()
		if errors.Is(err, unix.EPERM) {
			t.Skip("creating the test network namespace requires CAP_SYS_ADMIN")
		}
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Setns(int(original.Fd()), unix.CLONE_NEWNET); err != nil {
			// Exiting the test goroutine discards its locked thread.
			t.Fatalf("restore network namespace: %v", err)
		}
		runtime.UnlockOSThread()
	})
}

func TestMTUInputsPreservePeerEndpoints(t *testing.T) {
	a := netip.MustParseAddrPort("192.0.2.1:51820")
	b := netip.MustParseAddrPort("192.0.2.2:51820")
	paths := routeEndpoints{endpoints: []netip.AddrPort{b, a, b}}
	for range 2 {
		inputs := paths.mtuInputs(3, 10)
		if !slices.Equal(inputs.endpoints, []netip.AddrPort{a, b}) || inputs.unknownEndpoint {
			t.Fatalf("unexpected MTU inputs: %+v", inputs)
		}
	}
	if !slices.Equal(paths.endpoints, []netip.AddrPort{b, a, b}) {
		t.Fatalf("MTU preflight changed the peer endpoints: %v", paths.endpoints)
	}
}

func TestResumeTeardownBeforeFirstJournalWrite(t *testing.T) {
	EnterNetworkNamespace(t)
	m := NewManager(t.TempDir())
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	const name = "wg-partial"
	if err := m.createDown(name, "wireguard"); err != nil {
		t.Fatal(err)
	}
	if err := m.stop(name, resumeRecordedTeardown); err != nil {
		t.Fatal(err)
	}
	if err := m.createDown(name, "wireguard"); err != nil {
		t.Fatalf("tracked generation prevented retry: %v", err)
	}
}

func TestDeleteKeepsReusedLink(t *testing.T) {
	for _, when := range []string{"before inspection", "after inspection"} {
		t.Run(when, func(t *testing.T) {
			EnterNetworkNamespace(t)
			link := &netlink.GenericLink{Name: "wg-reused", LinkType: "wireguard"}
			if err := netlink.LinkAdd(link); err != nil {
				if errors.Is(err, unix.EOPNOTSUPP) {
					t.Skip("requires kernel WireGuard")
				}
				t.Fatal(err)
			}
			// Model an unjournaled link with no generation-specific group.
			replacement := &netlink.GenericLink{Name: link.Name, Index: link.Index, LinkType: link.LinkType}
			swap := func() {
				t.Helper()
				if err := netlink.LinkDel(link); err != nil {
					t.Fatal(err)
				}
				if err := netlink.LinkAdd(replacement); err != nil {
					t.Fatal(err)
				}
			}
			swapped := false
			err := removeCheckedLink(link.Name, func() (*Status, error) {
				if !swapped && when == "before inspection" {
					swap()
				}
				checked, err := lookup(link.Name)
				if !swapped && when == "after inspection" {
					swap()
				}
				swapped = true
				return checked, err
			})
			if !errors.Is(err, ErrForeignLink) {
				t.Fatalf("delete after replacement: %v", err)
			}
			got, err := lookup(replacement.Name)
			if err != nil || got == nil || got.Index != link.Index || len(got.altNames) != 0 {
				t.Fatalf("replacement after deletion: %+v (%v)", got, err)
			}
		})
	}
}

func TestDeleteLeavesForeignLinkUntagged(t *testing.T) {
	EnterNetworkNamespace(t)
	for _, link := range []netlink.Link{
		&netlink.Dummy{Name: "other-device"},
		&netlink.Tuntap{Name: "other-tap", Mode: netlink.TUNTAP_MODE_TAP},
	} {
		if err := netlink.LinkAdd(link); err != nil {
			if link.Type() == "tuntap" && (errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENODEV)) {
				t.Log("TAP unavailable:", err)
				continue
			}
			t.Fatal(err)
		}
		name := link.Attrs().Name
		err := removeCheckedLink(name, func() (*Status, error) {
			seen, err := lookup(name)
			if err != nil || seen == nil || len(seen.altNames) != 0 {
				t.Fatalf("changed foreign link during inspection: %+v (%v)", seen, err)
			}
			return nil, ErrForeignLink
		})
		if !errors.Is(err, ErrForeignLink) {
			t.Fatal("expected a name collision", err)
		}
	}
}

func TestRouteReplacementAfterSnapshot(t *testing.T) {
	EnterNetworkNamespace(t)
	link := &netlink.Dummy{Name: "routes"}
	if err := netlink.LinkAdd(link); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	for _, cidr := range []string{"192.0.2.0/24", "2001:db8::/64", "198.51.100.0/24"} {
		prefix := netip.MustParsePrefix(cidr)
		table := routeTable{id: 100, ipv6: prefix.Addr().Is6()}
		if err := table.changeRoute(unix.RTM_NEWROUTE, link.Index, prefix); err != nil {
			t.Fatal(err)
		}
		live, err := table.read(link.Index, false)
		if err != nil {
			t.Fatal(err)
		}
		dst := iputil.IPNetFromPrefix(prefix)
		readRoute := func() netlink.Route {
			t.Helper()
			filter := &netlink.Route{Dst: &dst, Table: int(table.id)}
			routes, err := netlink.RouteListFiltered(int(table.family()), filter, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
			if err != nil || len(routes) != 1 {
				t.Fatalf("expected one route for %s: %v (%v)", prefix, routes, err)
			}
			return routes[0]
		}
		replacement := readRoute()
		if cidr == "198.51.100.0/24" {
			if err := netlink.RouteDel(&replacement); err != nil {
				t.Fatal(err)
			}
			replacement.Priority = 100
		} else {
			replacement.MTU = 1400
		}
		if err := netlink.RouteReplace(&replacement); err != nil {
			t.Fatal(err)
		}
		if cidr == "198.51.100.0/24" {
			// A replacement can also arrive after the final ownership check.
			// Send the same delete that would follow that stale check.
			if err := table.changeRoute(unix.RTM_DELROUTE, link.Index, prefix); !errors.Is(err, unix.ESRCH) {
				t.Fatalf("delete matched a different route priority: %v", err)
			}
		}
		owned := map[netip.Prefix]bool{prefix: true}
		if failures := table.removeStaleRoutes(link.Index, live, owned, nil); len(failures) != 0 {
			t.Fatal(failures)
		}
		if owned[prefix] || len(live[prefix]) != 1 || live[prefix][0].managed {
			t.Fatalf("replacement was lost or still claimed: %v, owned %v", live, owned)
		}

		current, err := table.read(link.Index, false)
		if err != nil || len(current[prefix]) != 1 || current[prefix][0].managed {
			t.Fatalf("kernel lost replacement %s: %v (%v)", prefix, current[prefix], err)
		}
		left := readRoute()
		if left.MTU != replacement.MTU || left.Priority != replacement.Priority {
			t.Fatalf("kernel changed replacement %s: got %v, want MTU %d and priority %d", prefix, left, replacement.MTU, replacement.Priority)
		}
	}
}

func TestPreferredRouteAppearsBeforeAdd(t *testing.T) {
	EnterNetworkNamespace(t)
	link := &netlink.Dummy{Name: "routes"}
	uplink := &netlink.Dummy{Name: "wan"}
	for _, dev := range []*netlink.Dummy{link, uplink} {
		if err := netlink.LinkAdd(dev); err != nil {
			t.Fatal(err)
		}
		if err := netlink.LinkSetUp(dev); err != nil {
			t.Fatal(err)
		}
	}
	for _, cidr := range []string{"192.0.2.0/24", "2001:db8::/64", "0.0.0.0/0"} {
		prefix := netip.MustParsePrefix(cidr)
		table := routeTable{id: 100, ipv6: prefix.Addr().Is6()}
		live, err := table.read(link.Index, false)
		if err != nil {
			t.Fatal(err)
		}
		dst := iputil.IPNetFromPrefix(prefix)
		other := netlink.Route{Dst: &dst, Table: int(table.id), LinkIndex: uplink.Index, Scope: netlink.SCOPE_LINK}
		if table.ipv6 {
			other.Priority = 100
		}
		if err := netlink.RouteAdd(&other); err != nil {
			t.Fatal(err)
		}
		owned := make(map[netip.Prefix]bool)
		pending, fatal := table.addRoutes(link.Index, live, owned, map[netip.Prefix]bool{prefix: true}, &routePlan{})
		if !owned[prefix] || errors.Is(pending, ErrRouteConflict) != (prefix.Bits() != 0) || errors.Is(fatal, ErrRouteConflict) != (prefix.Bits() == 0) {
			t.Fatalf("%s: owned %v, pending %v, fatal %v", prefix, owned, pending, fatal)
		}
		if _, err := table.sync(link.Index, owned, nil, &routePlan{}, routeEndpoints{}); err != nil {
			t.Fatal(err)
		}
		current, err := table.read(link.Index, false)
		if err != nil || len(current[prefix]) != 1 || !current[prefix][0].offTunnel {
			t.Fatalf("withdrawing %s changed the uplink route: %v (%v)", prefix, current[prefix], err)
		}
	}
}

func TestLinkDownRouteCannotProtectEndpoint(t *testing.T) {
	EnterNetworkNamespace(t)
	uplink := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "uplink"}, PeerName: "carrier"}
	if err := netlink.LinkAdd(uplink); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(uplink); err != nil {
		t.Fatal(err)
	}
	peer, err := netlink.LinkByName("carrier")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := netip.MustParseAddrPort("198.51.100.2:51820")
	site := netip.MustParsePrefix("198.51.100.0/24")
	dst := iputil.IPNetFromPrefix(netip.PrefixFrom(endpoint.Addr(), 32))
	if err := netlink.RouteAdd(&netlink.Route{Dst: &dst, LinkIndex: uplink.Index, Scope: netlink.SCOPE_LINK}); err != nil {
		t.Fatal(err)
	}
	table := routeTable{id: unix.RT_TABLE_MAIN}
	for _, carrier := range []bool{false, true} {
		if carrier {
			if err := netlink.LinkSetUp(peer); err != nil {
				t.Fatal(err)
			}
			// Carrier notifications update IPv4 nexthops asynchronously.
			deadline := time.Now().Add(2 * time.Second)
			for {
				routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Dst: &dst}, netlink.RT_FILTER_DST)
				if err != nil || len(routes) != 1 {
					t.Fatalf("read endpoint route: %v (%v)", routes, err)
				}
				if routes[0].Flags&unix.RTNH_F_LINKDOWN == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("uplink did not acquire carrier")
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		live, err := table.read(0, false)
		if err != nil {
			t.Fatal(err)
		}
		blocked := live.endpointConflicts(0, map[netip.Prefix]bool{site: true}, routeEndpoints{endpoints: []netip.AddrPort{endpoint}}, table, 0)
		if (len(blocked) == 0) != carrier {
			t.Fatalf("carrier %t: conflicts %v (routes %v)", carrier, blocked, live)
		}
	}
}

func TestLocalEndpointSiteRoute(t *testing.T) {
	EnterNetworkNamespace(t)
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(lo); err != nil {
		t.Fatal(err)
	}
	tunnel := &netlink.Dummy{Name: "tunnel"}
	if err := netlink.LinkAdd(tunnel); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(tunnel); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ endpoint, site string }{
		{"127.0.0.1:51821", "0.0.0.0/1"},
		{"[::1]:51821", "::/1"},
	} {
		ep := netip.MustParseAddrPort(tc.endpoint)
		site := netip.MustParsePrefix(tc.site)
		table := routeTable{unix.RT_TABLE_MAIN, ep.Addr().Is6()}
		paths := routeEndpoints{endpoints: []netip.AddrPort{ep}, listenPort: 51820}
		owned, wanted := make(map[netip.Prefix]bool), map[netip.Prefix]bool{site: true}
		sync := func(wantConflict bool) {
			t.Helper()
			pending, err := table.sync(tunnel.Index, owned, wanted, &routePlan{}, paths)
			if err != nil || errors.Is(pending, ErrRouteConflict) != wantConflict || owned[site] == wantConflict {
				t.Fatalf("%s: owned %v, pending %v, error %v", site, owned, pending, err)
			}
			if route := paths.lookup(ep, 0); !route.localDelivery || route.index != lo.Attrs().Index {
				t.Fatalf("%s: expected local delivery, got %+v", ep, route)
			}
		}
		sync(false)

		if ep.Addr().Is4() {
			// A merged IPv4 lookup gives a more-specific site priority over
			// the local 127/8 route that normally delivers this alias.
			alias := netip.MustParseAddrPort("127.1.2.3:51821")
			if route := paths.lookup(alias, unix.RTM_F_FIB_MATCH); route.table == unix.RT_TABLE_MAIN {
				host := netip.PrefixFrom(alias.Addr(), 32)
				paths.endpoints = append(paths.endpoints, alias)
				wanted[host] = true
				pending, err := table.sync(tunnel.Index, owned, wanted, &routePlan{}, paths)
				if err != nil || !errors.Is(pending, ErrRouteConflict) || owned[host] || !owned[site] {
					t.Fatalf("merged local and main: owned %v, pending %v, error %v", owned, pending, err)
				}
				delete(wanted, host)
			}
		}

		// If main runs first, the site would capture the endpoint even
		// though the socket lookup still succeeds locally without the site.
		local := netlink.NewRule()
		local.Family, local.Table, local.Priority = int(table.family()), unix.RT_TABLE_LOCAL, 32767
		if err := netlink.RuleAdd(local); err != nil {
			t.Fatal(err)
		}
		local.Priority = 0
		if err := netlink.RuleDel(local); err != nil {
			t.Fatal(err)
		}
		sync(true)
		sync(true)
	}
}
