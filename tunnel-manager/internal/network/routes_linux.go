package network

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"sync"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"golang.org/x/sys/unix"
)

func (t routeTable) defaultPrefix() netip.Prefix {
	if t.ipv6 {
		return defaultIPv6
	}
	return defaultIPv4
}

func (t routeTable) family() uint8 {
	if t.ipv6 {
		return unix.AF_INET6
	}
	return unix.AF_INET
}

func (r routeState) sortedTables() []routeTable {
	return slices.SortedFunc(maps.Keys(r), func(a, b routeTable) int {
		return cmp.Or(cmp.Compare(a.id, b.id), cmp.Compare(a.family(), b.family()))
	})
}

// Keep route changes and reported conflicts in a stable order.
func sortedPrefixes[V any](routes map[netip.Prefix]V) []netip.Prefix {
	return slices.SortedFunc(maps.Keys(routes), func(a, b netip.Prefix) int {
		return cmp.Or(cmp.Compare(a.Bits(), b.Bits()), a.Addr().Compare(b.Addr()))
	})
}

func (t routeTable) scope() uint8 {
	if t.ipv6 {
		return unix.RT_SCOPE_UNIVERSE
	}
	return unix.RT_SCOPE_LINK
}

func (t routeTable) metric() uint32 {
	if t.ipv6 {
		return 1024
	}
	// Linux treats priority zero as a wildcard on IPv4 route deletion.
	return 1
}

func (t routeTable) connectedMetric() uint32 {
	if t.ipv6 {
		return 256 // Linux IP6_RT_PRIO_ADDRCONF.
	}
	return 0
}

// Send the prefix in its original family, including IPv4-mapped IPv6.
func (t routeTable) changeRoute(op, index int, prefix netip.Prefix) error {
	flags := unix.NLM_F_ACK
	if op == unix.RTM_NEWROUTE {
		flags |= unix.NLM_F_CREATE | unix.NLM_F_EXCL
	}
	req := nl.NewNetlinkRequest(op, flags)
	req.AddData(&nl.RtMsg{
		Family: t.family(), Dst_len: uint8(prefix.Bits()), Protocol: policy.RouteProtocol,
		Scope: t.scope(), Type: unix.RTN_UNICAST,
	})
	req.AddData(nl.NewRtAttr(unix.RTA_TABLE, nl.Uint32Attr(t.id)))
	req.AddData(nl.NewRtAttr(unix.RTA_DST, prefix.Addr().AsSlice()))
	req.AddData(nl.NewRtAttr(unix.RTA_OIF, nl.Uint32Attr(uint32(index))))
	req.AddData(nl.NewRtAttr(unix.RTA_PRIORITY, nl.Uint32Attr(t.metric())))
	if op == unix.RTM_DELROUTE && !t.ipv6 {
		// IPv4 compares only the metrics supplied in the delete request.
		// Our newly created direct routes have zero for each metric.
		metrics := nl.NewRtAttr(unix.RTA_METRICS, nil)
		for attr := 1; attr <= unix.RTAX_MAX; attr++ {
			if attr == unix.RTAX_CC_ALGO {
				metrics.AddRtAttr(attr, []byte{0}) // No congestion control override.
			} else {
				metrics.AddRtAttr(attr, nl.Uint32Attr(0))
			}
		}
		req.AddData(metrics)
	}
	_, err := req.Execute(unix.NETLINK_ROUTE, 0)
	return err
}

func (p *routePlan) syncRoutes(link *linkBatch, owned, desired routeState, paths routeEndpoints) (pending, err error) {
	// Remove routes from abandoned tables before installing in a new one.
	abandoned := slices.DeleteFunc(owned.sortedTables(), func(t routeTable) bool {
		_, keep := desired[t]
		return keep
	})
	var conflicts, failures []error
	for _, table := range append(abandoned, desired.sortedTables()...) {
		if owned[table] == nil {
			owned[table] = make(map[netip.Prefix]bool)
		}
		prefixes, keep := desired[table]
		pending, err := table.sync(link, owned[table], prefixes, p, paths)
		if !keep && len(owned[table]) == 0 {
			delete(owned, table)
		}
		conflicts = append(conflicts, pending)
		failures = append(failures, err)
		if link.err != nil {
			return errors.Join(conflicts...), errors.Join(failures...)
		}
	}
	return errors.Join(conflicts...), errors.Join(append(failures, link.verify())...)
}

