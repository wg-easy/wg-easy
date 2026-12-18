// Package netlinkctx binds netlink requests to the lifetime of an operation.
package netlinkctx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Execute uses a private socket in the caller's network namespace. Closing it
// interrupts a pending receive, including between fragments of a device dump.
// Keep nl's checks for interrupted dumps, even on the final NLMSG_DONE.
func Execute(ctx context.Context, req *nl.NetlinkRequest, protocol int, response uint16) ([][]byte, error) {
	var messages [][]byte
	err := withSocket(ctx, req, protocol, false, func() error {
		var err error
		messages, err = req.Execute(protocol, response)
		return err
	})
	return messages, err
}

// WalkRouteTable uses a streaming dump so a preflight can stop at the first
// conflict. Older kernels ignore table filters, so callers must check the ID.
func WalkRouteTable(ctx context.Context, family uint8, table uint32, visit func([]byte) bool) error {
	req := nl.NewNetlinkRequest(unix.RTM_GETROUTE, unix.NLM_F_DUMP)
	req.AddData(&nl.RtMsg{Family: family})
	req.AddData(nl.NewRtAttr(unix.RTA_TABLE, nl.Uint32Attr(table)))
	err := withSocket(ctx, req, unix.NETLINK_ROUTE, true, func() error {
		return req.ExecuteIter(unix.NETLINK_ROUTE, unix.RTM_NEWROUTE, visit)
	})
	if err != nil {
		return err
	}
	return ctx.Err()
}

func withSocket(ctx context.Context, req *nl.NetlinkRequest, protocol int, strict bool, execute func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	socket, err := nl.Subscribe(protocol)
	if err != nil {
		return err
	}
	defer socket.Close()
	if err := socket.SetSendTimeout(&nl.SocketTimeoutTv); err != nil {
		return err
	}
	if err := socket.SetReceiveTimeout(&nl.SocketTimeoutTv); err != nil {
		return err
	}
	if strict {
		_ = unix.SetsockoptInt(socket.GetFd(), unix.SOL_NETLINK, unix.NETLINK_GET_STRICT_CHK, 1)
	}
	stop := context.AfterFunc(ctx, socket.Close)
	defer stop()
	req.Sockets = map[int]*nl.SocketHandle{protocol: {Socket: socket}}
	err = execute()
	if err != nil && ctx.Err() != nil {
		// A confirmed collision must never look like a lost creation ACK.
		if errors.Is(err, unix.EEXIST) {
			return errors.Join(ctx.Err(), err)
		}
		return ctx.Err()
	}
	return err
}

// AddrList owns its decoder and socket. Bound each receive on a private
// handle so a stalled dump cannot consume the whole shutdown budget.
func AddrList(ctx context.Context, index, family int) ([]netlink.Addr, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	handle, err := netlink.NewHandle(unix.NETLINK_ROUTE)
	if err != nil {
		return nil, err
	}
	defer handle.Close()
	timeout := 250 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline))
		if timeout < time.Microsecond {
			return nil, context.DeadlineExceeded
		}
	}
	if err := handle.SetSocketTimeout(timeout); err != nil {
		return nil, err
	}
	addresses, err := handle.AddrList(&netlink.Device{Index: index}, family)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return addresses, err
}

// LinkList includes down interfaces, including VRFs with empty tables.
func LinkList(ctx context.Context) ([]netlink.Link, error) {
	req := nl.NewNetlinkRequest(unix.RTM_GETLINK, unix.NLM_F_DUMP)
	req.AddData(nl.NewIfInfomsg(unix.AF_UNSPEC))
	messages, err := Execute(ctx, req, unix.NETLINK_ROUTE, unix.RTM_NEWLINK)
	if err != nil {
		return nil, err
	}
	links := make([]netlink.Link, 0, len(messages))
	for _, data := range messages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(data) < unix.SizeofIfInfomsg {
			return nil, io.ErrUnexpectedEOF
		}
		link, err := netlink.LinkDeserialize(nil, data)
		if err != nil {
			return nil, err
		}
		links = append(links, link)
	}
	return links, ctx.Err()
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
