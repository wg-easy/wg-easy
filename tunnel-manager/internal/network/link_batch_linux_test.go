//go:build !simhost

package network

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"golang.org/x/sys/unix"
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
	for _, selected := range []*restartDriver{nil, driver} {
		if _, err := create(ctx, name, driver.kind, "", 42, selected, nil); !errors.Is(err, context.Canceled) {
			t.Errorf("creation after cancellation (prepared=%t): %v", selected != nil, err)
		}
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

func TestKernelFamilyReply(t *testing.T) {
	header := (&nl.Genlmsg{Command: unix.CTRL_CMD_NEWFAMILY, Version: nl.GENL_CTRL_VERSION}).Serialize()
	version := nl.NewRtAttr(nl.GENL_CTRL_ATTR_VERSION, nl.Uint32Attr(0)).Serialize()
	maxAttr := nl.NewRtAttr(nl.GENL_CTRL_ATTR_MAXATTR, nl.Uint32Attr(0)).Serialize()
	for _, partial := range [][]byte{header, slices.Concat(header, version), slices.Concat(header, maxAttr)} {
		if _, _, err := decodeKernelFamily([][]byte{partial}); err == nil || kernelDriverUnavailable(err) {
			t.Errorf("missing capabilities must fail inspection: %x (%v)", partial, err)
		}
	}
	v, max, err := decodeKernelFamily([][]byte{slices.Concat(header, version, maxAttr)})
	if err != nil || v != 0 || max != 0 {
		t.Fatalf("present zero capabilities: version=%d maxAttr=%d (%v)", v, max, err)
	}
}

func TestMissingKernelDriver(t *testing.T) {
	EnterNetworkNamespace(t)
	const kind, name = "wg-missing", "wg-probe"
	if _, _, err := kernelFamily(t.Context(), kind); !errors.Is(err, unix.ENOENT) {
		t.Fatalf("missing generic netlink family: %v", err)
	}
	// A prepared kernel start must fail if the module disappeared.
	t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", "/missing-vpn-driver")
	driver := &restartDriver{kind: kind}
	if _, err := create(t.Context(), name, kind, "", 42, driver, nil); !errors.Is(err, unix.EOPNOTSUPP) {
		t.Fatalf("prepared link creation with missing kind: %v", err)
	}
	if _, err := create(t.Context(), name, kind, "", 42, nil, nil); !errors.Is(err, unix.ENOENT) {
		t.Fatalf("direct userspace fallback: %v", err)
	}
}

func TestDirectAndPreparedDrivers(t *testing.T) {
	for _, kind := range []string{vpn.WireGuard, vpn.AmneziaWG} {
		t.Run(kind, func(t *testing.T) {
			EnterNetworkNamespace(t)
			const name, missing = "wg-driver", "/missing-vpn-driver"
			t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", missing)
			_, familyErr := netlink.GenlFamilyGet(kind)
			driver, preparedErr := newLinkDriver(t.Context(), kind, nil)
			_, directErr := create(t.Context(), name, kind, "", 42, nil, nil)
			if errors.Is(familyErr, unix.ENOENT) {
				for _, err := range []error{directErr, preparedErr} {
					if e, ok := errors.AsType[*exec.Error](err); !ok || e.Name != missing {
						t.Errorf("expected userspace fallback: %v", err)
					}
				}
				return
			}
			if familyErr != nil || preparedErr != nil || directErr != nil || driver.executable != nil {
				t.Fatalf("family: %v, preparation: %v, direct creation: %v", familyErr, preparedErr, directErr)
			}
			if link, err := lookup(name); err != nil || link == nil || link.Kind != kind {
				t.Fatalf("kernel link: %+v (%v)", link, err)
			}
		})
	}
}

func TestDirectStartReportsKernelLinkFailure(t *testing.T) {
	EnterNetworkNamespace(t)
	t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", "/missing-vpn-driver")
	// The dummy kind is available even on userspace-only VPN hosts.
	if _, err := create(t.Context(), "bad/name", "dummy", "", 42, nil, nil); !errors.Is(err, unix.EINVAL) {
		t.Fatalf("invalid kernel link name: %v", err)
	}
}