// The admin panel shows each saved route that maintenance will retry.
type routeInstallConflict struct {
	prefix   netip.Prefix
	location string
}

func (e routeInstallConflict) Error() string {
	return fmt.Sprintf("Settings saved. Could not install %s because of a %s %s. Maintenance will retry.", e.prefix, ErrRouteConflict, e.location)
}

func (routeInstallConflict) Unwrap() error { return ErrRouteConflict }

func (m *Manager) filterServingRoutes(p *routePlan, r *state.HookRecord, verified vpn.SourceOwners) error {
	if p.table.id == 0 {
		return nil // Table=off only configures WireGuard's cryptokey routing.
	}
	entries, err := p.routesFor(r.Gateway)
	if err != nil {
		return err
	}
	link, err := m.linkBatch(r.Name)
	if err != nil {
		return err
	}
	serving := make(map[netip.Prefix]bool)
	for table, prefixes := range entries {
		live, err := table.readFor(link)
		if err != nil {
			return err
		}
		for prefix := range prefixes {
			match, routes := live.match(prefix, p.table.automatic)
			direct, _ := preferred(routes)
			if direct && (match == prefix || !p.explicitSites[prefix]) {
				serving[prefix] = true
			}
		}
	}
	maps.DeleteFunc(verified, func(prefix netip.Prefix, _ wgtypes.Key) bool { return !serving[prefix] })
	return link.verify()
}

func (t routeTable) readFor(link *linkBatch) (routeSnapshot, error) {
	live, err := t.read(link.index, false)
	if err != nil {
		return nil, err
	}
	return live, link.verify()
}

func (t routeTable) sync(link *linkBatch, owned, wanted map[netip.Prefix]bool, plan *routePlan, paths routeEndpoints) (pending, err error) {
	live, err := t.readFor(link)
	if err != nil {
		return nil, fmt.Errorf("read routing table %d: %w", t.id, err)
	}
	var conflicts []error
	if t.id == unix.RT_TABLE_MAIN && len(wanted) != 0 && len(paths.endpoints) != 0 {
		if blocked := live.siteEndpointConflicts(link.index, wanted, paths, t); len(blocked) != 0 {
			wanted = maps.Clone(wanted)
			for _, prefix := range sortedPrefixes(blocked) {
				delete(wanted, prefix)
				conflicts = append(conflicts, routeInstallConflict{prefix, "to peer endpoint " + blocked[prefix].String()})
			}
		}
	}
	failures := t.removeStaleRoutes(link, live, owned, wanted)
	if link.err != nil {
		return errors.Join(conflicts...), errors.Join(failures...)
	}
	pending, err = t.addRoutes(link, live, owned, wanted, plan, paths)
	return errors.Join(append(conflicts, pending)...), errors.Join(append(failures, err)...)
}

