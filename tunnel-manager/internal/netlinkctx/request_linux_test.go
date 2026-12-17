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
