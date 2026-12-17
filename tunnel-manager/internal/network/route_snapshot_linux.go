//go:build !simhost

package network

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"syscall"

	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"golang.org/x/sys/unix"
)

const rtaNextHopID = 30 // Linux RTA_NH_ID, absent from x/sys/unix.

// The high-level netlink.Route omits source selectors and unknown attributes.
// Read the original attributes so a source-specific route cannot cover a peer
// and an operator's replacement cannot be mistaken for one we installed.
// The endpoint policy check also needs to see conditional routes that might
// return a learned peer's traffic to the main table.
func (t routeTable) read(index int, forEndpointPolicy bool) (routeSnapshot, error) {
	return t.readRoutes(index, forEndpointPolicy, nil)
}

type nexthopDump func() (map[uint32][]routeHop, error)

func (t routeTable) readRoutes(index int, forEndpointPolicy bool, poolNexthops nexthopDump) (routeSnapshot, error) {
	sock, err := nl.Subscribe(unix.NETLINK_ROUTE)
	if err != nil {
		return nil, err
	}
	defer sock.Close()
	if err := sock.SetSendTimeout(&nl.SocketTimeoutTv); err != nil {
		return nil, err
	}
	if err := sock.SetReceiveTimeout(&nl.SocketTimeoutTv); err != nil {
		return nil, err
	}
	// Older kernels ignore table filters on non-strict dumps. record also
	// checks the table, so the same request works without the socket option.
	_ = unix.SetsockoptInt(sock.GetFd(), unix.SOL_NETLINK, unix.NETLINK_GET_STRICT_CHK, 1)
	req := nl.NewNetlinkRequest(unix.RTM_GETROUTE, unix.NLM_F_DUMP)
	req.Sockets = map[int]*nl.SocketHandle{unix.NETLINK_ROUTE: {Socket: sock}}
	req.AddData(&nl.RtMsg{Family: t.family()})
	req.AddData(nl.NewRtAttr(unix.RTA_TABLE, nl.Uint32Attr(t.id)))

	live := make(routeSnapshot)
	var parseErr error
	err = req.ExecuteIter(unix.NETLINK_ROUTE, unix.RTM_NEWROUTE, func(data []byte) bool {
		parseErr = live.record(data, t, index, forEndpointPolicy, poolNexthops)
		return parseErr == nil
	})
	if errors.Is(err, unix.ENOENT) {
		return routeSnapshot{}, nil // A table is created with its first route.
	}
	return live, errors.Join(err, parseErr)
}

// Drain notifications without waiting. An overflow, truncated datagram or busy
// producer falls back to ordinary dumps for the rest of this withdrawal batch.
func (t routeTable) collectRouteChanges(watch *nl.NetlinkSocket, index int, changed map[netip.Prefix]bool) bool {
	return readRouteChanges(watch, func(msg syscall.NetlinkMessage) bool {
		updated := make(routeSnapshot)
		if err := updated.record(msg.Data, t, index, true, nil); err != nil {
			return false
		}
		for prefix := range updated {
			changed[prefix] = true
		}
		return true
	})
}

// Listen during each startup hook, including when it deletes and re-adds
// a route with identical attributes. A snapshot before and after would miss it.
func (m *Manager) watchHookRoutes(name string) func() {
	watch, err := nl.Subscribe(unix.NETLINK_ROUTE, unix.RTNLGRP_IPV4_ROUTE, unix.RTNLGRP_IPV6_ROUTE)
	return func() {
		link := &m.generation(name).link
		if err != nil {
			link.hookRoutes.unknown = true
			return
		}
		defer watch.Close()
		added := make(routeSnapshot)
		complete := readRouteChanges(watch, func(msg syscall.NetlinkMessage) bool {
			if msg.Header.Type == unix.RTM_DELROUTE {
				return true
			}
			if len(msg.Data) < unix.SizeofRtMsg {
				return false
			}
			table := routeTable{unix.RT_TABLE_MAIN, msg.Data[0] == unix.AF_INET6}
			return added.record(msg.Data, table, link.index, true, nil) == nil
		})
		link.hookRoutes.unknown = link.hookRoutes.unknown || !complete
		if len(added) != 0 && link.hookRoutes.changed == nil {
			link.hookRoutes.changed = make(map[routePriority]bool)
		}
		for prefix, entries := range added {
			for _, entry := range entries {
				link.hookRoutes.changed[routePriority{prefix, entry.metric}] = true
			}
		}
	}
}

