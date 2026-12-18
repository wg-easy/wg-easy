//go:build !simhost

package network

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"golang.org/x/sys/unix"
)

func TestColdLowerBroadcast(t *testing.T) {
	for release, want := range map[string]bool{"5.13.20": false, "5.14.0-rc1": true, "6.1": true, "unknown": false} {
		if got := omitsLowerBroadcast(release); got != want {
			t.Errorf("%s omits lower broadcast: got %t, want %t", release, got, want)
		}
	}
}

func TestRouteAddLostAcknowledgement(t *testing.T) {
	EnterNetworkNamespace(t)
	dev := &netlink.Dummy{Name: "sites"}
	if err := netlink.LinkAdd(dev); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(dev); err != nil {
		t.Fatal(err)
	}
	prefix := netip.MustParsePrefix("192.0.2.0/24")
	table := routeTable{id: mainTable}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := table.changeRoute(ctx, unix.RTM_NEWROUTE, dev.Index, prefix); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled add: %v", err)
	}
	for _, delay := range []bool{false, true} {
		batch := testLinkBatch(dev)
		owned := make(map[netip.Prefix]bool)
		if err := table.changeRoute(batch.ctx, unix.RTM_NEWROUTE, dev.Index, prefix); err != nil {
			t.Fatal(err)
		}
		// Replace the successful ACK with a receive failure. The first
		// verification may have to wait for a new operation.
		if delay {
			batch.ctx = ctx
		}
		err := table.recordAdd(batch, prefix, owned, unix.ENOBUFS)
		if delay && !errors.Is(err, context.Canceled) || !delay && err != nil {
			t.Fatalf("delayed=%t: %v", delay, err)
		}
		if value, ok := owned[prefix]; !ok || value == delay {
			t.Fatalf("delayed=%t: ownership %v", delay, owned)
		}
		if delay {
			// Another add can trigger a rollback with a pre-write snapshot.
			// A failed refresh must leave this cleanup obligation intact.
			_, failures := table.removeStaleRoutes(batch, routeSnapshot{}, owned, nil)
			if _, ok := owned[prefix]; !ok || !errors.Is(errors.Join(failures...), context.Canceled) {
				t.Fatalf("rollback lost unconfirmed add: %v (%v)", owned, failures)
			}
		}
		if err := errors.Join(table.sync(testLinkBatch(dev), owned, nil, &routePlan{}, routeEndpoints{})); err != nil {
			t.Fatal(err)
		}
		current, err := table.read(t.Context(), dev.Index, false)
		if err != nil || len(current[prefix]) != 0 || len(owned) != 0 {
			t.Fatalf("withdrawn site: %v, owned %v (%v)", current, owned, err)
		}
	}
}

func TestPartialRouteBatchKeepsServingSites(t *testing.T) {
	EnterNetworkNamespace(t)
	m := NewManager(t.TempDir())
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	const name = "wg-sites"
	if err := m.createDown(name, "wireguard", nil); err != nil {
		t.Fatal(err)
	}
	if err := m.raise(name); err != nil {
		t.Fatal(err)
	}
	table := routeTable{id: mainTable}
	site := netip.MustParsePrefix("192.0.2.0/24")
	// Force Linux to reject the second add with a mismatched family.
	bad := netip.MustParsePrefix("2001:db8::/64")
	plan := &routePlan{table: tableSetting{id: mainTable}, entries: routeState{table: {site: true, bad: true}}}
	if _, err := m.syncRoutePlanWithStats(name, plan, nil, &vpn.DeviceStats{}); err == nil {
		t.Fatal("invalid route succeeded")
	}
	link := m.generation(name).link
	if !link.routes[table][site] || link.routePlan != plan || !link.watchSites {
		t.Fatal("maintenance lost the successfully installed site")
	}
}

func managedSites(t *testing.T, table routeTable, sites ...netip.Prefix) (*netlink.Dummy, *netlink.Dummy, map[netip.Prefix]bool) {
	t.Helper()
	EnterNetworkNamespace(t)
	tunnel, wan := &netlink.Dummy{Name: "sites"}, &netlink.Dummy{Name: "wan"}
	for _, dev := range []*netlink.Dummy{tunnel, wan} {
		if err := netlink.LinkAdd(dev); err != nil {
			t.Fatal(err)
		}
		if err := netlink.LinkSetUp(dev); err != nil {
			t.Fatal(err)
		}
	}
	owned := make(map[netip.Prefix]bool)
	for _, prefix := range sites {
		if err := table.changeRoute(t.Context(), unix.RTM_NEWROUTE, tunnel.Index, prefix); err != nil {
			t.Fatal(err)
		}
		owned[prefix] = true
	}
	return tunnel, wan, owned
}

