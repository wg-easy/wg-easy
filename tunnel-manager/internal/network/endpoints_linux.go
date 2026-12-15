//go:build !simhost

package network

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strconv"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"golang.org/x/sys/unix"
)

type socketRoute struct {
	index, mtu             int
	table, metric          uint32
	prefixBits             int
	unicast, localDelivery bool
}

// A regular UDP lookup selects a single ECMP nexthop. Local and anycast
// replies can name lo, so identify their owner from the matched FIB entry.
func (paths routeEndpoints) endpointEgress(ep netip.AddrPort) (socketRoute, error) {
	route, err := paths.lookupRoute(ep, 0)
	if err == nil && route.localDelivery {
		return paths.lookupRoute(ep, unix.RTM_F_FIB_MATCH)
	}
	return route, err
}

// Endpoint zones use primary interface names or numeric indices. Distinguish a
// vanished uplink from failure to inspect the namespace during a restart.
func endpointZoneLink(zone string) (netlink.Link, error) {
	index, parseErr := strconv.ParseUint(zone, 10, 32)
	var link netlink.Link
	var err error
	if parseErr == nil {
		link, err = netlink.LinkByIndex(int(index))
	} else {
		link, err = netlink.LinkByName(zone)
	}
	if _, missing := errors.AsType[netlink.LinkNotFoundError](err); missing {
		return nil, fmt.Errorf("IPv6 zone %q is unavailable: %w", zone, ErrRouteConflict)
	}
	if err != nil {
		return nil, err
	}
	if parseErr != nil && link.Attrs().Name != zone {
		return nil, fmt.Errorf("IPv6 zone %q is no longer an interface name: %w", zone, ErrRouteConflict)
	}
	return link, nil
}

// A global destination scoped to a VRF uses its dynamic table but clears
// the output-interface constraint before Linux consults its policy rules.
func endpointScope(addr netip.Addr) (index int, vrf uint32, err error) {
	if addr.Zone() == "" {
		return 0, 0, nil
	}
	link, err := endpointZoneLink(addr.Zone())
	if err != nil {
		return 0, 0, err
	}
	if master, ok := link.(*netlink.Vrf); ok && !iputil.RequiresIPv6Scope(addr) {
		return 0, master.Table, nil
	}
	return link.Attrs().Index, 0, nil
}

// Include the WireGuard UDP socket selectors so policy routing resolves the
// same underlay as an encrypted packet, including for a learned endpoint.
func (paths routeEndpoints) lookup(endpoint netip.AddrPort, flags uint32) socketRoute {
	route, _ := paths.lookupRoute(endpoint, flags)
	return route
}