func readRouteChanges(watch *nl.NetlinkSocket, visit func(syscall.NetlinkMessage) bool) bool {
	var buf [8192]byte
	for range 64 {
		n, from, err := unix.Recvfrom(watch.GetFd(), buf[:], unix.MSG_DONTWAIT|unix.MSG_TRUNC)
		if errors.Is(err, unix.EAGAIN) {
			return true
		}
		sender, ok := from.(*unix.SockaddrNetlink)
		if err != nil || n > len(buf) || !ok || sender.Pid != 0 {
			return false
		}
		msgs, err := syscall.ParseNetlinkMessage(buf[:n])
		if err != nil {
			return false
		}
		for _, msg := range msgs {
			if msg.Header.Type != unix.RTM_NEWROUTE && msg.Header.Type != unix.RTM_DELROUTE {
				return false
			}
			if !visit(msg) {
				return false
			}
		}
	}
	return false
}

func (s routeSnapshot) record(data []byte, t routeTable, linkIndex int, forEndpointPolicy bool, poolNexthops nexthopDump) error {
	if len(data) < unix.SizeofRtMsg {
		return io.ErrUnexpectedEOF
	}
	msg := nl.DeserializeRtMsg(data)
	conditional := msg.Src_len != 0 || msg.Tos != 0
	if msg.Family != t.family() || (!forEndpointPolicy && conditional) || msg.Flags&unix.RTM_F_CLONED != 0 {
		return nil
	}
	attrs, err := nl.ParseRouteAttr(data[msg.Len():])
	if err != nil {
		return err
	}
	dst := t.defaultPrefix().Addr()
	table := uint32(msg.Table)
	var index int
	var multipath []byte
	route := liveRoute{
		otherSocket:    msg.Tos != 0,
		sourceSpecific: msg.Src_len != 0,
		direct:         msg.Type == unix.RTN_UNICAST,
		offTunnel:      (msg.Type == unix.RTN_UNICAST || msg.Type == unix.RTN_LOCAL) && !conditional && msg.Flags&(unix.RTNH_F_DEAD|unix.RTNH_F_LINKDOWN) == 0,
		managed:        msg.Protocol == policy.RouteProtocol && msg.Flags == 0 && msg.Scope == t.scope(),
	}
	for _, attr := range attrs {
		value := attr.Value
		kind := attr.Attr.Type
		switch kind {
		case unix.RTA_TABLE, unix.RTA_OIF, unix.RTA_PRIORITY, rtaNextHopID:
			if len(value) != 4 {
				return io.ErrUnexpectedEOF
			}
		}
		switch kind {
		case unix.RTA_SRC:
			addr, ok := netip.AddrFromSlice(value)
			prefix := netip.PrefixFrom(addr, int(msg.Src_len))
			if !ok || addr.BitLen() != dst.BitLen() || !prefix.IsValid() {
				return errors.New("invalid route source")
			}
			// Fresh peers start with an unspecified local source. Linux
			// can match a source-specific entry such as "from ::/1".
			route.otherSocket = route.otherSocket || !prefix.Masked().Addr().IsUnspecified()
			route.managed = false
		case unix.RTA_DST:
			addr, ok := netip.AddrFromSlice(value)
			if !ok || addr.BitLen() != dst.BitLen() {
				return errors.New("invalid route destination")
			}
			dst = addr
		case unix.RTA_TABLE:
			table = nl.NativeEndian().Uint32(value)
		case unix.RTA_OIF:
			index = int(nl.NativeEndian().Uint32(value))
		case unix.RTA_PRIORITY:
			route.metric = nl.NativeEndian().Uint32(value)
		case unix.RTA_PREF:
			route.managed = route.managed && len(value) == 1 && value[0] == 0
		case unix.RTA_CACHEINFO:
			// IPv6 can report cache counters even for a permanent route.
			route.managed = route.managed && len(value) >= 12 && nl.NativeEndian().Uint32(value[8:12]) == 0
		case unix.RTA_MULTIPATH, rtaNextHopID:
			if kind == unix.RTA_MULTIPATH {
				multipath = value
			} else {
				route.nextHopID = nl.NativeEndian().Uint32(value)
			}
			if forEndpointPolicy && poolNexthops == nil {
				route.offTunnel = false
			}
			route.direct = false
		case unix.RTA_ENCAP, unix.RTA_ENCAP | unix.NLA_F_NESTED, unix.RTA_ENCAP_TYPE, unix.RTA_NEWDST:
			if forEndpointPolicy {
				route.offTunnel = false
			}
			route.direct = false
		case unix.RTA_GATEWAY, unix.RTA_VIA:
			route.direct = false
		default:
			route.managed = false
		}
	}
	if table != t.id {
		return nil
	}
	prefix := netip.PrefixFrom(dst, int(msg.Dst_len))
	if !prefix.IsValid() {
		return errors.New("invalid route prefix length")
	}
	route.index = index
	route.removedWithLink = index == linkIndex && index != 0
	route.direct = route.direct && route.removedWithLink
	// IPv4 flushes an inline multipath route when any device departs.
	// IPv6 and nexthop objects keep their remaining members. The same
	// prediction applies to host routes, site prefixes and defaults.
	var hops []routeHop
	switch {
	case multipath != nil:
		if err := walkMultipath(multipath, func(hop routeHop) { hops = append(hops, hop) }); err != nil {
			return err
		}
	case index != 0:
		hops = []routeHop{{index: index}}
	case route.nextHopID != 0 && poolNexthops != nil:
		objects, err := poolNexthops()
		if err != nil {
			return fmt.Errorf("read route nexthops: %w", err)
		}
		hops = objects[route.nextHopID]
		if len(hops) == 0 {
			return fmt.Errorf("route references missing nexthop %d", route.nextHopID)
		}
	}
	if len(hops) > 0 {
		anyHop := msg.Family == unix.AF_INET && route.nextHopID == 0
		route.removedWithLink = removedWithLink(hops, linkIndex, anyHop)
		route.nextHopID = 0
	}
	if poolNexthops != nil && msg.Type == unix.RTN_UNICAST {
		if err := route.inspectHops(hops, linkIndex, msg); err != nil {
			return err
		}
	} else {
		route.offTunnel = route.offTunnel && index != 0 && index != linkIndex
	}
	route.managed = route.managed && route.direct && route.metric == t.metric()
	s[prefix] = append(s[prefix], route)
	return nil
}

