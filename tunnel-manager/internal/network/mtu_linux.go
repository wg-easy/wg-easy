//go:build !simhost

package network

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/netlinkctx"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"golang.org/x/sys/unix"
)

func (s tunnelConfig) checkInitialMTU(ctx context.Context, name string, inputs *mtuInputs) error {
	if inputs.markMayChange {
		unknown := inputs.unknownEndpoint || len(inputs.endpoints) == 0
		ipv4, ipv6 := unknown, unknown
		for _, endpoint := range inputs.endpoints {
			ipv4 = ipv4 || endpoint.Addr().Is4()
			ipv6 = ipv6 || endpoint.Addr().Is6()
		}
		marks, err := policy.SocketMarks(ctx, ipv4, ipv6)
		if err != nil {
			return fmt.Errorf("read socket marks for MTU detection: %w", err)
		}
		if marks != nil {
			// Each candidate goes through the same endpoint lookup and fallback
			// as the replacement socket, including its UDP port and scope.
			for _, mark := range marks {
				candidate := *inputs
				candidate.markMayChange = false
				candidate.firewallMark = int(mark)
				if err := s.checkInitialMTU(ctx, name, &candidate); err != nil {
					return err
				}
			}
			return nil
		}
	}
	if err := s.projectMTURoutes(ctx, inputs); err != nil {
		return err
	}
	_, err := inputs.detect(ctx, name, s.DisableIPv6)
	if !errors.Is(err, ErrAutomaticMTU) {
		return err
	}
	// The connected routes have already been projected. A new local or
	// broadcast address may still change this lookup.
	if s.Hooks.PostUp != "" {
		poolPaths := inputs.routeEndpoints
		poolPaths.replacementRoutes = nil
		for _, pool := range s.addresses {
			local, err := poolLocalRoutes(pool, inputs.endpoints, false, false)
			if err != nil {
				return err
			}
			for _, ep := range inputs.endpoints {
				addr := ep.Addr().WithZone("")
				if inputs.projectedTunnel[ep] || !local[netip.PrefixFrom(addr, addr.BitLen())] {
					continue
				}
				poolPaths.endpoints = []netip.AddrPort{ep}
				if err := checkCoveredPool(ctx, inputs.departingIndex, pool, poolPaths, false, hookRouteChanges{}); err != nil {
					if !errors.Is(err, ErrRouteConflict) {
						return err
					}
					inputs.projectedTunnel[ep] = false
				}
			}
		}
	}
	count := len(inputs.endpoints)
	inputs.endpoints = slices.DeleteFunc(slices.Clone(inputs.endpoints), func(ep netip.AddrPort) bool {
		captured, possible := inputs.projectedTunnel[ep]
		return possible && !captured
	})
	if len(inputs.endpoints) == count {
		return err
	}
	if len(inputs.endpoints) == 0 && !inputs.unknownEndpoint {
		return nil
	}
	_, err = inputs.detect(ctx, name, s.DisableIPv6)
	return err
}

