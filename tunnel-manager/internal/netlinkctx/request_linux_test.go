package netlinkctx

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

func TestCancelInFlightReceive(t *testing.T) {
	// Ask for loopback without requesting an ACK, then discard the only
	// response by filtering for a different type. The receive must unblock
	// without a second message and without touching another socket.
	req := nl.NewNetlinkRequest(unix.RTM_GETLINK, 0)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = 1
	req.AddData(msg)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	timer := time.AfterFunc(50*time.Millisecond, cancel)
	defer timer.Stop()
	start := time.Now()
	_, err := Execute(ctx, req, unix.NETLINK_ROUTE, unix.RTM_DELLINK)
	if !errors.Is(err, context.Canceled) || time.Since(start) > time.Second {
		t.Fatalf("canceled receive after %s: %v", time.Since(start), err)
	}
	if link, err := Link(t.Context(), 1, ""); err != nil || link.Attrs().Index != 1 {
		t.Fatalf("fresh lookup: %v (%v)", link, err)
	}
}

func TestCancellationPreservesConfirmedCollision(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := withSocket(ctx, new(nl.NetlinkRequest), unix.NETLINK_ROUTE, false, func() error {
		cancel()
		return unix.EEXIST
	})
	if !errors.Is(err, unix.EEXIST) || !errors.Is(err, context.Canceled) {
		t.Fatalf("collision during cancellation: %v", err)
	}
}

func TestAddrListCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := AddrList(ctx, 1, unix.AF_INET); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled address dump: %v", err)
	}
	addresses, err := AddrList(t.Context(), 1, unix.AF_INET)
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range addresses {
		if addr.LinkIndex != 1 || !addr.Addr().Is4() {
			t.Fatalf("unexpected loopback address: %v", addr)
		}
	}
}

func TestAddressFamiliesAndPointToPoint(t *testing.T) {
	for _, tc := range []struct {
		family               int
		address, local, want string
		bits                 uint8
		peer                 bool
	}{
		{unix.AF_INET, "192.0.2.1", "192.0.2.1", "192.0.2.1/24", 24, false},
		{unix.AF_INET, "192.0.2.2", "192.0.2.1", "192.0.2.1/32", 24, true},
		{unix.AF_INET6, "2001:db8::1", "", "2001:db8::1/64", 64, false},
		{unix.AF_INET6, "2001:db8::2", "2001:db8::1", "2001:db8::1/128", 64, true},
		{unix.AF_INET6, "::ffff:192.0.2.1", "", "::ffff:192.0.2.1/120", 120, false},
	} {
		msg := nl.NewIfAddrmsg(tc.family)
		msg.Prefixlen = tc.bits
		msg.Index = 8
		data := nl.NewRtAttr(unix.IFA_ADDRESS, netip.MustParseAddr(tc.address).AsSlice()).Serialize()
		if tc.local != "" {
			data = append(data, nl.NewRtAttr(unix.IFA_LOCAL, netip.MustParseAddr(tc.local).AsSlice()).Serialize()...)
		}
		data = append(data, nl.NewRtAttr(unix.IFA_FLAGS, nl.Uint32Attr(unix.IFA_F_TENTATIVE)).Serialize()...)
		addr, err := decodeAddress(msg, data)
		if err != nil || addr.LinkIndex != 8 || addr.Prefix.String() != tc.want || addr.PointToPoint != tc.peer || addr.Flags != unix.IFA_F_TENTATIVE {
			t.Errorf("decoded %s local %s: %+v (%v)", tc.address, tc.local, addr, err)
		}
	}
}
