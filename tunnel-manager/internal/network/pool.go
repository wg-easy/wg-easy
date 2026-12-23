//go:build linux || simhost

package network

import (
	"context"
	"net/netip"
	"slices"
	"strings"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
)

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

// Assigning a gateway also installs its connected prefix in the main table,
// independently of the routing table configured for peer AllowedIPs.
func checkPoolRoutes(ctx context.Context, index int, addresses []netip.Prefix, paths routeEndpoints, forwardingMayChange bool, hookRoutes hookRouteChanges) error {
	paths.endpoints = paths.socketEndpoints(paths.endpoints)
	if err := paths.checkZones(ctx); err != nil {
		return err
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
		if err := checkCoveredPool(ctx, index, gateway, covered, forwardingMayChange, hookRoutes); err != nil {
			return err
		}
	}
	return nil
}

type liveRoute struct {
	index           int    // Outgoing interface common to all usable paths.
	removedWithLink bool   // Linux removes this route when unregistering the old link.
	nextHopID       uint32 // A compact nexthop-object route whose devices need a separate lookup.
	metric          uint32
	otherSocket     bool // Its TOS or source prefix excludes the initial UDP lookup.
	skipped         bool // A unicast lookup skips every surviving nexthop.
	sourceSpecific  bool
	direct          bool // Unicast through this link without a gateway.
	managed         bool // Matches every attribute of a route wg-easy installs.
	offTunnel       bool // Unicast or local delivery on another interface.
}

type routeSnapshot map[netip.Prefix][]liveRoute

func preferred(entries []liveRoute) (direct bool, metric uint32) {
	if len(entries) == 0 {
		return false, 0
	}
	metric = entries[0].metric
	direct = true
	for _, entry := range entries {
		switch {
		case entry.metric < metric:
			metric, direct = entry.metric, entry.direct
		case entry.metric == metric:
			direct = direct && entry.direct
		}
	}
	return direct, metric
}

// Compare a proposed prefix with the surviving uplink routes. Only consult
// the socket policy if a more-specific entry did not settle the lookup.
func (s routeSnapshot) blockedPrefixes(addr netip.Addr, scope int, wanted map[netip.Prefix]bool, proposedMetric uint32, protected func() int, blocked map[netip.Prefix]netip.Addr) {
	for bits := addr.BitLen(); bits >= 0; bits-- {
		prefix := netip.PrefixFrom(addr, bits).Masked()
		var metric uint32
		var found, offTunnel bool
		for _, route := range s[prefix] {
			if route.skipped {
				continue
			}
			protected := route.offTunnel && (scope == 0 || route.index == scope)
			if !found || route.metric < metric {
				found, metric, offTunnel = true, route.metric, protected
			} else if route.metric == metric {
				offTunnel = offTunnel && protected
			}
		}
		if offTunnel && metric < proposedMetric {
			break // The existing route wins even for this exact prefix.
		}
		if wanted[prefix] {
			if bits <= protected() {
				break
			}
			// Device dumps can list overlapping peer endpoints in any order.
			if previous := blocked[prefix]; !previous.IsValid() || addr.Less(previous) {
				blocked[prefix] = addr
			}
		}
		if offTunnel {
			break
		}
	}
}
