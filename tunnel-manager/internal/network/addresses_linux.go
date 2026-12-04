package network

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"golang.org/x/sys/unix"
)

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
	link := &netlink.Device{Index: index}
	addresses, err := netlink.AddrList(link, family)
	if err != nil {
		return err
	}
	for _, address := range addresses {
		if address.Peer == nil && address.IPNet != nil && iputil.PrefixFromIPNet(*address.IPNet) == prefix {
			return nil
		}
	}
	return unix.EEXIST
}

// Read the broadcast routes Linux installed for existing IPv4 addresses.
// A kernel with backported unicast support need not match its release number.
func installsLowerBroadcast() (bool, error) {
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: unix.RT_TABLE_LOCAL, Type: unix.RTN_BROADCAST, Protocol: unix.RTPROT_KERNEL}, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_TYPE|netlink.RT_FILTER_PROTOCOL)
	if err != nil {
		return false, err
	}
	type destination struct {
		index int
		ip    netip.Addr
	}
	broadcast := make(map[destination]bool)
	for _, route := range routes {
		if route.Dst != nil {
			broadcast[destination{route.LinkIndex, iputil.PrefixFromIPNet(*route.Dst).Addr()}] = true
		}
	}
	addresses, err := netlink.AddrList(nil, netlink.FAMILY_V4)
	if err != nil {
		return false, err
	}
	explicit := make(map[destination]bool)
	for _, addr := range addresses {
		if ip := addr.Broadcast.To4(); ip != nil {
			explicit[destination{addr.LinkIndex, netip.AddrFrom4([4]byte(ip))}] = true
		}
	}
	observed := false
	for _, addr := range addresses {
		if addr.IPNet == nil || addr.Peer != nil || addr.Flags&(unix.IFA_F_SECONDARY|unix.IFA_F_NOPREFIXROUTE) != 0 {
			continue
		}
		prefix := iputil.PrefixFromIPNet(*addr.IPNet)
		base := prefix.Masked().Addr()
		if prefix.Bits() >= 31 || base.IsUnspecified() || prefix.Addr() == base || explicit[destination{addr.LinkIndex, base}] {
			continue
		}
		if broadcast[destination{addr.LinkIndex, base}] {
			return true, nil
		}
		if broadcast[destination{addr.LinkIndex, upperBroadcast(prefix)}] {
			observed = true
		}
	}
	// Without a representative subnet, keep the serving link on ambiguity.
	return !observed, nil
}

func upperBroadcast(prefix netip.Prefix) netip.Addr {
	ip := prefix.Masked().Addr().As4()
	binary.BigEndian.PutUint32(ip[:], binary.BigEndian.Uint32(ip[:])|(^uint32(0)>>prefix.Bits()))
	return netip.AddrFrom4(ip)
}

// Linux installs the gateway in table local. Larger IPv4 subnets also get a
// directed broadcast. IPv6 routers join the subnet-router anycast address.
func poolLocalRoutes(gateway netip.Prefix, covered []netip.AddrPort, forwardingMayChange bool) (map[netip.Prefix]bool, error) {
	addr, base := gateway.Addr(), gateway.Masked().Addr()
	hostBits := addr.BitLen()
	prefixes := map[netip.Prefix]bool{netip.PrefixFrom(addr, hostBits): true}
	if base.IsUnspecified() {
		return prefixes, nil
	}
	if addr.Is4() && gateway.Bits() < 31 {
		prefixes[netip.PrefixFrom(upperBroadcast(gateway), hostBits)] = true
		if slices.ContainsFunc(covered, func(ep netip.AddrPort) bool { return ep.Addr() == base }) {
			lower, err := installsLowerBroadcast()
			if err != nil {
				return nil, err
			}
			if lower {
				prefixes[netip.PrefixFrom(base, hostBits)] = true
			}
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
	for _, ep := range paths.endpoints {
		if zone := paths.socketAddress(ep.Addr()).Zone(); zone != "" {
			scope, err := iputil.ZoneIndex(zone)
			if err != nil {
				return err
			}
			if int(scope) == index {
				return fmt.Errorf("peer endpoint %s uses the departing interface: %w", ep, ErrRouteConflict)
			}
			if _, err := netlink.LinkByIndex(int(scope)); err != nil {
				return fmt.Errorf("peer endpoint %s has an unavailable zone: %w", ep, err)
			}
		}
	}
	for _, gateway := range addresses {
		pool := gateway.Masked()
		covered := paths
		covered.endpoints = nil
		for _, ep := range paths.endpoints {
			// A scoped link-local lookup is bound to the surviving interface
			// verified above, even when both links have the same pool metric.
			if ep.Addr().IsLinkLocalUnicast() && ep.Addr().Zone() != "" {
				continue
			}
			if pool.Contains(ep.Addr().WithZone("")) {
				covered.endpoints = append(covered.endpoints, ep)
			}
		}
		if len(covered.endpoints) == 0 {
			continue
		}
		localRoutes, err := poolLocalRoutes(gateway, covered.endpoints, forwardingMayChange)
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
			continue
		}
		table := routeTable{unix.RT_TABLE_MAIN, pool.Addr().Is6()}
		live, err := table.read(index, true)
		if err != nil {
			return err
		}
		for prefix, entries := range live {
			live[prefix] = slices.DeleteFunc(entries, func(r liveRoute) bool {
				return r.removedWithLink || r.offTunnel && (hookRoutes.unknown || hookRoutes.changed[routePriority{prefix, r.metric}])
			})
		}
		var metric uint32
		if table.ipv6 {
			metric = 256 // Linux IP6_RT_PRIO_ADDRCONF.
		}
		blocked := live.endpointConflicts(index, map[netip.Prefix]bool{pool: true}, covered, table, metric)
		if endpoint, ok := blocked[pool]; ok {
			return fmt.Errorf("address pool %s would install a %w to peer endpoint %s", pool, ErrRouteConflict, endpoint)
		}
	}
	return nil
}

// PostUp can install an uplink exception or change the socket mark. Check the
// final path after those hooks and the automatic routing rules are in effect.
func (m *Manager) checkStartedPools(name string, addresses []netip.Prefix) error {
	device, err := m.routingStats(name)
	if err != nil {
		return err
	}
	paths := m.deviceEndpoints(name, device)
	for _, ep := range paths.endpoints {
		if err := paths.checkPoolEndpoint(m.active[name].index, addresses, ep); err != nil {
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
		route := paths.lookup(ep, 0)
		if route.localDelivery && route.index != index {
			// A local or anycast lookup can report lo. FIB_MATCH
			// identifies the interface that owns the selected route.
			if fib := paths.lookup(ep, unix.RTM_F_FIB_MATCH); fib.index != 0 {
				route = fib
			}
		}
		if route.index == index {
			return fmt.Errorf("address pool %s installed a %w to peer endpoint %s", gateway.Masked(), ErrRouteConflict, ep)
		}
	}
	return nil
}
