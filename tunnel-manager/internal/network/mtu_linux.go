package network

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// MTU detection needs every distinct path and a fallback for peers whose
// endpoint is still unknown. Count missing endpoints before deduplicating.
type mtuInputs struct {
	routeEndpoints
	unknownEndpoint  bool
	transportPadding int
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
	for _, link := range links {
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
	fallback := inputs.unknownEndpoint || len(inputs.endpoints) == 0
	for _, endpoint := range inputs.endpoints {
		headers := ipv6Overhead
		if endpoint.Addr().Is4() {
			headers = ipv4Overhead
		}
		route := inputs.lookup(endpoint, 0)
		if path := pathMTU(linkMTUs[route.index], route.mtu); path != 0 {
			consider(path, headers)
		} else {
			fallback = true
		}
	}
	if fallback {
		path, err := defaultRouteMTU(linkMTUs)
		if err != nil {
			return 0, err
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

func defaultRouteMTU(linkMTUs map[int]int) (int, error) {
	var smallest int
	consider := func(index, routeMTU int) {
		mtu := pathMTU(linkMTUs[index], routeMTU)
		if mtu != 0 && (smallest == 0 || mtu < smallest) {
			smallest = mtu
		}
	}
	for _, family := range []int{unix.AF_INET, unix.AF_INET6} {
		// A nil destination with RT_FILTER_DST selects this family's /0.
		routes, err := netlink.RouteListFiltered(family, &netlink.Route{Type: unix.RTN_UNICAST}, netlink.RT_FILTER_DST|netlink.RT_FILTER_TABLE|netlink.RT_FILTER_TYPE)
		if err != nil {
			return 0, fmt.Errorf("list default routes for MTU detection: %w", err)
		}
		for _, route := range routes {
			consider(route.LinkIndex, route.MTU)
			for _, hop := range route.MultiPath {
				consider(hop.LinkIndex, route.MTU)
			}
		}
	}
	return cmp.Or(smallest, 1500), nil
}
