package network

import (
	"cmp"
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
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"golang.org/x/sys/unix"
)

// MTU detection needs every distinct path and a fallback for peers whose
// endpoint is still unknown. Count missing endpoints before deduplicating.
type mtuInputs struct {
	routeEndpoints
	hookOverride       bool
	unknownEndpoint    bool
	markMayChange      bool
	routesMayDisappear bool
	departingIndex     int
	transportPadding   int
}

func (paths routeEndpoints) mtuInputs(peerCount, padding int) *mtuInputs {
	unknown := len(paths.endpoints) < peerCount
	paths.endpoints = slices.Clone(paths.endpoints)
	slices.SortFunc(paths.endpoints, netip.AddrPort.Compare)
	paths.endpoints = slices.Compact(paths.endpoints)
	return &mtuInputs{routeEndpoints: paths, unknownEndpoint: unknown, transportPadding: padding}
}

func (inputs *mtuInputs) samePaths(previous *mtuInputs) bool {
	return previous != nil && inputs.listenPort == previous.listenPort && inputs.firewallMark == previous.firewallMark &&
		inputs.transportPadding == previous.transportPadding && inputs.unknownEndpoint == previous.unknownEndpoint &&
		slices.Equal(inputs.endpoints, previous.endpoints)
}

func (s tunnelConfig) checkPadding(name string, paths routeEndpoints, peerCount int, previous *mtuInputs) error {
	padding := s.automaticPadding()
	if padding == 0 {
		return nil
	}
	inputs := paths.mtuInputs(peerCount, padding)
	if inputs.samePaths(previous) {
		return nil
	}
	_, err := inputs.detect(name, s.DisableIPv6)
	return err
}

func (m *Manager) liveMTUInputs(name string) (*mtuInputs, error) {
	device, err := m.deviceStats(name)
	if err != nil {
		return nil, err
	}
	return m.deviceEndpoints(name, device).mtuInputs(len(device.Peers), device.TransportPadding), nil
}

func (m *Manager) configureMTU(name string, mtu int, disableIPv6 bool, previous *mtuInputs) (*mtuInputs, error) {
	if mtu != 0 {
		return nil, m.SetMTU(name, mtu)
	}
	inputs, err := m.liveMTUInputs(name)
	if err != nil {
		return nil, err
	}
	return m.applyAutomaticMTU(name, disableIPv6, inputs, previous)
}

// A failed MTU write can follow successful changes to both the device and
// its peers. Check the serving MTU against the endpoints the device kept.
func (m *Manager) restoreServingMTU(name string, s tunnelConfig, previous vpn.AmneziaSettings) error {
	d, err := vpn.OpenDevice(m, name)
	if err != nil {
		return err
	}
	defer d.Release()
	if d.S4 != *previous.S4 {
		var settings vpn.AmneziaSettings
		if s.Device.Amnezia != nil {
			settings = *s.Device.Amnezia
		}
		if err := d.RestorePadding(settings, previous); err != nil {
			return err
		}
	}
	inputs, err := m.liveMTUInputs(name)
	if err != nil {
		return err
	}
	limit, err := inputs.detect(name, s.DisableIPv6)
	if err != nil {
		return err
	}
	link, err := m.activeLink(name)
	if err == nil && link.MTU > limit {
		return m.SetMTU(name, limit)
	}
	return err
}

func (m *Manager) applyAutomaticMTU(name string, disableIPv6 bool, inputs, previous *mtuInputs) (*mtuInputs, error) {
	// Unrelated saves preserve the MTU selected for these paths and padding.
	if previous != nil && previous.hookOverride || inputs.samePaths(previous) {
		return previous, nil
	}
	mtu, err := inputs.detect(name, disableIPv6)
	if err != nil {
		return nil, err
	}
	if err := m.SetMTU(name, mtu); err != nil {
		return nil, err
	}
	return inputs, nil
}

func (m *Manager) refreshPostUpMTU(name string, disableIPv6 bool, before int) (*mtuInputs, error) {
	link, err := m.activeLink(name)
	if err != nil {
		return nil, err
	}
	if link.MTU != before {
		// Keep the hook's MTU even if it also changed the socket mark or peers.
		inputs, err := m.liveMTUInputs(name)
		if err == nil {
			inputs.hookOverride = true
		}
		return inputs, err
	}
	// The hook can change an underlay route without changing any socket selectors.
	return m.configureMTU(name, 0, disableIPv6, nil)
}