func (t routeTable) addRoutes(link *linkBatch, live routeSnapshot, owned, wanted map[netip.Prefix]bool, plan *routePlan, paths routeEndpoints) (pending, err error) {
	var added []netip.Prefix
	blocked := make(map[netip.Prefix]bool)
	var conflicts, failures []error
	for _, prefix := range sortedPrefixes(wanted) {
		match, entries := live.match(prefix, plan.table.automatic)
		viaTunnel, metric := preferred(entries)
		// Generated host routes can share the connected pool. Each explicit
		// site needs its own prefix in case a more specific uplink appears.
		if viaTunnel && (match == prefix || (!plan.explicitSites[prefix] && !owned[match])) {
			continue
		}
		// A host route can also appear between the snapshot and RouteAdd.
		if match == prefix && metric <= t.metric() {
			err = unix.EEXIST
		} else {
			if err := link.verify(); err != nil {
				return nil, errors.Join(append(failures, err)...)
			}
			err = t.changeRoute(unix.RTM_NEWROUTE, link.index, prefix)
		}
		switch {
		case err == nil:
			owned[prefix] = true
			added = append(added, prefix)
			live[prefix] = append(live[prefix], liveRoute{metric: t.metric(), direct: true, managed: true})
		case errors.Is(err, unix.EEXIST):
			blocked[prefix] = true
		default:
			failures = append(failures, fmt.Errorf("add %s in table %d: %w", prefix, t.id, err))
		}
	}
	if len(added) != 0 {
		// Exclusive adds can coexist with a concurrent route at another metric.
		// Check the winners in one dump and keep ownership of every successful add.
		current, err := t.readFor(link)
		if err != nil {
			failures = append(failures, fmt.Errorf("verify added routes in table %d: %w", t.id, err))
			if link.err == nil && t.id == mainTable && len(paths.endpoints) > 0 {
				remaining := maps.Clone(wanted)
				for _, prefix := range added {
					if slices.ContainsFunc(paths.endpoints, func(ep netip.AddrPort) bool { return prefix.Contains(ep.Addr().WithZone("")) }) {
						delete(remaining, prefix)
					}
				}
				failures = append(failures, t.removeStaleRoutes(link, live, owned, remaining)...)
			}
		} else {
			if t.id == unix.RT_TABLE_MAIN && len(paths.endpoints) > 0 {
				captured := current.siteEndpointConflicts(link.index, wanted, paths, t)
				if len(captured) > 0 {
					remaining := maps.Clone(wanted)
					for _, prefix := range sortedPrefixes(captured) {
						delete(remaining, prefix)
						conflicts = append(conflicts, routeInstallConflict{prefix, "to peer endpoint " + captured[prefix].String()})
					}
					failures = append(failures, t.removeStaleRoutes(link, current, owned, remaining)...)
				}
			}
			for _, prefix := range added {
				if direct, _ := preferred(current[prefix]); owned[prefix] && !direct {
					blocked[prefix] = true
				}
			}
		}
	}
	for _, prefix := range sortedPrefixes(blocked) {
		conflict := routeInstallConflict{prefix, fmt.Sprintf("in table %d", t.id)}
		if prefix.Bits() == 0 {
			// Automatic rules and numeric-table hooks can direct traffic here immediately.
			failures = append(failures, conflict)
		} else {
			conflicts = append(conflicts, conflict)
		}
	}
	return errors.Join(conflicts...), errors.Join(failures...)
}

func (t routeTable) removeStaleRoutes(link *linkBatch, live routeSnapshot, owned, wanted map[netip.Prefix]bool) []error {
	stale := make(map[netip.Prefix]bool)
	for prefix := range owned {
		entry := slices.IndexFunc(live[prefix], func(r liveRoute) bool { return r.managed })
		switch {
		case entry < 0:
			delete(owned, prefix) // A missing or replaced route is no longer ours.
		case !wanted[prefix]:
			stale[prefix] = true
		}
	}
	if len(stale) == 0 {
		return nil
	}
	// A route lookup returns only the winning entry. Subscribe before taking a
	// fresh dump so batch withdrawals can revalidate each prefix, including all
	// its competitors, without reading the whole table for every removal.
	var watch *nl.NetlinkSocket
	if len(stale) > 1 {
		group := uint(unix.RTNLGRP_IPV4_ROUTE)
		if t.ipv6 {
			group = unix.RTNLGRP_IPV6_ROUTE
		}
		watch, _ = nl.Subscribe(unix.NETLINK_ROUTE, group)
		if watch != nil {
			defer watch.Close()
		}
	}
	var failures []error
	var current routeSnapshot
	changed := make(map[netip.Prefix]bool)
	for _, prefix := range sortedPrefixes(stale) {
		if watch != nil && !t.collectRouteChanges(watch, link.index, changed) {
			watch = nil // Lost notifications: use a fresh dump before each delete.
		}
		if current == nil || watch == nil || changed[prefix] {
			clear(changed)
			var err error
			current, err = t.readFor(link)
			if err != nil {
				return append(failures, err)
			}
		}
		// Recheck attributes that the kernel cannot match during deletion,
		// such as the MTU of an IPv6 route.
		live[prefix] = current[prefix]
		entry := slices.IndexFunc(live[prefix], func(r liveRoute) bool { return r.managed })
		if entry < 0 {
			delete(owned, prefix)
			continue
		}
		if err := link.verify(); err != nil {
			return append(failures, err)
		}
		err := t.changeRoute(unix.RTM_DELROUTE, link.index, prefix)
		if errors.Is(err, unix.ESRCH) {
			current, readErr := t.readFor(link)
			if readErr != nil {
				failures = append(failures, readErr)
				if link.err != nil {
					return failures
				}
				continue
			}
			live[prefix] = current[prefix]
			if !slices.ContainsFunc(live[prefix], func(r liveRoute) bool { return r.managed }) {
				delete(owned, prefix)
				continue
			}
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("remove %s in table %d: %w", prefix, t.id, err))
			continue
		}
		delete(owned, prefix)
		live[prefix] = slices.Delete(live[prefix], entry, entry+1)
	}
	return failures
}

