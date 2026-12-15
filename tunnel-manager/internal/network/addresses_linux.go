package network

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"syscall"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"golang.org/x/sys/unix"
)

func checkIPv6Default() error {
	value, err := os.ReadFile("/proc/sys/net/ipv6/conf/default/disable_ipv6")
	if err != nil {
		return err
	}
	if disabled := strings.TrimSpace(string(value)); disabled != "0" {
		return fmt.Errorf("cannot assign IPv6 to a new interface with net.ipv6.conf.default.disable_ipv6=%s", disabled)
	}
	return nil
}

func ensureAddress(index int, prefix netip.Prefix) error {
	// Set the family explicitly: AddrAdd infers IPv4 for mapped IPv6 addresses.
	family := unix.AF_INET6
	if prefix.Addr().Is4() {
		family = unix.AF_INET
	}
	msg := nl.NewIfAddrmsg(family)
	msg.Index = uint32(index)
	msg.Prefixlen = uint8(prefix.Bits())
	req := nl.NewNetlinkRequest(unix.RTM_NEWADDR, unix.NLM_F_CREATE|unix.NLM_F_EXCL|unix.NLM_F_ACK)
	req.AddData(msg)
	req.AddData(nl.NewRtAttr(unix.IFA_LOCAL, prefix.Addr().AsSlice()))
	req.AddData(nl.NewRtAttr(unix.IFA_ADDRESS, prefix.Addr().AsSlice()))
	_, err := req.Execute(unix.NETLINK_ROUTE, 0)
	if !errors.Is(err, unix.EEXIST) {
		return err
	}

	// EEXIST can also mean the address has a different prefix length.
	if err := verifyGateways(index, []netip.Prefix{prefix}); err != nil {
		return errors.Join(unix.EEXIST, err)
	}
	return nil
}

// Hooks may add other addresses. Only the exact gateway prefixes assigned
// to this link can confirm a startup or an interrupted address publication.
func verifyGateways(index int, gateways []netip.Prefix) error {
	addresses, err := netlink.AddrList(&netlink.Device{Index: index}, netlink.FAMILY_ALL)
	if err != nil {
		return err
	}
	for _, prefix := range gateways {
		if !slices.ContainsFunc(addresses, func(address netlink.Addr) bool {
			return address.Peer == nil && address.IPNet != nil && iputil.PrefixFromIPNet(*address.IPNet) == prefix
		}) {
			return fmt.Errorf("gateway address %s is missing from link %d", prefix, index)
		}
	}
	return nil
}

// Observe the kernel's own route notifications when we assign a fresh pool.
// An upper broadcast left on an arbitrary uplink says nothing about a deleted
// lower broadcast. An incomplete observation keeps the conservative default.
func (m *Manager) observePoolBroadcast(name string, addresses []netip.Prefix) func() {
	index := m.generation(name).link.index
	for _, prefix := range addresses {
		base := prefix.Masked().Addr()
		if !base.Is4() || prefix.Bits() >= 31 || base.IsUnspecified() || prefix.Addr() == base {
			continue
		}
		existing, err := netlink.AddrList(&netlink.Device{Index: index}, netlink.FAMILY_V4)
		if err != nil || len(existing) != 0 {
			break
		}
		watch, err := nl.Subscribe(unix.NETLINK_ROUTE, unix.RTNLGRP_IPV4_ROUTE)
		if err != nil {
			break
		}
		return func() {
			defer watch.Close()
			var upper, lower bool
			complete := readRouteChanges(watch, func(event syscall.NetlinkMessage) bool {
				if len(event.Data) < unix.SizeofRtMsg {
					return false
				}
				msg := nl.DeserializeRtMsg(event.Data)
				if msg.Family != unix.AF_INET || msg.Type != unix.RTN_BROADCAST || msg.Protocol != unix.RTPROT_KERNEL || msg.Table != unix.RT_TABLE_LOCAL {
					return true
				}
				route, err := parseMTURoute(event.Data, msg)
				if err != nil {
					return false
				}
				if len(route.hops) != 1 || route.hops[0].index != index {
					return true
				}
				if event.Header.Type != unix.RTM_NEWROUTE {
					return false
				}
				upper = upper || route.prefix.Addr() == upperBroadcast(prefix)
				lower = lower || route.prefix.Addr() == base
				return true
			})
			m.generation(name).link.noLowerBroadcast = complete && upper && !lower
		}
	}
	return func() {}
}

func upperBroadcast(prefix netip.Prefix) netip.Addr {
	ip := prefix.Masked().Addr().As4()
	binary.BigEndian.PutUint32(ip[:], binary.BigEndian.Uint32(ip[:])|(^uint32(0)>>prefix.Bits()))
	return netip.AddrFrom4(ip)
}

