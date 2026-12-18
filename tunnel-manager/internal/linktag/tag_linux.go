// Package linktag addresses Linux link operations by a temporary alternate name.
package linktag

import (
	"context"
	"crypto/rand"
	"errors"

	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/netlinkctx"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
	"golang.org/x/sys/unix"
)

// Attach selects a candidate by index, or by primary name if index is zero.
// The caller must verify ownership and the new tag together before using it.
func Attach(ctx, cleanup context.Context, index int, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// WireGuard's generic netlink selector is limited to IFNAMSIZ.
	tag := rand.Text()[:unix.IFNAMSIZ-1]
	err := change(ctx, unix.RTM_NEWLINKPROP, index, unix.IFLA_IFNAME, name, tag)
	if err != nil {
		return "", attachFailure(cleanup, tag, err, Remove)
	}
	return tag, nil
}

// Cancellation can interrupt the ACK after Linux added the tag. A reported
// collision, however, identifies someone else's name even during shutdown.
func attachFailure(cleanup context.Context, tag string, err error, remove func(context.Context, string) error) error {
	if errors.Is(err, unix.EEXIST) || !(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return err
	}
	return errors.Join(err, remove(cleanup, tag))
}

// Remove selects the link by its tag so cleanup also works after a rename.
func Remove(ctx context.Context, tag string) error {
	ctx, cancel := context.WithTimeout(ctx, shutdown.CleanupGrace)
	defer cancel()
	err := change(ctx, unix.RTM_DELLINKPROP, 0, unix.IFLA_ALT_IFNAME, tag, tag)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENODEV) {
		return nil
	}
	return err
}

func change(ctx context.Context, op, index, selector int, lookupName, tag string) error {
	req := nl.NewNetlinkRequest(op, unix.NLM_F_ACK)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(index)
	req.AddData(msg)
	if index == 0 {
		req.AddData(nl.NewRtAttr(selector, nl.ZeroTerminated(lookupName)))
	}
	props := nl.NewRtAttr(unix.IFLA_PROP_LIST|unix.NLA_F_NESTED, nil)
	props.AddRtAttr(unix.IFLA_ALT_IFNAME, nl.ZeroTerminated(tag))
	req.AddData(props)
	_, err := netlinkctx.Execute(ctx, req, unix.NETLINK_ROUTE, 0)
	return err
}
