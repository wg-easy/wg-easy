package network

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"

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
	// Linux UDP sendmsg also ignores the scope ID for a global destination.
	if zone != "" && (strings.TrimLeft(zone, "0") == "" || paths.userspace && !iputil.RequiresIPv6Scope(addr)) {
		return addr.WithZone("")
	}
	return addr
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
	if route.index == 0 {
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
	device, err := m.deviceStats(name)
	if err != nil {
		return err
	}
	paths := routeEndpoints{listenPort: int(s.Device.ListenPort), firewallMark: device.FirewallMark, userspace: m.tunnels[name].daemon != nil}
	peerCount := len(s.peers)
	if s.peers == nil {
		// A device-only save keeps every peer.
		paths.endpoints = device.Endpoints()
		peerCount = len(device.Peers)
	} else {
		paths.endpoints, _ = control.ProposedEndpoints(ctx, s.peers, device.Peers, func(ep netip.AddrPort) error {
			return paths.checkPoolEndpoint(m.active[name].index, s.addresses, ep)
		})
	}
	return s.checkPadding(name, paths, peerCount, m.configured[name].autoMTU)
}

// A replacement link starts without learned endpoints. Resolve and check the
// saved addresses before teardown, using the proposed socket mark and port.
func (m *Manager) checkRestartEndpoints(r *state.HookRecord, s tunnelConfig, paths routeEndpoints) error {
	name := r.Name
	ctx, cancel := m.operationContext(m.lifetime(name))
	defer cancel()
	control, err := m.WireGuardControl(name)
	if err != nil {
		return err
	}
	endpoints, err := control.ProposedEndpoints(ctx, s.peers, nil, nil)
	if err != nil {
		return err
	}
	paths.endpoints = endpoints
	hasHooks := s.hasRestartHooks(r)
	if err := s.checkReplacementPools(r, paths, m.active[name].hookRoutes); err != nil {
		return err
	}
	padding := s.automaticPadding()
	if padding == 0 {
		return nil
	}
	inputs := paths.mtuInputs(len(s.peers), padding)
	inputs.departingIndex = r.Index
	if hasHooks {
		if s.Hooks.PreUp != "" && s.Hooks.PreUp != "true" && s.Hooks.PreUp != ":" && (s.preUpFile() != m.configured[name].preUpFile || r.Env.Table != s.RoutingTable || r.Env.MTU != s.MTU || r.Env.DisableIPv6 != s.DisableIPv6) {
			return fmt.Errorf("%w: cannot predict the endpoint path of a changed PreUp hook with S4 padding. Set an explicit MTU before restarting with this hook", ErrAutomaticMTU)
		}
		if s.Hooks.PostUp != "" && s.Hooks.PostUp != m.configured[name].postUp {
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
		if _, err := after.detect(name, s.DisableIPv6); err != nil {
			return err
		}
	}
	_, err = inputs.detect(name, s.DisableIPv6)
	return err
}

func (s tunnelConfig) checkReplacementPools(r *state.HookRecord, paths routeEndpoints, history hookRouteChanges) error {
	hooks := s.hasRestartHooks(r)
	if !hooks {
		history = hookRouteChanges{}
	}
	return checkPoolRoutes(r.Index, s.addresses, paths.beforeRestart(hooks), hooks, history)
}

func (s tunnelConfig) hasRestartHooks(r *state.HookRecord) bool {
	return r.HasDownHooks() || s.Hooks.PreUp != "" || s.Hooks.PostUp != ""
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