// Check defaults against the routes that survive deletion of the old link.
// A hook can put routes in any table, including ones wg-easy does not own.
func (p *routePlan) checkNumericDefaults(index int) error {
	var removedNexthops map[uint32]bool
	for _, table := range p.entries.sortedTables() {
		prefix := table.defaultPrefix()
		if !p.entries[table][prefix] {
			continue
		}
		live, err := table.read(index, false)
		if err != nil {
			return fmt.Errorf("read routing table %d: %w", table.id, err)
		}
		metric := table.metric()
		for _, entry := range live[prefix] {
			if entry.removedWithLink || entry.metric > metric {
				continue
			}
			if index != 0 && entry.nextHopID != 0 {
				if removedNexthops == nil {
					removedNexthops, err = nexthopsRemovedWithLink(index)
					if err != nil {
						return fmt.Errorf("read nexthops for table %d: %w", table.id, err)
					}
				}
				if removedNexthops[entry.nextHopID] {
					continue
				}
			}
			return fmt.Errorf("cannot restart with %s in table %d: %w at metric %d", prefix, table.id, ErrRouteConflict, entry.metric)
		}
	}
	return nil
}

// An earlier rule may currently protect a pool peer through the very table
// in which startup will install the peer routes. A previously empty table
// can also start winning ahead of the current socket lookup.
func (t routeTable) checkPoolEndpoints(index int, paths routeEndpoints, wanted map[netip.Prefix]bool) error {
	return t.visitNumericEndpoints(index, paths, wanted, t.metric(), func(ep netip.AddrPort, prefix netip.Prefix, certain bool) error {
		if certain {
			return fmt.Errorf("%w: %s in table %d would route pool peer endpoint %s through the tunnel", ErrRouteConflict, prefix, t.id, ep)
		}
		return nil
	})
}