// MaintainRoutes follows roaming endpoints for both main-table sites and
// automatic MTU. Reconcile sites before looking up the new transport paths.
func (m *Manager) MaintainRoutes(name string) error {
	link := m.active[name]
	r := m.tunnels[name].record
	previous := m.configured[name].autoMTU
	watchMTU := previous != nil && !previous.hookOverride && (previous.unknownEndpoint || len(previous.endpoints) > 0)
	watchPeers := link.routePlan != nil && len(link.routePlan.passive) > 0
	if r == nil || (!link.watchSites && !watchMTU && !watchPeers) {
		return nil
	}
	device, err := m.deviceStats(name)
	if err != nil {
		return err
	}
	var inputs *mtuInputs
	if watchMTU {
		// Inherited routing hints are not endpoints on the live device.
		inputs = m.deviceEndpoints(name, device).mtuInputs(len(device.Peers), device.TransportPadding)
	}
	var routeErr error
	if link.watchSites {
		routeErr = errors.Join(m.syncRoutePlanWithStats(name, link.routePlan, r.Gateway, device))
	} else if watchPeers {
		link.inheritEndpoints(device)
		hints := link.routePlan.durableHints(device.Peers)
		link.learned = hints
		m.active[name] = link
		if !maps.Equal(hints, link.savedLearned) {
			routeErr = m.rememberLearned(r, hints)
		}
	}
	if inputs != nil {
		base := m.configured[name]
		base.autoMTU, err = m.applyAutomaticMTU(name, r.Env.DisableIPv6, inputs, previous)
		if err == nil {
			m.configured[name] = base
		}
	}
	return errors.Join(routeErr, err)
}

// Reserve the outer IP, UDP and WireGuard headers on each path before choosing
// the smallest usable inner MTU. An unknown endpoint may later use IPv6.
func (inputs mtuInputs) detect(name string, disableIPv6 bool) (int, error) {
	if inputs.markMayChange && !inputs.routesMayDisappear {
		unknown := inputs.unknownEndpoint || len(inputs.endpoints) == 0
		ipv4, ipv6 := unknown, unknown
		for _, endpoint := range inputs.endpoints {
			ipv4 = ipv4 || endpoint.Addr().Is4()
			ipv6 = ipv6 || endpoint.Addr().Is6()
		}
		marks, err := policy.SocketMarks(ipv4, ipv6)
		if err != nil {
			return 0, fmt.Errorf("read socket marks for MTU detection: %w", err)
		}
		if marks != nil {
			// Each candidate goes through the same endpoint lookup and fallback
			// as the replacement socket, including its UDP port and scope.
			inputs.markMayChange = false
			var smallest int
			for _, mark := range marks {
				inputs.firewallMark = int(mark)
				mtu, err := inputs.detectPaths(name, disableIPv6)
				if err != nil {
					return 0, err
				}
				if smallest == 0 || mtu < smallest {
					smallest = mtu
				}
			}
			return smallest, nil
		}
	}
	return inputs.detectPaths(name, disableIPv6)
}

