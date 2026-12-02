package network

import (
	"errors"
	"net/netip"
	"os"
	"runtime"
	"testing"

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

func TestRouteReplacementAfterSnapshot(t *testing.T) {
	EnterNetworkNamespace(t)
	link := &netlink.Dummy{Name: "routes"}
	if err := netlink.LinkAdd(link); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	prefix := netip.MustParsePrefix("192.0.2.0/24")
	table := routeTable{id: 100}
	if err := table.changeRoute(unix.RTM_NEWROUTE, link.Index, prefix); err != nil {
		t.Fatal(err)
	}
	live, err := table.read(link.Index, false)
	if err != nil {
		t.Fatal(err)
	}
	dst := iputil.IPNetFromPrefix(prefix)
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Dst: &dst, Table: 100}, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
	if err != nil || len(routes) != 1 {
		t.Fatalf("expected one route: %v (%v)", routes, err)
	}
	routes[0].MTU = 1400
	if err := netlink.RouteReplace(&routes[0]); err != nil {
		t.Fatal(err)
	}
	owned := map[netip.Prefix]bool{prefix: true}
	if failures := table.removeStaleRoutes(link.Index, live, owned, nil); len(failures) != 0 {
		t.Fatal(failures)
	}
	if owned[prefix] || len(live[prefix]) != 1 || live[prefix][0].managed {
		t.Fatalf("replacement was lost or still claimed: %v, owned %v", live, owned)
	}
}