// Change a route after a dump, while the link identity is verified.
// Reconciliation must use every observed change, including a sibling site
// that remains wanted while another is withdrawn.
func TestRouteRefreshBeforeWithdrawal(t *testing.T) {
	for _, tc := range []struct {
		name            string
		ipv6, changeMTU bool
		replaceAfter    int
	}{
		{"IPv4 initial dump", false, false, 1},
		{"IPv6 changed MTU", true, true, 1},
		{"IPv6 sibling notification", true, false, 2},
	} {
		stale, keep := netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24")
		if tc.ipv6 {
			stale, keep = netip.MustParsePrefix("2001:db8:1::/64"), netip.MustParsePrefix("2001:db8:2::/64")
		}
		t.Run(tc.name, func(t *testing.T) {
			table := routeTable{id: 100, ipv6: tc.ipv6}
			tunnel, wan, owned := managedSites(t, table, stale, keep)
			link := testLinkBatch(tunnel)
			inspect := link.inspect
			dumps := 0
			link.inspect = func() (*Status, error) {
				dumps++
				if dumps == tc.replaceAfter {
					dst := iputil.IPNetFromPrefix(keep)
					if err := netlink.RouteReplace(&netlink.Route{LinkIndex: wan.Index, Dst: &dst, Table: int(table.id), Priority: int(table.metric()), Scope: netlink.Scope(table.scope())}); err != nil {
						t.Fatal(err)
					}
				}
				// Replace the IPv6 route after the withdrawal dump. IPv6
				// does not check the MTU in a route deletion request.
				if tc.changeMTU && dumps == 2 {
					dst := iputil.IPNetFromPrefix(stale)
					if err := netlink.RouteReplace(&netlink.Route{LinkIndex: tunnel.Index, Dst: &dst, Table: int(table.id), Priority: int(table.metric()), Protocol: policy.RouteProtocol, MTU: 1400}); err != nil {
						t.Fatal(err)
					}
				}
				return inspect()
			}
			wanted := map[netip.Prefix]bool{keep: true}
			pending, err := table.sync(link, owned, wanted, &routePlan{}, routeEndpoints{})
			if err != nil || !errors.Is(pending, ErrRouteConflict) {
				t.Errorf("missed WAN replacement: pending=%v, error=%v", pending, err)
			}
			current, err := table.read(t.Context(), tunnel.Index, false)
			if err != nil || len(current[keep]) != 1 || !current[keep][0].offTunnel || len(owned) != 0 ||
				tc.changeMTU && (len(current[stale]) != 1 || current[stale][0].managed) || !tc.changeMTU && len(current[stale]) != 0 {
				t.Fatalf("changed operator route: %v, owned=%v (%v)", current, owned, err)
			}
		})
	}
}

func TestIPv6WithdrawalRechecksNotifications(t *testing.T) {
	table := routeTable{id: 100, ipv6: true}
	site := netip.MustParsePrefix("2001:db8:1::/64")
	for _, change := range []string{"settled", "operator MTU", "continuous", "notification overflow"} {
		t.Run(change, func(t *testing.T) {
			tunnel, _, owned := managedSites(t, table, site)
			live, err := table.read(t.Context(), tunnel.Index, false)
			if err != nil {
				t.Fatal(err)
			}
			link := testLinkBatch(tunnel)
			inspect := link.inspect
			checks := 0
			link.inspect = func() (*Status, error) {
				checks++
				if checks > 4 {
					t.Fatal("withdrawal kept retrying a changing route")
				}
				if checks == 1 || change == "continuous" {
					// Queue a notification while leaving the managed route in place.
					repeats := 1
					if change == "notification overflow" {
						repeats = 64 // Exceed readRouteChanges' bounded drain.
					}
					for range repeats {
						for _, op := range []int{unix.RTM_DELROUTE, unix.RTM_NEWROUTE} {
							if err := table.changeRoute(t.Context(), op, tunnel.Index, site); err != nil {
								t.Fatal(err)
							}
						}
					}
				} else if checks == 2 && change == "operator MTU" {
					// The first notification triggered another dump, which just
					// saw the managed route. Change only the MTU during verification.
					dst := iputil.IPNetFromPrefix(site)
					if err := netlink.RouteReplace(&netlink.Route{LinkIndex: tunnel.Index, Dst: &dst, Table: int(table.id), Priority: int(table.metric()), Protocol: policy.RouteProtocol, MTU: 1400}); err != nil {
						t.Fatal(err)
					}
				}
				return inspect()
			}
			_, failures := table.removeStaleRoutes(link, live, owned, nil)
			current, err := table.read(t.Context(), tunnel.Index, false)
			retry := change == "continuous" || change == "notification overflow"
			if err != nil || checks < 2 || (len(failures) > 0) != retry || (len(owned) > 0) != retry {
				t.Fatalf("checks=%d, failures=%v, owned=%v, routes=%v (%v)", checks, failures, owned, current, err)
			}
			if change == "settled" {
				if len(current[site]) != 0 {
					t.Fatal("stable route was not withdrawn")
				}
			} else if len(current[site]) != 1 || current[site][0].managed != retry {
				t.Fatalf("unexpected route after withdrawal: %v", current[site])
			}
			if retry {
				_, failures = table.removeStaleRoutes(testLinkBatch(tunnel), live, owned, nil)
				current, err = table.read(t.Context(), tunnel.Index, false)
				if err != nil || len(failures) != 0 || len(owned) != 0 || len(current[site]) != 0 {
					t.Fatalf("retry failed: failures=%v, owned=%v, routes=%v (%v)", failures, owned, current, err)
				}
			}
		})
	}
}