func removedWithLink(hops []routeHop, index int, anyHop bool) bool {
	if index == 0 || len(hops) == 0 {
		return false
	}
	if anyHop {
		return slices.ContainsFunc(hops, func(hop routeHop) bool { return hop.index == index })
	}
	return !slices.ContainsFunc(hops, func(hop routeHop) bool { return hop.index != index })
}

// A carrier-down route can still win the lookup when Linux is configured
// to use it. It cannot prove reachability. Keep those facts separate.
func (r *liveRoute) inspectHops(hops []routeHop, linkIndex int, msg *nl.RtMsg) error {
	r.skipped = true
	for _, hop := range hops {
		if hop.index == linkIndex && linkIndex != 0 {
			r.offTunnel = false
			continue
		}
		flags := hop.flags | msg.Flags
		if flags&unix.RTNH_F_DEAD != 0 {
			continue
		}
		if flags&unix.RTNH_F_LINKDOWN != 0 && hop.index != 0 {
			link, err := net.InterfaceByIndex(hop.index)
			if err != nil {
				return err
			}
			usable, err := usableRouteHop(int(msg.Family), link.Name, flags)
			if err != nil {
				return err
			}
			if !usable {
				continue
			}
		}
		if r.skipped {
			r.index = hop.index
		} else if r.index != hop.index {
			r.index = 0
		}
		r.skipped = false
		if hop.index <= 0 || hop.opaque || flags&(unix.RTNH_F_LINKDOWN|unix.RTNH_F_UNRESOLVED) != 0 {
			r.offTunnel = false
		}
	}
	r.offTunnel = r.offTunnel && !r.skipped
	return nil
}