// Linux installs the gateway in table local. Larger IPv4 subnets also get a
// directed broadcast. IPv6 routers join the subnet-router anycast address.
func poolLocalRoutes(gateway netip.Prefix, covered []netip.AddrPort, forwardingMayChange, noLowerBroadcast bool) (map[netip.Prefix]bool, error) {
	addr, base := gateway.Addr(), gateway.Masked().Addr()
	hostBits := addr.BitLen()
	prefixes := map[netip.Prefix]bool{netip.PrefixFrom(addr, hostBits): true}
	if base.IsUnspecified() {
		return prefixes, nil
	}
	if addr.Is4() && gateway.Bits() < 31 {
		prefixes[netip.PrefixFrom(upperBroadcast(gateway), hostBits)] = true
		if !noLowerBroadcast {
			prefixes[netip.PrefixFrom(base, hostBits)] = true
		}
	}
	if addr.Is6() && gateway.Bits() < 127 && slices.ContainsFunc(covered, func(ep netip.AddrPort) bool { return ep.Addr().WithZone("") == base }) {
		// A replacement interface inherits the namespace default.
		value, err := os.ReadFile("/proc/sys/net/ipv6/conf/default/forwarding")
		if err != nil {
			return nil, err
		}
		if forwardingMayChange || strings.TrimSpace(string(value)) != "0" {
			prefixes[netip.PrefixFrom(base, hostBits)] = true
		}
	}
	return prefixes, nil
}

// Assigning a gateway also installs its connected prefix in the main table,
// independently of the routing table configured for peer AllowedIPs.
func checkPoolRoutes(index int, addresses []netip.Prefix, paths routeEndpoints, forwardingMayChange bool, hookRoutes hookRouteChanges) error {
	paths.endpoints = paths.socketEndpoints(paths.endpoints)
	for _, ep := range paths.endpoints {
		if zone := paths.socketAddress(ep.Addr()).Zone(); zone != "" && zone != paths.futureInterface {
			link, err := endpointZoneLink(zone)
			if err != nil {
				return err
			}
			if link.Attrs().Index == index {
				return fmt.Errorf("peer endpoint %s uses the departing interface: %w", ep, ErrRouteConflict)
			}
		}
	}
	for _, gateway := range addresses {
		pool := gateway.Masked()
		covered := paths
		covered.endpoints = nil
		for _, ep := range paths.endpoints {
			if pool.Contains(ep.Addr().WithZone("")) {
				covered.endpoints = append(covered.endpoints, ep)
			}
		}
		if len(covered.endpoints) == 0 {
			continue
		}
		if err := checkCoveredPool(index, gateway, covered, forwardingMayChange, hookRoutes); err != nil {
			return err
		}
	}
	return nil
}

// Subscribe before the dump. A more-specific route can disappear even when
// endpointConflicts succeeds without consulting an earlier policy table.
func checkCoveredPool(index int, gateway netip.Prefix, paths routeEndpoints, hooks bool, hookRoutes hookRouteChanges) error {
	table := routeTable{unix.RT_TABLE_MAIN, gateway.Addr().Is6()}
	group, rules := uint(unix.RTNLGRP_IPV4_ROUTE), uint(unix.RTNLGRP_IPV4_RULE)
	if table.ipv6 {
		group, rules = unix.RTNLGRP_IPV6_ROUTE, unix.RTNLGRP_IPV6_RULE
	}
	groups := []uint{group}
	var numeric routeTable
	var wanted map[netip.Prefix]bool
	if plan := paths.replacementRoutes; paths.listenPort != 0 && plan != nil && !plan.table.automatic && plan.table.id != mainTable {
		numeric = routeTable{plan.table.id, table.ipv6}
		wanted = plan.entries[numeric]
		if len(wanted) > 0 {
			groups = append(groups, rules)
		}
	}
	// Before teardown, hooks can change group members independently of
	// the route notifications recorded for the serving generation.
	inspectHops := index == 0 || !hooks
	if inspectHops {
		// In compact dumps, replacing a nexthop group changes its paths
		// without sending a route notification.
		groups = append(groups, unix.RTNLGRP_NEXTHOP)
	}
	watch, err := nl.Subscribe(unix.NETLINK_ROUTE, groups...)
	if err != nil {
		return err
	}
	defer watch.Close()
	for range 2 {
		live, err := table.readAfterTeardown(index, hookRoutes, inspectHops)
		if err != nil {
			return err
		}
		if err := checkPoolSnapshot(index, gateway, paths, hooks, live, table); err != nil {
			return err
		}
		if len(wanted) > 0 {
			if err := numeric.checkPoolEndpoints(index, paths, wanted); err != nil {
				return err
			}
		}
		if readRouteChanges(watch, func(event syscall.NetlinkMessage) bool {
			if len(event.Data) < unix.SizeofRtMsg {
				return false
			}
			route, err := parseMTURoute(event.Data, nl.DeserializeRtMsg(event.Data))
			return err == nil && !slices.ContainsFunc(paths.endpoints, func(ep netip.AddrPort) bool {
				return route.prefix.Contains(ep.Addr().WithZone(""))
			})
		}) {
			return nil
		}
	}
	return fmt.Errorf("%w: routes covering address pool %s changed during preflight", ErrRouteConflict, gateway.Masked())
}