func (inputs mtuInputs) detectPaths(name string, disableIPv6 bool) (int, error) {
	links, err := netlink.LinkList()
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

	const ipv4Overhead, ipv6Overhead = 60, 80
	var underlay, overhead int
	consider := func(path, headers int) {
		if underlay == 0 || path-headers < underlay-overhead {
			underlay, overhead = path, headers
		}
	}
	unknown := inputs.unknownEndpoint || len(inputs.endpoints) == 0
	uncertainPaths := inputs.routesMayDisappear || inputs.markMayChange
	fallback := make(map[int][]mtuEndpoint)
	masked := make(map[int][]mtuEndpoint)
	for _, endpoint := range inputs.endpoints {
		family, headers := unix.AF_INET6, ipv6Overhead
		if endpoint.Addr().Is4() {
			family, headers = unix.AF_INET, ipv4Overhead
		}
		route := inputs.lookup(endpoint, 0)
		path := pathMTU(underlays[route.index], route.mtu)
		if path != 0 {
			consider(path, headers)
		}
		if path == 0 || uncertainPaths {
			ep := fallbackEndpoint(inputs.socketAddress(endpoint.Addr()), vrfs, underlays)
			ep.port = endpoint.Port()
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
		tables, err := policy.LookupPrefixes(ipv6, slices.Collect(maps.Values(vrfs)), mark, uint16(inputs.listenPort))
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
		routes, err := readMTURoutes(underlays, family, tables, inputs.departingIndex, len(masked[family]) != 0 || known && uncertainPaths)
		if err != nil {
			return 0, err
		}
		// Deleting the tunnel can expose a less-specific uplink route in
		// any eligible table. Verify a surviving path for each masked peer.
		for _, ep := range masked[family] {
			var limit int
			for _, defaults := range []bool{false, true} {
				path := routes.smallest(tables, []mtuEndpoint{ep}, defaults)
				if path > 0 && (limit == 0 || path < limit) {
					limit = path
				}
			}
			if limit == 0 {
				return 0, fmt.Errorf("%w: no surviving path to %s. Set an explicit MTU before restarting", ErrAutomaticMTU, ep.addr)
			}
			consider(limit, headers)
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
		path := routes.smallest(tables, defaultEndpoints, true)
		defaultPaths[i] = path
		if known {
			path = cmp.Or(path, 1500)
			if uncertainPaths {
				// Without a surviving default the replacement starts at 1500.
				path = min(path, 1500)
				alternate := routes.smallest(tables, endpoints, false)
				if alternate > 0 {
					path = min(path, alternate)
				}
			}
			consider(path, headers)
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
		consider(v4, ipv4Overhead)
		consider(v6, ipv6Overhead)
	}
	overhead += inputs.transportPadding
	mtu := underlay - overhead
	if !disableIPv6 && mtu < 1280 {
		if inputs.transportPadding != 0 {
			return 0, fmt.Errorf("%w: path MTU %d minus %d bytes of tunnel overhead (including S4=%d) leaves %d, below the IPv6 minimum of 1280", ErrAutomaticMTU, underlay, overhead, inputs.transportPadding, mtu)
		}
		mtu = 1280
	}
	if mtu < 68 {
		return 0, fmt.Errorf("%w: path MTU %d minus %d bytes of tunnel overhead leaves %d, below the IPv4 minimum of 68", ErrAutomaticMTU, underlay, overhead, mtu)
	}
	return mtu, nil
}

type mtuEndpoint struct {
	port  uint16
	addr  netip.Addr
	index int
	vrf   uint32
}

func fallbackEndpoint(addr netip.Addr, vrfs map[int]uint32, links map[int]*netlink.LinkAttrs) mtuEndpoint {
	scope, err := iputil.ZoneIndex(addr.Zone())
	if err != nil {
		return mtuEndpoint{} // The selected device is unavailable.
	}
	ep := mtuEndpoint{addr: addr.WithZone(""), index: int(scope), vrf: vrfs[int(scope)]}
	if ep.vrf != 0 && !iputil.RequiresIPv6Scope(addr) {
		// A VRF master selects its l3mdev table and clears OIF for lookup.
		ep.index = 0
	} else if link := links[ep.index]; link != nil {
		ep.vrf = vrfs[link.MasterIndex]
	}
	return ep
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

func (paths mtuPaths) smallest(tables policy.PrefixLookups, endpoints []mtuEndpoint, defaults bool) int {
	var smallest int
	for _, path := range paths {
		r := path.route
		if (r.prefix.Bits() == 0) != defaults || smallest != 0 && path.mtu >= smallest {
			continue
		}
		if r.matchesEndpoint(endpoints, path.index, func(ep mtuEndpoint) bool {
			return tables.Match(r.table, uint8(r.prefix.Bits()), netip.AddrPortFrom(ep.addr, ep.port), ep.vrf)
		}) {
			smallest = path.mtu
		}
	}
	return smallest
}

// Read each family's eligible uplink paths once for all masked and roaming peers.
func readMTURoutes(links map[int]*netlink.LinkAttrs, family int, tables policy.PrefixLookups, departing int, includeSpecific bool) (mtuPaths, error) {
	req := nl.NewNetlinkRequest(unix.RTM_GETROUTE, unix.NLM_F_DUMP)
	req.AddData(&nl.RtMsg{RtMsg: unix.RtMsg{Family: uint8(family)}})
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWROUTE)
	if err != nil {
		return nil, fmt.Errorf("list routes for MTU detection: %w", err)
	}
	var paths mtuPaths
	var objects map[uint32][]routeHop
	var sources []netlink.Addr
	for _, data := range messages {
		if len(data) < unix.SizeofRtMsg {
			return nil, io.ErrUnexpectedEOF
		}
		msg := nl.DeserializeRtMsg(data)
		if int(msg.Family) != family || msg.Type != unix.RTN_UNICAST || msg.Flags&unix.RTM_F_CLONED != 0 || msg.Dst_len != 0 && !includeSpecific {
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
		if departing != 0 && family == unix.AF_INET && route.nhID == 0 && slices.ContainsFunc(route.hops, func(h routeHop) bool { return h.index == departing }) {
			continue
		}
		if route.source.IsValid() {
			if sources == nil {
				sources, err = netlink.AddrList(nil, family)
				if err != nil {
					return nil, err
				}
			}
			if !slices.ContainsFunc(sources, func(a netlink.Addr) bool {
				addr, ok := netip.AddrFromSlice(a.IP)
				return ok && links[a.LinkIndex] != nil && a.Flags&(unix.IFA_F_TENTATIVE|unix.IFA_F_DADFAILED) == 0 && route.source.Contains(addr.Unmap())
			}) {
				continue
			}
		}
		if route.nhID != 0 && len(route.hops) == 0 {
			if objects == nil {
				objects, err = readNexthops()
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
			if path == 0 {
				continue
			}
			usable, err := usableMTUHop(family, link.Name, hop.flags|msg.Flags)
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
	table, nhID    uint32
	mtu            int
	prefix, source netip.Prefix
	hops           []routeHop
}

func parseMTURoute(data []byte, msg *nl.RtMsg) (mtuRoute, error) {
	route := mtuRoute{table: uint32(msg.Table)}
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
		case unix.RTA_TABLE, unix.RTA_OIF, rtaNextHopID:
			if len(v) != 4 {
				return route, io.ErrUnexpectedEOF
			}
			n := nl.NativeEndian().Uint32(v)
			switch attr.Attr.Type {
			case unix.RTA_TABLE:
				route.table = n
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

func usableMTUHop(family int, device string, flags uint32) (bool, error) {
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
