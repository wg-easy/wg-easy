//go:build !simhost

package network

import (
	"context"
	"errors"
	"testing"

	"github.com/vishvananda/netlink"
)

func lookup(name string) (*Status, error) {
	return lookupContext(context.Background(), 0, name)
}

func lookupIndex(index int) (*Status, error) {
	return lookupContext(context.Background(), index, "")
}

func TestCanceledLinkChanges(t *testing.T) {
	EnterNetworkNamespace(t)
	dev := &netlink.Dummy{Name: "wg-cancel"}
	if err := netlink.LinkAdd(dev); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	m := NewManager(t.TempDir())
	m.sessionContext = ctx
	if err := m.bringUp(linkStatus(dev)); !errors.Is(err, context.Canceled) {
		t.Errorf("bring up after cancellation: %v", err)
	}
	if err := deleteLink(ctx, dev.Index); !errors.Is(err, context.Canceled) {
		t.Errorf("delete after cancellation: %v", err)
	}
	if link, err := lookup(dev.Name); err != nil || link == nil || link.Up {
		t.Fatalf("changed link after cancellation: %+v (%v)", link, err)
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