func TestPoolRetryDropsEarlierNotifications(t *testing.T) {
	EnterNetworkNamespace(t)
	dev := &netlink.Dummy{Name: "uplink"}
	if err := netlink.LinkAdd(dev); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(dev); err != nil {
		t.Fatal(err)
	}
	table := routeTable{id: mainTable}
	prefix := netip.MustParsePrefix("192.0.2.0/24")
	endpoints := []netip.AddrPort{netip.MustParseAddrPort("192.0.2.1:51820")}
	for _, busy := range []bool{false, true} {
		calls := 0
		stable, err := stablePoolRoutes([]uint{unix.RTNLGRP_IPV4_ROUTE}, endpoints, func() error {
			calls++
			if calls == 1 || busy {
				for _, op := range []int{unix.RTM_NEWROUTE, unix.RTM_DELROUTE} {
					if err := table.changeRoute(t.Context(), op, dev.Index, prefix); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil || calls != 2 || stable == busy {
			t.Errorf("busy=%t: stable=%t, calls=%d, error=%v", busy, stable, calls, err)
		}
	}
}

func TestWithdrawalRefreshRechecksPeerUplink(t *testing.T) {
	table := routeTable{id: mainTable}
	stale, site := netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24")
	for _, reason := range []string{"stale route", "lost add acknowledgement", "uplink notification"} {
		t.Run(reason, func(t *testing.T) {
			sites := []netip.Prefix{site}
			if reason == "stale route" {
				sites = append(sites, stale)
			} else if reason == "uplink notification" {
				// IPv4 uses the watcher when withdrawing a batch.
				sites = append(sites, stale, netip.MustParsePrefix("203.0.113.0/24"))
			}
			tunnel, wan, owned := managedSites(t, table, sites...)
			if reason == "lost add acknowledgement" {
				// The first refresh confirms the site without removing a route.
				owned[site] = false
			}
			uplink := netip.MustParsePrefix("198.51.100.1/32")
			if err := table.changeRoute(t.Context(), unix.RTM_NEWROUTE, wan.Index, uplink); err != nil {
				t.Fatal(err)
			}
			link := testLinkBatch(tunnel)
			inspect := link.inspect
			dumps := 0
			link.inspect = func() (*Status, error) {
				dumps++
				if reason == "uplink notification" && dumps == 1 {
					return inspect()
				}
				link.inspect = inspect
				if err := table.changeRoute(t.Context(), unix.RTM_DELROUTE, wan.Index, uplink); err != nil {
					t.Fatal(err)
				}
				return inspect()
			}
			paths := routeEndpoints{endpoints: []netip.AddrPort{netip.AddrPortFrom(uplink.Addr(), 51820)}}
			pending, err := table.sync(link, owned, map[netip.Prefix]bool{site: true}, &routePlan{}, paths)
			if !errors.Is(pending, ErrRouteConflict) || err != nil || len(owned) != 0 {
				t.Fatalf("site captured peer after losing its uplink: owned=%v, pending=%v, err=%v", owned, pending, err)
			}
			current, err := table.read(t.Context(), tunnel.Index, false)
			if err != nil || len(current[site]) != 0 {
				t.Fatalf("wanted site still routes through the tunnel: %v (%v)", current[site], err)
			}
		})
	}
}