type routeHop struct {
	index  int
	flags  uint32
	opaque bool // Encapsulation, destination rewriting or a blackhole.
}

func walkMultipath(data []byte, visit func(routeHop)) error {
	for len(data) > 0 {
		if len(data) < unix.SizeofRtNexthop {
			return io.ErrUnexpectedEOF
		}
		hop := nl.DeserializeRtNexthop(data)
		size := (int(hop.RtNexthop.Len) + 3) &^ 3
		if hop.RtNexthop.Len < unix.SizeofRtNexthop || size > len(data) {
			return io.ErrUnexpectedEOF
		}
		attrs, err := nl.ParseRouteAttr(data[unix.SizeofRtNexthop:hop.RtNexthop.Len])
		if err != nil {
			return err
		}
		opaque := slices.ContainsFunc(attrs, func(attr syscall.NetlinkRouteAttr) bool {
			switch attr.Attr.Type &^ (unix.NLA_F_NESTED | unix.NLA_F_NET_BYTEORDER) {
			case unix.RTA_ENCAP, unix.RTA_ENCAP_TYPE, unix.RTA_NEWDST:
				return true
			}
			return false
		})
		visit(routeHop{int(hop.Ifindex), uint32(hop.Flags), opaque})
		data = data[size:]
	}
	return nil
}

// With nexthop_compat_mode disabled, the route carries only its nexthop ID.
// A group is removed along with the link only if it loses every member.
func nexthopsRemovedWithLink(index int) (map[uint32]bool, error) {
	objects, err := readNexthops()
	if err != nil {
		return nil, err
	}
	removed := make(map[uint32]bool)
	for id, hops := range objects {
		removed[id] = removedWithLink(hops, index, false)
	}
	return removed, nil
}

func readNexthops() (map[uint32][]routeHop, error) {
	req := nl.NewNetlinkRequest(unix.RTM_GETNEXTHOP, unix.NLM_F_DUMP)
	req.AddRawData(make([]byte, unix.SizeofNhmsg))
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWNEXTHOP)
	if err != nil {
		return nil, err
	}
	objects := make(map[uint32][]routeHop)
	groupFlags := make(map[uint32]uint32)
	groups := make(map[uint32][]uint32)
	for _, message := range messages {
		if len(message) < unix.SizeofNhmsg {
			return nil, io.ErrUnexpectedEOF
		}
		attrs, err := nl.ParseRouteAttr(message[unix.SizeofNhmsg:])
		if err != nil {
			return nil, err
		}
		var id, device uint32
		var members []uint32
		var opaque bool
		for _, attr := range attrs {
			kind := attr.Attr.Type &^ (unix.NLA_F_NESTED | unix.NLA_F_NET_BYTEORDER)
			switch kind {
			case unix.NHA_ID, unix.NHA_OIF:
				if len(attr.Value) != 4 {
					return nil, io.ErrUnexpectedEOF
				}
				value := nl.NativeEndian().Uint32(attr.Value)
				if kind == unix.NHA_ID {
					id = value
				} else {
					device = value
				}
			case unix.NHA_GROUP:
				data := attr.Value
				if len(data)%unix.SizeofNexthopGrp != 0 {
					return nil, io.ErrUnexpectedEOF
				}
				for len(data) > 0 {
					members = append(members, nl.NativeEndian().Uint32(data))
					data = data[unix.SizeofNexthopGrp:]
				}
			case unix.NHA_BLACKHOLE, unix.NHA_ENCAP, unix.NHA_ENCAP_TYPE:
				opaque = true
			}
		}
		flags := nl.NativeEndian().Uint32(message[4:8])
		if len(members) > 0 {
			groups[id], groupFlags[id] = members, flags
		} else {
			objects[id] = []routeHop{{int(device), flags, opaque}}
		}
	}
	for group, members := range groups {
		for _, id := range members {
			hops, ok := objects[id]
			if !ok {
				return nil, fmt.Errorf("nexthop group %d references missing member %d", group, id)
			}
			for _, hop := range hops {
				hop.flags |= groupFlags[group]
				objects[group] = append(objects[group], hop)
			}
		}
	}
	return objects, nil
}