func (t routeTable) visitNumericEndpoints(index int, paths routeEndpoints, wanted map[netip.Prefix]bool, metric uint32, visit func(netip.AddrPort, netip.Prefix, bool) error) error {
	live, err := t.readAfterTeardown(index, hookRouteChanges{}, true)
	if err != nil {
		return err
	}
	rules := sync.OnceValues(func() (policy.SocketRules, error) { return paths.departingGateway.SocketRules(t.ipv6) })
	for _, ep := range paths.endpoints {
		addr := paths.socketAddress(ep.Addr())
		if addr.Is6() != t.ipv6 {
			continue
		}
		scope, vrf, scopeErr := endpointScope(addr)
		if scope != 0 {
			continue // A socket bound to an external uplink cannot use the tunnel.
		}
		prefix := live.numericTunnelPrefix(addr.WithZone(""), wanted, metric)
		if !prefix.IsValid() {
			continue
		}
		// A regular lookup can return a cloned host route. Suppression
		// compares the prefix length of the actual FIB entry.
		route := paths.lookup(ep, unix.RTM_F_FIB_MATCH)
		lookups, err := rules()
		if err != nil {
			return err
		}
		socket := netip.AddrPortFrom(addr.WithZone(""), ep.Port())
		selectsBefore := func(current uint32) (bool, bool) {
			return lookups.SelectsBefore(t.id, current, route.prefixBits, prefix, socket, uint32(paths.firewallMark), uint16(paths.listenPort), vrf)
		}
		certain, possible := selectsBefore(route.table)
		// With merged IPv4 tries either main or local may own this lookup.
		if !t.ipv6 && route.table == mainTable && route.localDelivery {
			localCertain, localPossible := selectsBefore(unix.RT_TABLE_LOCAL)
			certain, possible = certain && localCertain, possible || localPossible
		}
		if possible {
			if err := visit(ep, prefix, certain && scopeErr == nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// Numeric tables use exact-prefix route installation. A surviving route at
// an equal or lower metric defers that site, and a longer prefix wins before
// Linux compares metrics.
func (s routeSnapshot) numericTunnelPrefix(addr netip.Addr, wanted map[netip.Prefix]bool, metric uint32) netip.Prefix {
	for bits := addr.BitLen(); bits >= 0; bits-- {
		prefix := netip.PrefixFrom(addr, bits).Masked()
		for _, route := range s[prefix] {
			// A matching IPv6 source prefix wins over an otherwise
			// identical destination-only route before metric comparison.
			if !route.otherSocket && (!wanted[prefix] || route.sourceSpecific || route.metric <= metric) {
				return netip.Prefix{}
			}
		}
		if wanted[prefix] {
			return prefix
		}
	}
	return netip.Prefix{}
}

type liveRoute struct {
	index           int    // Outgoing interface for a single-path route.
	removedWithLink bool   // Linux removes this route when unregistering the old link.
	nextHopID       uint32 // A compact nexthop-object route whose devices need a separate lookup.
	metric          uint32
	otherSocket     bool // Its TOS or source prefix excludes the initial UDP lookup.
	sourceSpecific  bool
	direct          bool // Unicast through this link without a gateway.
	managed         bool // Matches every attribute of a route wg-easy installs.
	offTunnel       bool // Unicast or local delivery on another interface.
}

type routeSnapshot map[netip.Prefix][]liveRoute

// Only surviving main-table routes can protect an endpoint across restart.
// Down hooks may withdraw uplink routes added by the departing up hooks.
func (t routeTable) readAfterTeardown(index int, hookRoutes hookRouteChanges, inspectHops bool) (routeSnapshot, error) {
	var poolNexthops nexthopDump
	if inspectHops {
		poolNexthops = sync.OnceValues(readNexthops)
	}
	live, err := t.readRoutes(index, true, poolNexthops)
	if err != nil {
		return nil, err
	}
	for prefix, entries := range live {
		live[prefix] = slices.DeleteFunc(entries, func(r liveRoute) bool {
			return r.removedWithLink || r.offTunnel && (hookRoutes.unknown || hookRoutes.changed[routePriority{prefix, r.metric}])
		})
	}
	return live, nil
}

func (s routeSnapshot) siteEndpointConflicts(index int, wanted map[netip.Prefix]bool, paths routeEndpoints, table routeTable) map[netip.Prefix]netip.Addr {
	paths.endpoints = paths.socketEndpoints(paths.endpoints)
	blocked := s.endpointConflicts(index, wanted, paths, table, table.metric())
	// A numeric default uses the operator's routing policy. Only ordinary
	// sites can be deferred while the tunnel is brought up or refreshed.
	delete(blocked, table.defaultPrefix())
	return blocked
}

// A main-table prefix can capture the encrypted transport unless a more-specific
// uplink route or an earlier policy lookup protects the endpoint. Recheck
// previously owned sites too, since the endpoint may have roamed.
func (s routeSnapshot) endpointConflicts(index int, wanted map[netip.Prefix]bool, paths routeEndpoints, table routeTable, proposedMetric uint32) map[netip.Prefix]netip.Addr {
	var watch *nl.NetlinkSocket
	watchPolicy := sync.OnceValue(func() bool {
		ruleGroup, routeGroup := uint(unix.RTNLGRP_IPV4_RULE), uint(unix.RTNLGRP_IPV4_ROUTE)
		if table.ipv6 {
			ruleGroup, routeGroup = unix.RTNLGRP_IPV6_RULE, unix.RTNLGRP_IPV6_ROUTE
		}
		var err error
		watch, err = nl.Subscribe(unix.NETLINK_ROUTE, ruleGroup, routeGroup)
		return err == nil
	})
	tables := make(map[uint32]routeSnapshot)
	earlyTables := make(map[uint32]map[uint32]bool)
	protectedBits := func(endpoint netip.AddrPort, scope int, vrf uint32) int {
		if paths.listenPort == 0 || scope < 0 || scope != 0 && scope == index || !watchPolicy() {
			return -1
		}
		if scope != 0 && table.id == unix.RT_TABLE_MAIN && s.hasScopedRoute(endpoint.Addr(), scope) {
			// A bound IPv6 lookup can fall back to a less-specific route
			// on its own interface when a site uses another device.
			route, err := paths.endpointEgress(endpoint)
			if err == nil && route.table == table.id && route.index == scope && route.unicast {
				return endpoint.Addr().BitLen()
			}
		}
		before, ok := earlyTables[vrf]
		if !ok {
			before = policy.TablesBefore(table.ipv6, table.id, vrf)
			earlyTables[vrf] = before
		}
		if len(before) == 0 {
			return -1
		}
		// FIB_MATCH returns the prefix and owning interface. An ordinary
		// local lookup can report lo even for the tunnel's own address.
		route := paths.lookup(endpoint, unix.RTM_F_FIB_MATCH)
		if (!route.unicast && !route.localDelivery) || route.index == 0 || route.index == index || scope != 0 && route.index != scope {
			return -1
		}
		bits := endpoint.Addr().BitLen()
		if !table.ipv6 && table.id == unix.RT_TABLE_MAIN && route.table == table.id && route.localDelivery {
			// Linux can merge the IPv4 local and main tries. A local lookup
			// then reports main and a more-specific site really can win.
			bits = route.prefixBits
			if route.metric >= proposedMetric {
				bits--
			}
			route.table = unix.RT_TABLE_LOCAL
		}
		if !before[route.table] {
			return -1
		}
		// A learned local source is absent from the device dump. An
		// overlapping source-specific route or mixed nexthops cannot prove
		// that the endpoint stays off the tunnel for that source.
		live, ok := tables[route.table]
		if !ok {
			var err error
			live, err = (routeTable{route.table, table.ipv6}).read(index, true)
			if err != nil {
				live = nil
			}
			tables[route.table] = live
		}
		if live.onlyOffTunnelRoutes(endpoint.Addr().WithZone("")) {
			return bits
		}
		return -1
	}

	blocked := make(map[netip.Prefix]netip.Addr)
	for _, endpoint := range paths.endpoints {
		if endpoint.Addr().Is6() != table.ipv6 {
			continue
		}
		addr := endpoint.Addr().WithZone("")
		scope, vrf, err := endpointScope(paths.socketAddress(endpoint.Addr()))
		if err != nil {
			scope = -1 // An unavailable scope cannot protect this endpoint.
		}
		protected := sync.OnceValue(func() int { return protectedBits(endpoint, scope, vrf) })
		for bits := addr.BitLen(); bits >= 0; bits-- {
			prefix := netip.PrefixFrom(addr, bits).Masked()
			entries := s[prefix]
			_, metric := preferred(entries)
			offTunnel := len(entries) != 0 && !slices.ContainsFunc(entries, func(r liveRoute) bool {
				return r.metric == metric && (!r.offTunnel || scope != 0 && r.index != scope)
			})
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
	if watch != nil {
		// Any rule or route notification (or lost notification) invalidates the proof,
		// including an order change reverted before the last endpoint lookup.
		var buf [1]byte
		_, _, err := unix.Recvfrom(watch.GetFd(), buf[:], unix.MSG_DONTWAIT)
		watch.Close()
		if !errors.Is(err, unix.EAGAIN) {
			paths.listenPort = 0
			return s.endpointConflicts(index, wanted, paths, table, proposedMetric)
		}
	}
	return blocked
}

func (s routeSnapshot) hasScopedRoute(addr netip.Addr, index int) bool {
	addr = addr.WithZone("")
	for bits := addr.BitLen(); bits >= 0; bits-- {
		for _, route := range s[netip.PrefixFrom(addr, bits).Masked()] {
			if route.offTunnel && route.index == index {
				return true
			}
		}
	}
	return false
}

// Every matching prefix must stay off the tunnel, including less-specific
// routes that could match a learned endpoint's local source address.
func (s routeSnapshot) onlyOffTunnelRoutes(addr netip.Addr) bool {
	found := false
	for bits := addr.BitLen(); bits >= 0; bits-- {
		prefix := netip.PrefixFrom(addr, bits).Masked()
		for _, route := range s[prefix] {
			if !route.offTunnel {
				return false
			}
			found = true
		}
	}
	return found
}

// A fresh device has no learned endpoints. Keep the serving link when losing
// one would let a connected prefix or a main-table site capture its transport.
func (p *routePlan) checkLearnedRoutes(r *state.HookRecord, s tunnelConfig, paths routeEndpoints, livePeers []vpn.PeerStat, hookRoutes hookRouteChanges) error {
	keys := make(map[wgtypes.Key]bool)
	for _, peer := range s.peers {
		if peer.Endpoint == nil || *peer.Endpoint == "" {
			if key, err := wgtypes.ParseKey(peer.PublicKey); err == nil {
				keys[key] = true
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	for _, peer := range livePeers {
		if peer.Endpoint != nil && keys[peer.PublicKey] {
			if p.learned == nil {
				p.learned = make(map[wgtypes.Key]netip.AddrPort)
			}
			p.learned[peer.PublicKey] = *peer.Endpoint
		}
	}
	for _, endpoint := range p.learned {
		paths.endpoints = append(paths.endpoints, endpoint)
	}
	if len(paths.endpoints) == 0 {
		return nil
	}
	if err := s.checkReplacementPools(r, paths, hookRoutes); err != nil {
		return err
	}
	hasHooks := s.hasRestartHooks(r)
	paths = paths.beforeRestart(hasHooks)
	if !hasHooks {
		hookRoutes = hookRouteChanges{}
	}
	for _, table := range p.entries.sortedTables() {
		if table.id != unix.RT_TABLE_MAIN {
			continue
		}
		live, err := table.readAfterTeardown(r.Index, hookRoutes, false)
		if err != nil {
			return err
		}
		blocked := live.siteEndpointConflicts(r.Index, p.entries[table], paths, table)
		if len(blocked) != 0 {
			prefix := sortedPrefixes(blocked)[0]
			return fmt.Errorf("restart would forget learned peer endpoint %s and install a %w for %s. Set the peer's server endpoint or add a more-specific uplink route", blocked[prefix], ErrRouteConflict, prefix)
		}
	}
	return nil
}

func (s routeSnapshot) match(prefix netip.Prefix, automatic bool) (netip.Prefix, []liveRoute) {
	if entries := s[prefix]; len(entries) > 0 {
		return prefix, entries
	}
	if automatic {
		// Default routes never cover a site prefix.
		for bits := prefix.Bits() - 1; bits > 0; bits-- {
			parent := netip.PrefixFrom(prefix.Addr(), bits).Masked()
			if entries := s[parent]; len(entries) > 0 {
				return parent, entries
			}
		}
	}
	return netip.Prefix{}, nil
}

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
