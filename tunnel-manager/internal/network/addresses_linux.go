//go:build !simhost

package network

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"syscall"

	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/netlinkctx"
	"golang.org/x/sys/unix"
)

func readDisableIPv6(name string) (string, error) {
	value, err := os.ReadFile("/proc/sys/net/ipv6/conf/" + name + "/disable_ipv6")
	return strings.TrimSpace(string(value)), err
}

func ensureAddress(ctx context.Context, index int, prefix netip.Prefix) error {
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
	_, err := netlinkctx.Execute(ctx, req, unix.NETLINK_ROUTE, 0)
	if !errors.Is(err, unix.EEXIST) {
		return err
	}

	// EEXIST can also mean the address has a different prefix length.
	if err := verifyGateways(ctx, index, []netip.Prefix{prefix}); err != nil {
		return errors.Join(unix.EEXIST, err)
	}
	return nil
}

// Hooks may add other addresses. Only the exact gateway prefixes assigned
// to this link can confirm a startup or an interrupted address publication.
func verifyGateways(ctx context.Context, index int, gateways []netip.Prefix) error {
	addresses, err := netlinkctx.AddrList(ctx, index, unix.AF_UNSPEC)
	if err != nil {
		return err
	}
	for _, prefix := range gateways {
		if !slices.ContainsFunc(addresses, func(address netlinkctx.Address) bool {
			return !address.PointToPoint && address.Prefix == prefix
		}) {
			return fmt.Errorf("%w address %s on link %d", errMissingGateway, prefix, index)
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
		existing, err := netlinkctx.AddrList(m.sessionContext, index, unix.AF_INET)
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

// Linux 5.14 stopped installing the lower IPv4 broadcast (94c821c74bf5).
// Before a first assignment we have no route notifications to inspect.
// Be conservative on older or unrecognized kernels. A warm restart uses
// the actual assignment observed by observePoolBroadcast instead.
func omitsLowerBroadcast(release string) bool {
	var major, minor int
	_, err := fmt.Sscanf(release, "%d.%d", &major, &minor)
	return err == nil && (major > 5 || major == 5 && minor >= 14)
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

func (paths routeEndpoints) checkZones(ctx context.Context) error {
	for _, ep := range paths.endpoints {
		if zone := paths.socketAddress(ep.Addr()).Zone(); zone != "" && zone != paths.futureInterface {
			link, err := endpointZoneLink(ctx, zone)
			if err != nil {
				return err
			}
			if link.Attrs().Index == paths.departingIndex {
				return fmt.Errorf("peer endpoint %s uses the departing interface: %w", ep, ErrRouteConflict)
			}
		}
	}
	return nil
}

// Subscribe before the dump. A more-specific route can disappear even when
// endpointConflicts succeeds without consulting an earlier policy table.
func checkCoveredPool(ctx context.Context, index int, gateway netip.Prefix, paths routeEndpoints, hooks bool, hookRoutes hookRouteChanges) error {
	table := routeTable{unix.RT_TABLE_MAIN, gateway.Addr().Is6()}
	group, rules := uint(unix.RTNLGRP_IPV4_ROUTE), uint(unix.RTNLGRP_IPV4_RULE)
	if table.ipv6 {
		group, rules = unix.RTNLGRP_IPV6_ROUTE, unix.RTNLGRP_IPV6_RULE
	}
	groups := []uint{group}
	// Any pool can depend on an earlier policy lookup, including Table=off.
	if paths.listenPort != 0 {
		groups = append(groups, rules)
	}
	var numeric routeTable
	var wanted map[netip.Prefix]bool
	if plan := paths.replacementRoutes; paths.listenPort != 0 && plan != nil && !plan.table.automatic && plan.table.id != mainTable {
		numeric = routeTable{plan.table.id, table.ipv6}
		wanted = plan.entries[numeric]
	}
	// Before teardown, hooks can change group members independently of
	// the route notifications recorded for the serving generation.
	inspectHops := index == 0 || !hooks
	if inspectHops {
		// In compact dumps, replacing a nexthop group changes its paths
		// without sending a route notification.
		groups = append(groups, unix.RTNLGRP_NEXTHOP)
	}
	stable, err := stablePoolRoutes(groups, paths.endpoints, func() error {
		live, err := table.readAfterTeardown(ctx, index, hookRoutes, inspectHops)
		if err != nil {
			return err
		}
		if err := checkPoolSnapshot(ctx, index, gateway, paths, hooks, live, table); err != nil {
			return err
		}
		if len(wanted) > 0 {
			return numeric.checkPoolEndpoints(ctx, index, paths, wanted)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !stable {
		return fmt.Errorf("%w: routes covering address pool %s changed during preflight", ErrRouteConflict, gateway.Masked())
	}
	return nil
}

// Subscribe before each snapshot. A failed observation can leave arbitrary
// datagrams queued, none of which can invalidate the next pass.
func stablePoolRoutes(groups []uint, endpoints []netip.AddrPort, check func() error) (bool, error) {
	for range 2 {
		watch, err := nl.Subscribe(unix.NETLINK_ROUTE, groups...)
		if err != nil {
			return false, err
		}
		if err := check(); err != nil {
			watch.Close()
			return false, err
		}
		stable := readRouteChanges(watch, func(event syscall.NetlinkMessage) bool {
			if len(event.Data) < unix.SizeofRtMsg {
				return false
			}
			route, err := parseMTURoute(event.Data, nl.DeserializeRtMsg(event.Data))
			return err == nil && !slices.ContainsFunc(endpoints, func(ep netip.AddrPort) bool {
				return route.prefix.Contains(ep.Addr().WithZone(""))
			})
		})
		watch.Close()
		if stable {
			return true, nil
		}
	}
	return false, nil
}

func checkPoolSnapshot(ctx context.Context, index int, gateway netip.Prefix, paths routeEndpoints, forwardingMayChange bool, live routeSnapshot, table routeTable) error {
	pool := gateway.Masked()
	covered := paths
	covered.endpoints = nil
	for _, ep := range paths.endpoints {
		addr := paths.socketAddress(ep.Addr())
		if addr.Zone() == "" {
			covered.endpoints = append(covered.endpoints, ep)
			continue
		}
		route, err := paths.endpointEgress(ctx, ep)
		if err != nil {
			return fmt.Errorf("%w: no scoped route to %s: %v", ErrRouteConflict, ep, err)
		}
		scope, _, err := endpointScope(ctx, addr)
		if err != nil || (!route.unicast && !route.localDelivery) {
			return fmt.Errorf("%w: no route to %s on its configured interface", ErrRouteConflict, ep)
		}
		if scope == 0 {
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
	if paths.futureInterface != "" && pool.Addr().Is4() && pool.Bits() < 31 {
		var kernel unix.Utsname
		paths.noLowerBroadcast = unix.Uname(&kernel) == nil && omitsLowerBroadcast(unix.ByteSliceToString(kernel.Release[:]))
	}
	localRoutes, err := poolLocalRoutes(gateway, covered.endpoints, forwardingMayChange, paths.noLowerBroadcast)
	if err != nil {
		return err
	}
	local := routeTable{unix.RT_TABLE_LOCAL, pool.Addr().Is6()}
	if blocked := routeSnapshot(nil).endpointConflicts(ctx, index, localRoutes, covered, local, 0); len(blocked) != 0 {
		return fmt.Errorf("address pool %s would install a %w to peer endpoint %s in the local table", pool, ErrRouteConflict, sortedPrefixes(blocked)[0].Addr())
	}
	// Linux omits the IPv4 connected route for a host address or when
	// the network address is zero.
	if pool.Addr().Is4() && (pool.IsSingleIP() || pool.Addr().IsUnspecified()) {
		return nil
	}

	blocked := live.endpointConflicts(ctx, index, map[netip.Prefix]bool{pool: true}, covered, table, table.connectedMetric())
	if endpoint, ok := blocked[pool]; ok {
		return fmt.Errorf("address pool %s would install a %w to peer endpoint %s", pool, ErrRouteConflict, endpoint)
	}
	return nil
}

// PostUp can install an uplink exception or change the socket mark. Check the
// final path after those hooks and the automatic routing rules are in effect.
func (paths routeEndpoints) checkStartedPools(ctx context.Context, index int, addresses []netip.Prefix) error {
	for _, ep := range paths.endpoints {
		if err := paths.checkPoolEndpoint(ctx, index, addresses, ep); err != nil {
			return err
		}
	}
	return nil
}

func (paths routeEndpoints) checkPoolEndpoint(ctx context.Context, index int, addresses []netip.Prefix, ep netip.AddrPort) error {
	for _, gateway := range addresses {
		if !gateway.Contains(ep.Addr().WithZone("")) {
			continue
		}
		for _, path := range paths.socketEndpoints([]netip.AddrPort{ep}) {
			route, err := paths.endpointEgress(ctx, path)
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