func (paths routeEndpoints) lookupRoute(endpoint netip.AddrPort, flags uint32) (socketRoute, error) {
	ip, family := endpoint.Addr().AsSlice(), unix.AF_INET
	if endpoint.Addr().Is6() {
		family = unix.AF_INET6
	}
	req := nl.NewNetlinkRequest(unix.RTM_GETROUTE, unix.NLM_F_REQUEST)
	msg := unix.RtMsg{Family: uint8(family), Dst_len: uint8(len(ip) * 8), Flags: flags}
	if family == unix.AF_INET {
		msg.Flags |= unix.RTM_F_LOOKUP_TABLE // IPv4 otherwise reports the main table.
	}
	req.AddData(&nl.RtMsg{RtMsg: msg})
	req.AddData(nl.NewRtAttr(unix.RTA_DST, ip))
	req.AddData(nl.NewRtAttr(unix.RTA_MARK, nl.Uint32Attr(uint32(paths.firewallMark))))
	if paths.listenPort != 0 {
		req.AddData(nl.NewRtAttr(unix.RTA_IP_PROTO, []byte{unix.IPPROTO_UDP}))
		req.AddData(nl.NewRtAttr(unix.RTA_SPORT, binary.BigEndian.AppendUint16(nil, uint16(paths.listenPort))))
		req.AddData(nl.NewRtAttr(unix.RTA_DPORT, binary.BigEndian.AppendUint16(nil, endpoint.Port())))
	}
	if zone := paths.socketAddress(endpoint.Addr()).Zone(); zone != "" {
		scope, err := iputil.ZoneIndex(zone)
		if err != nil {
			return socketRoute{}, err
		}
		req.AddData(nl.NewRtAttr(unix.RTA_OIF, nl.Uint32Attr(scope)))
	}
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWROUTE)
	if err != nil {
		return socketRoute{}, err
	}
	if len(messages) == 0 || len(messages[0]) < unix.SizeofRtMsg {
		return socketRoute{}, io.ErrUnexpectedEOF
	}
	attrs, err := nl.ParseRouteAttr(messages[0][unix.SizeofRtMsg:])
	if err != nil {
		return socketRoute{}, err
	}
	reply := nl.DeserializeRtMsg(messages[0])
	if flags&unix.RTM_F_FIB_MATCH != 0 && reply.Flags&unix.RTM_F_CLONED != 0 {
		return socketRoute{}, errors.New("kernel returned a cloned route for a FIB lookup")
	}
	route := socketRoute{
		table:         uint32(reply.Table),
		prefixBits:    int(reply.Dst_len),
		unicast:       reply.Type == unix.RTN_UNICAST,
		localDelivery: reply.Type == unix.RTN_LOCAL || reply.Type == unix.RTN_BROADCAST || reply.Type == unix.RTN_ANYCAST,
	}
	for _, attr := range attrs {
		switch attr.Attr.Type &^ (unix.NLA_F_NESTED | unix.NLA_F_NET_BYTEORDER) {
		case unix.RTA_TABLE:
			if len(attr.Value) == 4 {
				route.table = nl.NativeEndian().Uint32(attr.Value)
			}
		case unix.RTA_PRIORITY:
			if len(attr.Value) == 4 {
				route.metric = nl.NativeEndian().Uint32(attr.Value)
			}
		case unix.RTA_OIF:
			if len(attr.Value) == 4 {
				route.index = int(nl.NativeEndian().Uint32(attr.Value))
			}
		case unix.RTA_METRICS:
			metrics, _ := nl.ParseRouteAttr(attr.Value)
			for _, metric := range metrics {
				if metric.Attr.Type == unix.RTAX_MTU && len(metric.Value) == 4 {
					route.mtu = int(nl.NativeEndian().Uint32(metric.Value))
				}
			}
		}
	}
	// A matched multipath entry can describe its devices only in the
	// nexthops. Its table and prefix are still valid for rule suppression.
	if route.index == 0 && (flags&unix.RTM_F_FIB_MATCH == 0 || !route.unicast) {
		return socketRoute{}, errors.New("route has no outgoing interface")
	}
	return route, nil
}

// A live update keeps learned endpoints when a saved address cannot be used.
// ProposedEndpoints records each failure on its peer for the subsequent apply.
func (m *Manager) checkLiveEndpoints(ctx context.Context, name string, s tunnelConfig) error {
	checkPools := len(s.addresses) > 0 && slices.ContainsFunc(s.peers, func(p vpn.Peer) bool { return p.Endpoint != nil })
	if !checkPools && s.automaticPadding() == 0 {
		return nil
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		return err
	}
	if s.automaticPadding() > 0 {
		control.ResolveEndpoints(ctx, s.peers)
	}
	device, err := m.readDeviceStats(ctx, name)
	if err != nil {
		return err
	}
	paths := routeEndpoints{listenPort: int(s.Device.ListenPort), firewallMark: device.FirewallMark, userspace: m.generation(name).runtime.daemon != nil}
	peerCount := len(s.peers)
	if s.peers == nil {
		// A device-only save keeps every peer.
		paths.endpoints = device.Endpoints()
		peerCount = len(device.Peers)
	} else {
		paths.endpoints, _ = control.ProposedEndpoints(ctx, s.peers, device.Peers, func(ep netip.AddrPort) error {
			return paths.checkPoolEndpoint(m.generation(name).link.index, s.addresses, ep)
		})
	}
	return s.checkPadding(name, paths, peerCount, m.generation(name).base.autoMTU)
}