func checkPoolSnapshot(index int, gateway netip.Prefix, paths routeEndpoints, forwardingMayChange bool, live routeSnapshot, table routeTable) error {
	pool := gateway.Masked()
	covered := paths
	covered.endpoints = nil
	for _, ep := range paths.endpoints {
		addr := paths.socketAddress(ep.Addr())
		if addr.Zone() == "" {
			covered.endpoints = append(covered.endpoints, ep)
			continue
		}
		route, err := paths.endpointEgress(ep)
		if err != nil {
			return fmt.Errorf("%w: no scoped route to %s: %v", ErrRouteConflict, ep, err)
		}
		scope, vrf, err := endpointScope(addr)
		if err != nil || (!route.unicast && !route.localDelivery) {
			return fmt.Errorf("%w: no route to %s on its configured interface", ErrRouteConflict, ep)
		}
		if vrf != 0 {
			// An earlier rule for local or main can still capture the peer.
			covered.endpoints = append(covered.endpoints, ep)
			continue
		}
		if route.index != scope {
			return fmt.Errorf("%w: no route to %s on its configured interface", ErrRouteConflict, ep)
		}
		if forwardingMayChange {
			// A bound socket can still use an equal-metric uplink route.
			// Require a surviving route on that interface after the hooks.
			if !live.hasScopedRoute(addr, route.index) {
				return fmt.Errorf("%w: no surviving scoped route to %s", ErrRouteConflict, ep)
			}
		}
	}
	if len(covered.endpoints) == 0 {
		return nil
	}
	localRoutes, err := poolLocalRoutes(gateway, covered.endpoints, forwardingMayChange, paths.noLowerBroadcast)
	if err != nil {
		return err
	}
	local := routeTable{unix.RT_TABLE_LOCAL, pool.Addr().Is6()}
	if blocked := routeSnapshot(nil).endpointConflicts(index, localRoutes, covered, local, 0); len(blocked) != 0 {
		return fmt.Errorf("address pool %s would install a %w to peer endpoint %s in the local table", pool, ErrRouteConflict, sortedPrefixes(blocked)[0].Addr())
	}
	// Linux omits the IPv4 connected route for a host address or when
	// the network address is zero.
	if pool.Addr().Is4() && (pool.IsSingleIP() || pool.Addr().IsUnspecified()) {
		return nil
	}

	blocked := live.endpointConflicts(index, map[netip.Prefix]bool{pool: true}, covered, table, table.connectedMetric())
	if endpoint, ok := blocked[pool]; ok {
		return fmt.Errorf("address pool %s would install a %w to peer endpoint %s", pool, ErrRouteConflict, endpoint)
	}
	return nil
}

// PostUp can install an uplink exception or change the socket mark. Check the
// final path after those hooks and the automatic routing rules are in effect.
func (paths routeEndpoints) checkStartedPools(index int, addresses []netip.Prefix) error {
	for _, ep := range paths.endpoints {
		if err := paths.checkPoolEndpoint(index, addresses, ep); err != nil {
			return err
		}
	}
	return nil
}

func (paths routeEndpoints) checkPoolEndpoint(index int, addresses []netip.Prefix, ep netip.AddrPort) error {
	for _, gateway := range addresses {
		if !gateway.Contains(ep.Addr().WithZone("")) {
			continue
		}
		for _, path := range paths.socketEndpoints([]netip.AddrPort{ep}) {
			route, err := paths.endpointEgress(path)
			if err != nil {
				return fmt.Errorf("check pool route to %s: %w", ep, err)
			}
			if route.index == index {
				return fmt.Errorf("address pool %s installed a %w to peer endpoint %s", gateway.Masked(), ErrRouteConflict, ep)
			}
		}
	}
	return nil
}