func (s tunnelConfig) projectMTURoutes(ctx context.Context, inputs *mtuInputs) error {
	routes := inputs.replacementRoutes
	inputs.projectedTunnel = make(map[netip.AddrPort]bool)
	if len(inputs.endpoints) == 0 {
		return nil
	}
	for table, wanted := range routes.entries {
		if table.id == mainTable {
			// Startup already defers a main-table site that captures its peer.
			if routes.table.automatic || !wanted[table.defaultPrefix()] {
				continue
			}
			wanted = map[netip.Prefix]bool{table.defaultPrefix(): true}
		}
		if err := table.visitNumericEndpoints(ctx, inputs.departingIndex, inputs.routeEndpoints, wanted, table.metric(), func(ep netip.AddrPort, _ netip.Prefix, certain bool) error {
			// Address assignment can also introduce a higher-priority local route.
			inPool := slices.ContainsFunc(s.addresses, func(pool netip.Prefix) bool { return pool.Contains(ep.Addr().WithZone("")) })
			inputs.projectedTunnel[ep] = certain && !inPool
			return nil
		}); err != nil {
			return err
		}
	}
	if s.Hooks.PostUp == "" {
		return nil
	}
	for _, gateway := range s.addresses {
		pool := gateway.Masked()
		if pool.Addr().Is4() && (pool.IsSingleIP() || pool.Addr().IsUnspecified()) ||
			!slices.ContainsFunc(inputs.endpoints, func(ep netip.AddrPort) bool { return pool.Contains(ep.Addr().WithZone("")) }) {
			continue
		}
		local, err := poolLocalRoutes(gateway, inputs.endpoints, false, false)
		if err != nil {
			return err
		}
		table := routeTable{mainTable, pool.Addr().Is6()}
		if err := table.visitNumericEndpoints(ctx, inputs.departingIndex, inputs.routeEndpoints, map[netip.Prefix]bool{pool: true}, table.connectedMetric(), func(ep netip.AddrPort, _ netip.Prefix, certain bool) error {
			addr := ep.Addr().WithZone("")
			if !local[netip.PrefixFrom(addr, addr.BitLen())] {
				inputs.projectedTunnel[ep] = certain && !inputs.poolsMayDefer
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// Reserve the outer IP, UDP and WireGuard headers on each path before choosing
// the smallest usable inner MTU. An unknown endpoint may later use IPv6.
func (inputs mtuInputs) detect(ctx context.Context, name string, disableIPv6 bool) (int, error) {
	links, err := netlinkctx.LinkList(ctx)
	if err != nil {
		return 0, err
	}
	underlays := make(map[int]*netlink.LinkAttrs, len(links))
	vrfs := make(map[int]uint32)
	for _, link := range links {
		if vrf, ok := link.(*netlink.Vrf); ok {
			vrfs[vrf.Index] = vrf.Table
		}
		if link.Attrs().Name == name {
			continue
		}
		underlays[link.Attrs().Index] = link.Attrs()
	}

	var best mtuLimit
	unknown := inputs.unknownEndpoint || len(inputs.endpoints) == 0
	uncertainPaths := inputs.routesMayDisappear || inputs.markMayChange
	fallback := make(map[int][]mtuEndpoint)
	masked := make(map[int][]mtuEndpoint)
	for _, endpoint := range inputs.endpoints {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		family, headers := unix.AF_INET6, ipv6Overhead
		if endpoint.Addr().Is4() {
			family, headers = unix.AF_INET, ipv4Overhead
		}
		var route socketRoute
		if !inputs.projectedTunnel[endpoint] {
			route = inputs.lookup(ctx, endpoint, 0)
		}
		if inputs.departingIndex != 0 && route.localDelivery {
			// A UDP lookup can return lo even when the departing interface
			// owns the local address. Keep the delivery MTU for other owners.
			owner, err := inputs.lookupRoute(ctx, endpoint, unix.RTM_F_FIB_MATCH)
			if err != nil {
				return 0, fmt.Errorf("check local route owner for %s: %w", endpoint, err)
			}
			if owner.index == inputs.departingIndex {
				route = owner
			}
		}
		path := pathMTU(underlays[route.index], route.mtu)
		if path != 0 {
			best.consider(path, headers)
		}
		if path == 0 || uncertainPaths {
			ep := fallbackEndpoint(ctx, inputs.socketAddress(endpoint.Addr()), vrfs, underlays)
			ep.port = endpoint.Port()
			ep.fallbackOnly = inputs.projectedTunnel[endpoint]
			if inputs.departingIndex != 0 && route.index == inputs.departingIndex {
				masked[family] = append(masked[family], ep)
			} else {
				fallback[family] = append(fallback[family], ep)
			}
		}
	}
	var defaultPaths [2]int
	for i, family := range []int{unix.AF_INET, unix.AF_INET6} {
		ipv6 := family == unix.AF_INET6
		endpoints := fallback[family]
		known := len(endpoints) > 0
		if !known && !unknown && len(masked[family]) == 0 {
			continue
		}
		mark := new(uint32(inputs.firewallMark))
		if inputs.markMayChange {
			mark = nil
		}
		tables, err := policy.LookupPrefixes(ctx, ipv6, slices.Collect(maps.Values(vrfs)), mark, uint16(inputs.listenPort))
		if ipv6 && !known && len(masked[family]) == 0 && errors.Is(err, unix.EAFNOSUPPORT) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("read routing policy for MTU detection: %w", err)
		}
		headers := ipv4Overhead
		if ipv6 {
			headers = ipv6Overhead
		}
		routes, err := readMTURoutes(ctx, underlays, vrfs, family, tables, inputs.departingIndex, len(masked[family]) != 0 || known && uncertainPaths)
		if err != nil {
			return 0, err
		}
		// Deleting the tunnel can expose a less-specific uplink route in
		// any eligible table. Verify a surviving path for each masked peer.
		var rules policy.SocketRules
		if len(masked[family]) != 0 && !uncertainPaths {
			rules, err = inputs.departingGateway.SocketRules(ctx, ipv6)
			if err != nil {
				return 0, fmt.Errorf("read replacement routing policy for MTU detection: %w", err)
			}
		}
		for _, ep := range masked[family] {
			limit, fallback, err := routes.afterRemoval(ctx, tables, rules, ep, &inputs)
			if err != nil {
				return 0, err
			}
			if limit > 0 {
				best.consider(limit, headers)
			}
			if !fallback {
				continue
			}
			limit, err = routes.smallest(ctx, tables, []mtuEndpoint{ep}, true)
			if err != nil {
				return 0, err
			}
			if limit == 0 && inputs.transportPadding == 0 {
				// No usable family default remains after deletion.
				limit = 1500
			}
			if limit == 0 {
				return 0, fmt.Errorf("%w: no surviving path to %s. Set an explicit MTU before restarting", ErrAutomaticMTU, ep.addr)
			}
			best.consider(limit, headers)
		}
		if !known && !unknown {
			continue
		}
		defaultEndpoints := endpoints
		if unknown {
			// A roaming peer can use any default, including one outside
			// the scope of all configured endpoints.
			defaultEndpoints = nil
		}
		path, err := routes.smallest(ctx, tables, defaultEndpoints, true)
		if err != nil {
			return 0, err
		}
		defaultPaths[i] = path
		if known {
			path = cmp.Or(path, 1500)
			if uncertainPaths {
				// Without a surviving default the replacement starts at 1500.
				path = min(path, 1500)
				alternate, err := routes.smallest(ctx, tables, endpoints, false)
				if err != nil {
					return 0, err
				}
				if alternate > 0 {
					path = min(path, alternate)
				}
			}
			best.consider(path, headers)
		}
	}
	if unknown {
		v4, v6 := defaultPaths[0], defaultPaths[1]
		if v4 == 0 || v6 == 0 {
			// A roaming peer may use either outer header on the only measured path.
			v4, v6 = cmp.Or(v4, v6, 1500), cmp.Or(v6, v4, 1500)
		}
		if uncertainPaths {
			v4, v6 = min(v4, 1500), min(v6, 1500)
		}
		best.consider(v4, ipv4Overhead)
		best.consider(v6, ipv6Overhead)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return best.usable(disableIPv6, inputs.transportPadding)
}

type mtuEndpoint struct {
	fallbackOnly bool // A proposed route captures this socket before MTU selection.
	port         uint16
	addr         netip.Addr
	index        int
	vrf          uint32
}

func fallbackEndpoint(ctx context.Context, addr netip.Addr, vrfs map[int]uint32, links map[int]*netlink.LinkAttrs) mtuEndpoint {
	scope, err := endpointZoneIndex(ctx, addr.Zone())
	if err != nil {
		return mtuEndpoint{} // The selected device is unavailable.
	}
	var masterTable uint32
	if link := links[int(scope)]; link != nil {
		masterTable = vrfs[link.MasterIndex]
	}
	index, vrf := deviceScope(addr, int(scope), vrfs[int(scope)], masterTable)
	return mtuEndpoint{addr: addr.WithZone(""), index: index, vrf: vrf}
}

func pathMTU(link *netlink.LinkAttrs, routeMTU int) int {
	if link == nil {
		return 0
	}
	if routeMTU > 0 {
		return min(link.MTU, routeMTU)
	}
	return link.MTU
}

type mtuPath struct {
	route mtuRoute
	index int
	mtu   int
}

type mtuPaths []mtuPath

func (paths mtuPaths) smallest(ctx context.Context, tables policy.PrefixLookups, endpoints []mtuEndpoint, defaults bool) (int, error) {
	var smallest int
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		r := path.route
		if r.tos != 0 || path.mtu == 0 || (r.prefix.Bits() == 0) != defaults || smallest != 0 && path.mtu >= smallest {
			continue
		}
		if r.matchesEndpoint(endpoints, path.index, func(ep mtuEndpoint) bool {
			return (defaults || !ep.fallbackOnly) && tables.Match(r.table, uint8(r.prefix.Bits()), netip.AddrPortFrom(ep.addr, ep.port), ep.vrf)
		}) {
			smallest = path.mtu
		}
	}
	return smallest, ctx.Err()
}

// A destination match prefers the longest prefix, then (for IPv6) the
// longest source prefix, then the lowest metric. Equal-cost paths can all win.
func (r mtuRoute) compare(other mtuRoute) int {
	return cmp.Or(
		cmp.Compare(other.prefix.Bits(), r.prefix.Bits()),
		cmp.Compare(other.source.Bits(), r.source.Bits()),
		cmp.Compare(r.metric, other.metric),
	)
}

func (paths mtuPaths) afterRemoval(ctx context.Context, tables policy.PrefixLookups, rules policy.SocketRules, ep mtuEndpoint, inputs *mtuInputs) (limit int, fallback bool, err error) {
	socket := netip.AddrPortFrom(ep.addr, ep.port)
	matching := make(map[uint32]mtuPaths)
	preferred := make(map[uint32]mtuRoute)
	initial := make(map[uint32]mtuPath)
	mayChange := inputs.routesMayDisappear || inputs.markMayChange
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		r := path.route
		if r.tos != 0 || !r.prefix.Contains(ep.addr) || path.index != 0 && ep.index != 0 && ep.index != path.index ||
			!tables.Match(r.table, uint8(r.prefix.Bits()), socket, ep.vrf) {
			continue
		}
		if mayChange {
			// A down hook may withdraw the preferred route or change the rules.
			if r.terminal {
				fallback = true
			} else if path.mtu > 0 && (limit == 0 || path.mtu < limit) {
				limit = path.mtu
			}
			continue
		}
		matching[r.table] = append(matching[r.table], path)
		// The first packet has no source yet. Only an unconditional
		// winner can also rule out less specific paths for replies.
		if best, ok := initial[r.table]; matchesInitialSource(r.source) && (!ok || r.compare(best.route) < 0) {
			initial[r.table] = path
		}
		if best, ok := preferred[r.table]; !r.source.IsValid() && (!ok || r.compare(best) < 0) {
			preferred[r.table] = r
		}
	}
	if mayChange {
		return limit, fallback || limit == 0, ctx.Err()
	}
	mark, port := uint32(inputs.firewallMark), uint16(inputs.listenPort)
	if inputs.transportPadding != 0 {
		// Check reachability independently. A later source-specific route
		// cannot rescue an initial lookup that fails or hits a terminal rule.
		var reachable bool
		rules.VisitLookups(socket, mark, port, ep.vrf, func(table, shortest uint32) bool {
			if table == 0 || ctx.Err() != nil {
				return true
			}
			path, ok := initial[table]
			if !ok || uint32(path.route.prefix.Bits()) < shortest {
				return false
			}
			reachable = reachable || path.mtu > 0
			return path.route.terminal || path.mtu > 0 // A throw continues.
		})
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		if !reachable {
			return 0, false, fmt.Errorf("%w: no surviving path to %s. Set an explicit MTU before restarting", ErrAutomaticMTU, socket)
		}
	}
	// Bound both the first packet and replies with a selected source.
	rules.VisitLookups(socket, mark, port, ep.vrf, func(table, shortest uint32) bool {
		if table == 0 {
			fallback = true // The routing policy rejects this lookup.
			return true
		}
		best, found := preferred[table]
		certain := found && uint32(best.prefix.Bits()) >= shortest
		for _, path := range matching[table] {
			if ctx.Err() != nil {
				return true
			}
			r := path.route
			if uint32(r.prefix.Bits()) < shortest || found && r.compare(best) > 0 {
				continue
			}
			if r.terminal {
				fallback = true
			} else if path.mtu == 0 {
				certain = false // A throw route continues at the next rule.
			} else if limit == 0 || path.mtu < limit {
				limit = path.mtu
			}
		}
		return certain
	})
	return limit, fallback || limit == 0, ctx.Err()
}

type mtuSource struct {
	addr netip.Addr
	vrf  uint32
}

func sourceMatches(sources []mtuSource, prefix netip.Prefix, link *netlink.LinkAttrs, vrfs map[int]uint32) bool {
	if matchesInitialSource(prefix) {
		return true
	}
	// Linux selects addresses in the egress L3 domain. Terminal and
	// throw routes have no egress device to narrow down that domain.
	return slices.ContainsFunc(sources, func(src mtuSource) bool {
		return (link == nil || src.vrf == cmp.Or(vrfs[link.Index], vrfs[link.MasterIndex])) && prefix.Contains(src.addr)
	})
}

// Collect usable addresses on surviving links for lookups after source
// selection. For point-to-point links IFA_ADDRESS names the peer.
func readMTUSources(ctx context.Context, links map[int]*netlink.LinkAttrs, vrfs map[int]uint32, family int) ([]mtuSource, error) {
	req := nl.NewNetlinkRequest(unix.RTM_GETADDR, unix.NLM_F_DUMP)
	req.AddData(nl.NewIfAddrmsg(family))
	messages, err := netlinkctx.Execute(ctx, req, unix.NETLINK_ROUTE, unix.RTM_NEWADDR)
	if err != nil {
		return nil, err
	}
	sources := make([]mtuSource, 0, len(messages))
	for _, data := range messages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(data) < unix.SizeofIfAddrmsg {
			return nil, io.ErrUnexpectedEOF
		}
		msg := nl.DeserializeIfAddrmsg(data)
		if int(msg.Family) != family || links[int(msg.Index)] == nil {
			continue
		}
		attrs, err := nl.ParseRouteAttr(data[msg.Len():])
		if err != nil {
			return nil, err
		}
		flags := uint32(msg.Flags)
		var local, address []byte
		for _, attr := range attrs {
			switch attr.Attr.Type {
			case unix.IFA_LOCAL:
				local = attr.Value
			case unix.IFA_ADDRESS:
				address = attr.Value
			case unix.IFA_FLAGS:
				if len(attr.Value) != 4 {
					return nil, io.ErrUnexpectedEOF
				}
				flags = nl.NativeEndian().Uint32(attr.Value)
			}
		}
		if local == nil {
			local = address
		}
		if addr, ok := netip.AddrFromSlice(local); ok && flags&(unix.IFA_F_TENTATIVE|unix.IFA_F_DADFAILED) == 0 {
			link := links[int(msg.Index)]
			domain := cmp.Or(vrfs[link.Index], vrfs[link.MasterIndex])
			sources = append(sources, mtuSource{addr.Unmap(), domain})
		}
	}
	return sources, nil
}

// Read each family's eligible uplink paths once for all masked and roaming peers.
func readMTURoutes(ctx context.Context, links map[int]*netlink.LinkAttrs, vrfs map[int]uint32, family int, tables policy.PrefixLookups, departing int, includeSpecific bool) (mtuPaths, error) {
	req := nl.NewNetlinkRequest(unix.RTM_GETROUTE, unix.NLM_F_DUMP)
	req.AddData(&nl.RtMsg{RtMsg: unix.RtMsg{Family: uint8(family)}})
	messages, err := netlinkctx.Execute(ctx, req, unix.NETLINK_ROUTE, unix.RTM_NEWROUTE)
	if err != nil {
		return nil, fmt.Errorf("list routes for MTU detection: %w", err)
	}
	var paths mtuPaths
	var objects map[uint32][]routeHop
	var sources []mtuSource
	for _, data := range messages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(data) < unix.SizeofRtMsg {
			return nil, io.ErrUnexpectedEOF
		}
		msg := nl.DeserializeRtMsg(data)
		terminal := msg.Type == unix.RTN_BLACKHOLE || msg.Type == unix.RTN_UNREACHABLE || msg.Type == unix.RTN_PROHIBIT
		if int(msg.Family) != family || msg.Flags&unix.RTM_F_CLONED != 0 || msg.Dst_len != 0 && !includeSpecific ||
			msg.Type != unix.RTN_UNICAST && !(includeSpecific && (msg.Type == unix.RTN_THROW || terminal)) {
			continue
		}
		route, err := parseMTURoute(data, msg)
		if err != nil {
			return nil, err
		}
		if !tables.Match(route.table, msg.Dst_len, netip.AddrPort{}, 0) {
			continue
		}
		// Removing one device flushes an inline IPv4 multipath route in full.
		// Nexthop objects and IPv6 routes can retain their other paths.
		if removedWithLink(route.hops, departing, family == unix.AF_INET && route.nhID == 0) {
			continue
		}
		if !matchesInitialSource(route.source) && sources == nil {
			sources, err = readMTUSources(ctx, links, vrfs, family)
			if err != nil {
				return nil, err
			}
		}
		if msg.Type != unix.RTN_UNICAST {
			if !sourceMatches(sources, route.source, nil, vrfs) {
				continue
			}
			route.terminal = terminal
			paths = append(paths, mtuPath{route: route})
			continue
		}
		if route.nhID != 0 && len(route.hops) == 0 {
			if objects == nil {
				objects, err = readNexthops(ctx)
				if err != nil {
					return nil, fmt.Errorf("read nexthops for MTU detection: %w", err)
				}
			}
			hops, ok := objects[route.nhID]
			if !ok {
				return nil, fmt.Errorf("route references missing nexthop %d during MTU detection", route.nhID)
			}
			route.hops = hops
		}
		for _, hop := range route.hops {
			link := links[hop.index]
			path := pathMTU(link, route.mtu)
			if path == 0 || !sourceMatches(sources, route.source, link, vrfs) {
				continue
			}
			usable, err := usableRouteHop(family, link.Name, hop.flags|msg.Flags)
			if err != nil {
				return nil, err
			}
			if usable {
				paths = append(paths, mtuPath{route, hop.index, path})
			}
		}
	}
	return paths, nil
}

type mtuRoute struct {
	terminal            bool
	tos                 uint8
	table, nhID, metric uint32
	mtu                 int
	prefix, source      netip.Prefix
	hops                []routeHop
}

func parseMTURoute(data []byte, msg *nl.RtMsg) (mtuRoute, error) {
	route := mtuRoute{table: uint32(msg.Table), tos: msg.Tos}
	if msg.Dst_len == 0 {
		route.prefix = (routeTable{ipv6: msg.Family == unix.AF_INET6}).defaultPrefix()
	}
	attrs, err := nl.ParseRouteAttr(data[msg.Len():])
	if err != nil {
		return route, err
	}
	for _, attr := range attrs {
		v := attr.Value
		switch attr.Attr.Type {
		case unix.RTA_TABLE, unix.RTA_OIF, unix.RTA_PRIORITY, rtaNextHopID:
			if len(v) != 4 {
				return route, io.ErrUnexpectedEOF
			}
			n := nl.NativeEndian().Uint32(v)
			switch attr.Attr.Type {
			case unix.RTA_TABLE:
				route.table = n
			case unix.RTA_PRIORITY:
				route.metric = n
			case rtaNextHopID:
				route.nhID = n
			case unix.RTA_OIF:
				route.hops = append(route.hops, routeHop{index: int(n)})
			}
		case unix.RTA_SRC:
			addr, ok := netip.AddrFromSlice(v)
			route.source = netip.PrefixFrom(addr, int(msg.Src_len))
			if !ok || !route.source.IsValid() {
				return route, errors.New("invalid MTU route source")
			}
		case unix.RTA_DST:
			addr, ok := netip.AddrFromSlice(v)
			if !ok {
				return route, errors.New("invalid MTU route destination")
			}
			route.prefix = netip.PrefixFrom(addr, int(msg.Dst_len))
		case unix.RTA_MULTIPATH:
			if err := walkMultipath(v, func(h routeHop) { route.hops = append(route.hops, h) }); err != nil {
				return route, err
			}
		case unix.RTA_METRICS:
			metrics, err := nl.ParseRouteAttr(v)
			if err != nil {
				return route, err
			}
			for _, metric := range metrics {
				if metric.Attr.Type == unix.RTAX_MTU {
					if len(metric.Value) != 4 {
						return route, io.ErrUnexpectedEOF
					}
					route.mtu = int(nl.NativeEndian().Uint32(metric.Value))
				}
			}
		}
	}
	return route, nil
}

func (route mtuRoute) matchesEndpoint(endpoints []mtuEndpoint, index int, eligible func(mtuEndpoint) bool) bool {
	return len(endpoints) == 0 || slices.ContainsFunc(endpoints, func(ep mtuEndpoint) bool {
		return route.prefix.Contains(ep.addr) && (ep.index == 0 || ep.index == index) && eligible(ep)
	})
}

func usableRouteHop(family int, device string, flags uint32) (bool, error) {
	if flags&unix.RTNH_F_DEAD != 0 {
		return false, nil
	}
	if flags&unix.RTNH_F_LINKDOWN == 0 {
		return true, nil
	}
	// IPv4 combines the all and per-device settings. IPv6 tests the device.
	protocol, devices := "ipv6", []string{device}
	if family == unix.AF_INET {
		protocol, devices = "ipv4", []string{"all", device}
	}
	for _, name := range devices {
		value, err := os.ReadFile(filepath.Join("/proc/sys/net", protocol, "conf", name, "ignore_routes_with_linkdown"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(string(value)) == "1" {
			return false, nil
		}
	}
	return true, nil
}
