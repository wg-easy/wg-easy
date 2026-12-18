//go:build !simhost

package network

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
	"golang.org/x/sys/unix"
)

func lookup(name string) (*Status, error) {
	return lookupContext(context.Background(), 0, name)
}

func lookupIndex(index int) (*Status, error) {
	return lookupContext(context.Background(), index, "")
}

func TestCanceledUpdateReleasesLinkTag(t *testing.T) {
	t.Run("session", func(t *testing.T) { checkCanceledUpdate(t, false, false) })
	t.Run("during shutdown", func(t *testing.T) { checkCanceledUpdate(t, true, false) })
	t.Run("peer withdrawal", func(t *testing.T) { checkCanceledUpdate(t, true, true) })
}

func checkCanceledUpdate(t *testing.T, duringShutdown, withdrawal bool) {
	EnterNetworkNamespace(t)
	dev := &netlink.Dummy{Name: "wg-tag"}
	if err := netlink.LinkAdd(dev); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if duringShutdown {
		session := ctx
		var release context.CancelFunc
		ctx, release = shutdown.WithGrace(session, t.Context(), shutdown.CleanupGrace)
		defer release()
		if withdrawal {
			// withdrawRecordedPeers leaves half the grace for suspension.
			ctx, release = shutdown.Share(session, ctx, 2)
			defer release()
		}
	}
	inspect := func(work context.Context) (*Status, error) {
		link, err := lookupContext(work, 0, dev.Name)
		if err != nil || link == nil || len(link.altNames) != 1 {
			t.Fatalf("temporary tag: %+v, %v", link, err)
		}
		cancel()
		<-work.Done()
		return link, nil
	}
	err := changeTaggedLink(ctx, linkStatus(dev), inspect, unix.RTM_SETLINK, func(*nl.NetlinkRequest, *nl.IfInfomsg) {}, false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("update after cancellation: %v", err)
	}
	if link, err := lookup(dev.Name); err != nil || link == nil || len(link.altNames) != 0 {
		t.Fatalf("tag survived cancellation: %+v (%v)", link, err)
	}
}

func TestCanceledCreateLeavesNoLink(t *testing.T) {
	EnterNetworkNamespace(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	const name = "wg-cancel"
	driver := &restartDriver{kind: "wireguard"}
	if _, err := newLinkDriver(ctx, driver.kind, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("driver selection after cancellation: %v", err)
	}
	if err := addKernelLink(ctx, name, driver.kind, 42); !errors.Is(err, context.Canceled) {
		t.Errorf("kernel link add after cancellation: %v", err)
	}
	if _, err := create(ctx, name, driver.kind, "", 42, driver, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("creation after cancellation: %v", err)
	}
	if link, err := lookup(name); err != nil || link != nil {
		t.Fatalf("link after canceled creation: %+v (%v)", link, err)
	}
}

func TestKernelFamilyCapabilities(t *testing.T) {
	// The controller is present even when both VPN drivers run in userspace.
	const kind = "nlctrl"
	family, err := netlink.GenlFamilyGet(kind)
	if err != nil {
		t.Fatal(err)
	}
	version, maxAttr, err := kernelFamily(t.Context(), kind)
	if err != nil || version != family.Version || maxAttr != family.MaxAttr {
		t.Fatalf("family version=%d maxAttr=%d (%v), want %d and %d", version, maxAttr, err, family.Version, family.MaxAttr)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := kernelFamily(ctx, kind); !errors.Is(err, context.Canceled) {
		t.Fatalf("family lookup after cancellation: %v", err)
	}
}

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
				live, err := table.read(t.Context(), dev.Index, false)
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
