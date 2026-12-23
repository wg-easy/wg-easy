// Package netlinkctx binds netlink requests to the lifetime of an operation.
package netlinkctx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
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
		// ExecuteIter drains a shared socket even on false. Our socket is
		// private, so stop the receive as soon as the answer is known.
		stopped := false
		err := req.ExecuteIter(unix.NETLINK_ROUTE, unix.RTM_NEWROUTE, func(data []byte) bool {
			if visit(data) {
				return true
			}
			stopped = true
			req.Sockets[unix.NETLINK_ROUTE].Socket.Close()
			return false
		})
		if stopped {
			return ctx.Err()
		}
		return err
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

// Address is the local assignment. Point-to-point prefixes belong to the
// peer and must never confirm a gateway on this interface.
type Address struct {
	netip.Prefix
	LinkIndex    int
	Flags        uint32
	PointToPoint bool
}

// AddrList uses the same interruptible dump as device and route queries.
// A zero index requests all interfaces.
func AddrList(ctx context.Context, index, family int) ([]Address, error) {
	// Preserve the shutdown budget even for a detached cleanup. This is
	// one deadline for the whole dump, including all its fragments.
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	req := nl.NewNetlinkRequest(unix.RTM_GETADDR, unix.NLM_F_DUMP)
	req.AddData(nl.NewIfAddrmsg(family))
	messages, err := Execute(ctx, req, unix.NETLINK_ROUTE, unix.RTM_NEWADDR)
	if err != nil {
		return nil, err
	}
	var addresses []Address
	for _, data := range messages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(data) < unix.SizeofIfAddrmsg {
			return nil, io.ErrUnexpectedEOF
		}
		msg := nl.DeserializeIfAddrmsg(data)
		if index != 0 && int(msg.Index) != index || family != unix.AF_UNSPEC && int(msg.Family) != family ||
			msg.Family != unix.AF_INET && msg.Family != unix.AF_INET6 {
			continue
		}
		address, err := decodeAddress(msg, data[msg.Len():])
		if err != nil {
			return nil, err
		}
		addresses = append(addresses, address)
	}
	return addresses, ctx.Err()
}

func decodeAddress(msg *nl.IfAddrmsg, data []byte) (Address, error) {
	attrs, err := nl.ParseRouteAttr(data)
	if err != nil {
		return Address{}, err
	}
	addr := Address{LinkIndex: int(msg.Index), Flags: uint32(msg.Flags)}
	var local, destination netip.Addr
	for _, attr := range attrs {
		switch attr.Attr.Type {
		case unix.IFA_LOCAL, unix.IFA_ADDRESS:
			ip, ok := netip.AddrFromSlice(attr.Value)
			if !ok || ip.Is6() != (msg.Family == unix.AF_INET6) {
				return Address{}, errors.New("invalid interface address family")
			}
			if attr.Attr.Type == unix.IFA_LOCAL {
				local = ip
			} else {
				destination = ip
			}
		case unix.IFA_FLAGS:
			if len(attr.Value) != 4 {
				return Address{}, io.ErrUnexpectedEOF
			}
			addr.Flags = nl.NativeEndian().Uint32(attr.Value)
		}
	}
	if !local.IsValid() {
		local = destination
	}
	addr.Prefix = netip.PrefixFrom(local, int(msg.Prefixlen))
	if !addr.IsValid() {
		return Address{}, errors.New("invalid interface address prefix")
	}
	if destination.IsValid() && local != destination {
		addr.PointToPoint = true
		addr.Prefix = netip.PrefixFrom(local, local.BitLen())
	}
	return addr, nil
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
