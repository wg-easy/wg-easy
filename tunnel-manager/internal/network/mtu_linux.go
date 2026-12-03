package network

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"golang.org/x/sys/unix"
)

// MTU detection needs every distinct path and a fallback for peers whose
// endpoint is still unknown. Count missing endpoints before deduplicating.
type mtuInputs struct {
	routeEndpoints
	unknownEndpoint    bool
	routesMayDisappear bool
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

func (s tunnelConfig) automaticPadding() int {
	if awg := s.Device.Amnezia; s.MTU == 0 && awg != nil && awg.S4 != nil {
		return max(*awg.S4, 0)
	}
	return 0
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
	return deviceEndpoints(device).mtuInputs(len(device.Peers), device.TransportPadding), nil
}

func (m *Manager) configureMTU(name string, mtu int, disableIPv6 bool, previous *mtuInputs) (*mtuInputs, error) {
	if mtu != 0 {
		return nil, m.SetMTU(name, mtu)
	}
	inputs, err := m.liveMTUInputs(name)
	if err != nil {
		return nil, err
	}
	// Unrelated saves preserve the MTU selected for these paths and padding.
	if inputs.samePaths(previous) {
		return previous, nil
	}
	mtu, err = inputs.detect(name, disableIPv6)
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
		return m.liveMTUInputs(name)
	}
	// The hook can change an underlay route without changing any socket selectors.
	return m.configureMTU(name, 0, disableIPv6, nil)
}

// Reserve the outer IP, UDP and WireGuard headers on each path before choosing
// the smallest usable inner MTU. An unknown endpoint may later use IPv6.
func (inputs mtuInputs) detect(name string, disableIPv6 bool) (int, error) {
	links, err := netlink.LinkList()
	if err != nil {
		return 0, err
	}
	linkMTUs := make(map[int]int, len(links))
	var vrfs []uint32
	for _, link := range links {
		if vrf, ok := link.(*netlink.Vrf); ok {
			vrfs = append(vrfs, vrf.Table)
		}
		if link.Attrs().Name != name {
			linkMTUs[link.Attrs().Index] = link.Attrs().MTU
		}
	}

	const ipv4Overhead, ipv6Overhead = 60, 80
	var underlay, overhead int
	consider := func(path, headers int) {
		if underlay == 0 || path-headers < underlay-overhead {
			underlay, overhead = path, headers
		}
	}
	unknown := inputs.unknownEndpoint || len(inputs.endpoints) == 0
	var fallback4, fallback6 bool
	for _, endpoint := range inputs.endpoints {
		headers := ipv6Overhead
		if endpoint.Addr().Is4() {
			headers = ipv4Overhead
		}
		route := inputs.lookup(endpoint, 0)
		path := pathMTU(linkMTUs[route.index], route.mtu)
		if path != 0 {
			consider(path, headers)
		}
		if path == 0 || inputs.routesMayDisappear {
			if endpoint.Addr().Is4() {
				fallback4 = true
			} else {
				fallback6 = true
			}
		}
	}
	var unknownDefault int
	for _, family := range []int{unix.AF_INET, unix.AF_INET6} {
		ipv6 := family == unix.AF_INET6
		known := !ipv6 && fallback4 || ipv6 && fallback6
		if !known && !unknown {
			continue
		}
		tables, err := policy.LookupPrefixes(ipv6, vrfs)
		if err != nil {
			return 0, fmt.Errorf("read routing policy for MTU detection: %w", err)
		}
		path, err := smallestRouteMTU(linkMTUs, family, tables, nil)
		if err != nil {
			return 0, err
		}
		if unknown && path > 0 && (unknownDefault == 0 || path < unknownDefault) {
			unknownDefault = path
		}
		if known {
			headers := ipv4Overhead
			if ipv6 {
				headers = ipv6Overhead
			}
			path = cmp.Or(path, 1500)
			if inputs.routesMayDisappear {
				// Without a surviving default the replacement starts at 1500.
				path = min(path, 1500)
				alternate, err := smallestRouteMTU(linkMTUs, family, tables, inputs.endpoints)
				if err != nil {
					return 0, err
				}
				if alternate > 0 {
					path = min(path, alternate)
				}
			}
			consider(path, headers)
		}
	}
	if unknown {
		path := cmp.Or(unknownDefault, 1500)
		if inputs.routesMayDisappear {
			path = min(path, 1500)
		}
		consider(path, ipv6Overhead)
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

func pathMTU(linkMTU, routeMTU int) int {
	if routeMTU > 0 {
		return min(linkMTU, routeMTU)
	}
	return linkMTU
}

// Without endpoints, inspect only default routes. Before down hooks, inspect
// every matching unicast route that could take over if a preferred route goes away.
func smallestRouteMTU(linkMTUs map[int]int, family int, tables map[uint32]uint32, endpoints []netip.AddrPort) (int, error) {
	mask := uint64(netlink.RT_FILTER_TABLE | netlink.RT_FILTER_TYPE)
	if len(endpoints) == 0 {
		mask |= netlink.RT_FILTER_DST
	}
	routes, err := netlink.RouteListFiltered(family, &netlink.Route{Type: unix.RTN_UNICAST}, mask)
	if err != nil {
		return 0, fmt.Errorf("list routes for MTU detection: %w", err)
	}
	var smallest int
	for _, route := range routes {
		var prefix netip.Prefix
		if len(endpoints) > 0 {
			if route.Dst == nil {
				continue
			} // Defaults have already been checked.
			prefix = iputil.PrefixFromIPNet(*route.Dst)
		}
		bits := 0
		if prefix.IsValid() {
			bits = prefix.Bits()
		}
		if shortest, ok := tables[uint32(route.Table)]; !ok || uint32(bits) < shortest {
			continue
		}
		consider := func(index int) {
			path := pathMTU(linkMTUs[index], route.MTU)
			if path == 0 || smallest != 0 && path >= smallest {
				return
			}
			if prefix.IsValid() && !slices.ContainsFunc(endpoints, func(ep netip.AddrPort) bool {
				addr := ep.Addr()
				if !prefix.Contains(addr.WithZone("")) {
					return false
				}
				if addr.Zone() == "" {
					return true
				}
				scope, err := iputil.ZoneIndex(addr.Zone())
				return err == nil && int(scope) == index
			}) {
				return
			}
			smallest = path
		}
		consider(route.LinkIndex)
		for _, hop := range route.MultiPath {
			consider(hop.LinkIndex)
		}
	}
	return smallest, nil
}
