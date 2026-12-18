//go:build !simhost

package network

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/vishvananda/netlink"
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
			failures := table.removeStaleRoutes(batch, routeSnapshot{}, owned, nil)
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
