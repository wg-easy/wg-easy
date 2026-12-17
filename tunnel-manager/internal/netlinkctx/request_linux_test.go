package netlinkctx

import (
	"context"
	"errors"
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
		if addr.LinkIndex != 1 || addr.IP.To4() == nil {
			t.Fatalf("unexpected loopback address: %v", addr)
		}
	}
}
