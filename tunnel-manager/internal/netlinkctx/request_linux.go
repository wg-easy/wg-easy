// Package netlinkctx binds netlink requests to the lifetime of an operation.
package netlinkctx

import (
	"context"
	"fmt"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Execute uses a private socket in the caller's network namespace. Closing it
// interrupts a pending receive, including between fragments of a device dump.
// Keep nl's checks for interrupted dumps, even on the final NLMSG_DONE.
func Execute(ctx context.Context, req *nl.NetlinkRequest, protocol int, response uint16) ([][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	socket, err := nl.Subscribe(protocol)
	if err != nil {
		return nil, err
	}
	defer socket.Close()
	if err := socket.SetSendTimeout(&nl.SocketTimeoutTv); err != nil {
		return nil, err
	}
	if err := socket.SetReceiveTimeout(&nl.SocketTimeoutTv); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, socket.Close)
	defer stop()
	req.Sockets = map[int]*nl.SocketHandle{protocol: {Socket: socket}}
	messages, err := req.Execute(protocol, response)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return messages, err
}

// Link selects by index, or by primary name if the index is zero.
func Link(ctx context.Context, index int, name string) (netlink.Link, error) {
	req := nl.NewNetlinkRequest(unix.RTM_GETLINK, 0)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(index)
	req.AddData(msg)
	if index == 0 {
		req.AddData(nl.NewRtAttr(unix.IFLA_IFNAME, nl.ZeroTerminated(name)))
	}
	replies, err := Execute(ctx, req, unix.NETLINK_ROUTE, unix.RTM_NEWLINK)
	if err != nil {
		return nil, err
	}
	if len(replies) != 1 {
		return nil, fmt.Errorf("expected one link, got %d", len(replies))
	}
	return netlink.LinkDeserialize(nil, replies[0])
}
