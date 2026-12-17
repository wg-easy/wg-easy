//go:build !simhost

package network

import (
	"errors"
	"net/netip"
	"slices"
	"testing"

	"github.com/vishvananda/netlink"
)

// Change only the generation marker after the first prefix changes. The
// interface remains available so the test can inspect every later prefix.
func changeBatchMarker(t *testing.T, dev netlink.Link, after func() bool) *linkBatch {
	t.Helper()
	batch := testLinkBatch(dev)
	inspect := batch.inspect
	batch.inspect = func() (*Status, error) {
		if after() {
			if err := netlink.LinkSetGroup(dev, 42); err != nil {
				t.Fatal(err)
			}
		}
		return inspect()
	}
	return batch
}

func TestAddressBatchChecksGeneration(t *testing.T) {
	first := netip.MustParsePrefix("192.0.2.1/32")
	second := netip.MustParsePrefix("192.0.2.2/32")
	for _, tc := range []struct {
		name string
		want []netip.Prefix
	}{{"between addresses", []netip.Prefix{first, second}}, {"after final address", []netip.Prefix{first}}} {
		t.Run(tc.name, func(t *testing.T) {
			EnterNetworkNamespace(t)
			dev := &netlink.Dummy{Name: "addresses"}
			if err := netlink.LinkAdd(dev); err != nil {
				t.Fatal(err)
			}
			has := func(prefix netip.Prefix) bool {
				t.Helper()
				addrs, err := netlink.AddrList(dev, netlink.FAMILY_V4)
				if err != nil {
					t.Fatal(err)
				}
				return slices.ContainsFunc(addrs, func(a netlink.Addr) bool { return a.IPNet.String() == prefix.String() })
			}
			batch := changeBatchMarker(t, dev, func() bool { return has(first) })
			if err := batch.ensureAddresses(t.Context(), dev.Name, tc.want); !errors.Is(err, ErrForeignLink) {
				t.Fatalf("address batch after marker changed: %v", err)
			}
			if !has(first) || has(second) {
				t.Fatal("address reconciliation continued past the first address")
			}
		})
	}
}

func TestRouteBatchChecksGeneration(t *testing.T) {
	first := netip.MustParsePrefix("192.0.2.1/32")
	second := netip.MustParsePrefix("192.0.2.2/32")
	for _, phase := range []string{"add", "withdraw", "last withdrawal", "rollback"} {
		t.Run(phase, func(t *testing.T) {
			EnterNetworkNamespace(t)
			dev := &netlink.Dummy{Name: "sites"}
			if err := netlink.LinkAdd(dev); err != nil {
				t.Fatal(err)
			}
			if err := netlink.LinkSetUp(dev); err != nil {
				t.Fatal(err)
			}
			table := routeTable{id: mainTable}
			wanted := routeState{table: {first: true, second: true}}
			owned := routeState{table: {}}
			plan := &routePlan{}
			if phase == "withdraw" || phase == "last withdrawal" {
				if phase == "last withdrawal" {
					delete(wanted[table], second)
				}
				if err := errors.Join(plan.syncRoutes(testLinkBatch(dev), owned, wanted, routeEndpoints{})); err != nil {
					t.Fatal(err)
				}
				wanted = nil
			}
			has := func(prefix netip.Prefix) bool {
				t.Helper()
				live, err := table.read(dev.Index, false)
				if err != nil {
					t.Fatal(err)
				}
				return slices.ContainsFunc(live[prefix], func(r liveRoute) bool { return r.managed })
			}
			batch := changeBatchMarker(t, dev, func() bool {
				switch phase {
				case "add":
					return has(first)
				case "rollback":
					return !has(first) && has(second)
				default:
					return !has(first)
				}
			})
			var err error
			if phase == "rollback" {
				// Both routes capture an endpoint in the post-add verification.
				paths := routeEndpoints{endpoints: []netip.AddrPort{netip.AddrPortFrom(first.Addr(), 9), netip.AddrPortFrom(second.Addr(), 9)}}
				err = errors.Join(table.addRoutes(batch, routeSnapshot{}, owned[table], wanted[table], plan, paths))
			} else {
				err = errors.Join(plan.syncRoutes(batch, owned, wanted, routeEndpoints{}))
			}
			if !errors.Is(err, ErrForeignLink) {
				t.Fatalf("route batch after marker changed: %v", err)
			}
			if has(first) != (phase == "add") || has(second) != (phase == "withdraw" || phase == "rollback") {
				t.Fatal("unexpected installed prefixes after the marker changed")
			}
		})
	}
}
