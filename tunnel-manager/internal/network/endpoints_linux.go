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
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"golang.org/x/sys/unix"
)

type socketRoute struct {
	index, mtu             int
	table, metric          uint32
	prefixBits             int
	unicast, localDelivery bool
}

func (paths routeEndpoints) socketAddress(addr netip.Addr) netip.Addr {
	zone := addr.Zone()
	// A numeric scope ID of zero leaves the egress interface unspecified.
	// Linux UDP ignores a destination zone on a global address.
	if zone != "" && (strings.TrimLeft(zone, "0") == "" || paths.userspace && !iputil.RequiresIPv6Scope(addr)) {
		return addr.WithZone("")
	}
	return addr
}

// Stock userspace senders omit the destination zone. Replies may still use
// the incoming interface via IPV6_PKTINFO, which the control dump omits.
// Check both paths for a scoped link-local peer.
func (paths routeEndpoints) socketEndpoints(endpoints []netip.AddrPort) []netip.AddrPort {
	if !paths.userspace {
		return endpoints
	}
	result := slices.Clip(endpoints)
	for _, ep := range endpoints {
		if addr := paths.socketAddress(ep.Addr()); addr.Zone() != "" {
			result = append(result, netip.AddrPortFrom(addr.WithZone(""), ep.Port()))
		}
	}
	return result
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

// A replacement link starts without learned endpoints. Resolve and check the
// saved addresses before teardown, using the proposed socket mark and port.
func (m *Manager) checkRestartEndpoints(r *state.HookRecord, s tunnelConfig, paths routeEndpoints) error {
	name := r.Name
	ctx, cancel := m.operationContext(m.lifetime(name))
	defer cancel()
	control := vpn.Control{Kind: s.driver.kind, Userspace: paths.userspace}
	endpoints, err := control.ProposedEndpoints(ctx, s.peers, nil, nil)
	if err != nil {
		return err
	}
	paths.endpoints = endpoints
	if err := s.checkReplacementPools(r, paths, m.generation(name).link.hookRoutes); err != nil {
		return err
	}
	return m.checkRestartMTU(r, s, paths)
}

func (m *Manager) checkRestartMTU(r *state.HookRecord, s tunnelConfig, paths routeEndpoints) error {
	padding := s.transportPadding()
	if s.MTU != 0 || padding == 0 && (!s.DisableIPv6 || r.HasDownHooks() || s.Hooks.PreUp != "") {
		// An unpadded dual-stack device clamps to 1280. Down hooks and
		// PreUp can still repair the IPv4 path before MTU selection.
		return nil
	}
	name := r.Name
	inputs := paths.mtuInputs(len(s.peers), padding)
	inputs.departingIndex = r.Index
	inputs.poolsMayDefer = len(paths.replacementRoutes.passive) != 0
	if padding != 0 && s.hasRestartHooks(r) {
		if s.Hooks.PreUp != "" && s.Hooks.PreUp != "true" && s.Hooks.PreUp != ":" && (s.preUpFile() != m.generation(name).base.preUpFile || r.Env.Table != s.RoutingTable || r.Env.MTU != s.MTU || r.Env.DisableIPv6 != s.DisableIPv6) {
			return fmt.Errorf("%w: cannot predict the endpoint path of a changed PreUp hook with S4 padding. Set an explicit MTU before restarting with this hook", ErrAutomaticMTU)
		}
		if s.Hooks.PostUp != "" && s.Hooks.PostUp != m.generation(name).base.postUp {
			return fmt.Errorf("%w: cannot predict the endpoint path of a changed PostUp hook with S4 padding. Set an explicit MTU before restarting with this hook", ErrAutomaticMTU)
		}
		// Down hooks can withdraw host routes. Up hooks can choose a mark,
		// and teardown can change which automatic mark is available.
		after := *inputs
		after.routesMayDisappear = r.HasDownHooks()
		if after.routesMayDisappear {
			after.firewallMark = 0
			if s.Hooks.PostUp != "" {
				after.listenPort = 0
			}
		}
		after.markMayChange = s.Hooks.PreUp != "" || s.Hooks.PostUp != "" || paths.firewallMark != 0
		if err := s.checkInitialMTU(name, &after); err != nil {
			return err
		}
	}
	return s.checkInitialMTU(name, inputs)
}

func (s tunnelConfig) checkReplacementPools(r *state.HookRecord, paths routeEndpoints, history hookRouteChanges) error {
	hooks := s.hasRestartHooks(r)
	if !hooks {
		history = hookRouteChanges{}
	}
	return checkPoolRoutes(r.Index, s.addresses, paths.beforeRestart(hooks), hooks, history)
}

func (paths routeEndpoints) beforeRestart(hasHooks bool) routeEndpoints {
	if hasHooks {
		// Hooks can remove policy rules or change the socket mark. Only an
		// independent uplink route can protect an endpoint across teardown.
		paths.listenPort = 0
		paths.firewallMark = 0
	}
	return paths
}
