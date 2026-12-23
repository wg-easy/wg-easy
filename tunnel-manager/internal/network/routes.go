package network

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

var ErrRouteConflict = policy.ErrRouteConflict

var (
	defaultIPv4 = netip.PrefixFrom(netip.IPv4Unspecified(), 0)
	defaultIPv6 = netip.PrefixFrom(netip.IPv6Unspecified(), 0)
)

type routeTable struct {
	id   uint32
	ipv6 bool
}

// Linux drops link-bound routes when the link is deleted. In a generation's
// ownership map a false entry awaits confirmation after a lost add ACK.
type routeState map[routeTable]map[netip.Prefix]bool

// The zero value disables routing. In auto mode sites use the main table
// and the gateway allocates a separate table for each tunnel's defaults.
type tableSetting struct {
	id        uint32
	automatic bool
}

const mainTable = 254 // Linux RT_TABLE_MAIN.

func parseRoutingTable(setting string) (tableSetting, error) {
	switch setting {
	case "off":
		return tableSetting{}, nil
	case "auto":
		return tableSetting{id: mainTable, automatic: true}, nil
	}
	// Match iproute2's numeric table syntax, including leading-zero octal.
	base := 10
	if strings.HasPrefix(setting, "0") {
		base = 8
	}
	id, err := strconv.ParseUint(setting, base, 32)
	if err != nil {
		return tableSetting{}, fmt.Errorf("invalid routing table %q", setting)
	}
	return tableSetting{id: cmp.Or(uint32(id), mainTable)}, nil
}

func (t tableSetting) spelling(saved, recorded string) string {
	for _, value := range []string{saved, recorded} {
		if parsed, err := parseRoutingTable(value); err == nil && parsed == t {
			return value
		}
	}
	switch {
	case t.automatic:
		return "auto"
	case t.id == 0:
		return "off"
	default:
		return strconv.FormatUint(uint64(t.id), 10)
	}
}

type routePlan struct {
	learned             map[wgtypes.Key]netip.AddrPort // Routing-only endpoints inherited by a replacement link.
	passive             map[wgtypes.Key]bool
	configuredEndpoints map[wgtypes.Key]string // Saved endpoint spelling, independent of DNS and roaming.
	entries             routeState
	explicitSites       map[netip.Prefix]bool
	table               tableSetting
	defaults            defaultRoutes
}

// Compare the effective defaults across saves while preserving the original
// table spelling in hook records and exports.
type defaultRoutes struct {
	table    tableSetting
	families policy.Families
}

func (d defaultRoutes) automatic() policy.Families {
	if d.table.automatic {
		return d.families
	}
	return policy.Families{}
}

func (s tunnelConfig) routePlan() (*routePlan, error) {
	table, err := parseRoutingTable(s.RoutingTable)
	var routes *routePlan
	if err == nil {
		routes, err = s.desiredRoutes(table, nil, nil)
	}
	if err != nil {
		return nil, err
	}
	if s.DisableIPv6 && routes.defaults.automatic().IPv6 {
		return nil, errors.New("IPv6 automatic default requested with IPv6 disabled")
	}
	return routes, nil
}

// A live update keeps the running default routes. After a partial peer write,
// only verified site prefixes can be added to them.
func (s tunnelConfig) desiredRoutes(table tableSetting, running *defaultRoutes, verified vpn.SourceOwners) (*routePlan, error) {
	desired := &routePlan{
		entries: make(routeState), table: table, explicitSites: s.explicitSites,
		passive: make(map[wgtypes.Key]bool), configuredEndpoints: make(map[wgtypes.Key]string),
	}
	for _, peer := range s.peers {
		key, err := wgtypes.ParseKey(peer.PublicKey)
		if err != nil {
			continue
		}
		if peer.Endpoint == nil {
			desired.passive[key] = true
		} else {
			desired.configuredEndpoints[key] = *peer.Endpoint
		}
	}
	if table.id == 0 {
		return desired, nil
	}
	if running != nil {
		if running.families.IPv4 {
			desired.addPrefix(defaultIPv4)
		}
		if running.families.IPv6 {
			desired.addPrefix(defaultIPv6)
		}
	}
	for _, peer := range s.peers {
		var allowed func(netip.Prefix) bool
		if verified != nil {
			allowed = verified.ForPeer(peer.PublicKey)
		}
		for _, prefix := range peer.AllowedIPs {
			if running != nil && prefix.Bits() == 0 {
				continue
			}
			if allowed != nil && !allowed(prefix) {
				continue
			}
			if !prefix.IsValid() {
				return nil, errors.New("invalid route prefix")
			}
			desired.addPrefix(prefix)
		}
	}
	return desired, nil
}

func (p *routePlan) addPrefix(prefix netip.Prefix) {
	if prefix.Bits() == 0 {
		p.defaults.table = p.table
		if prefix.Addr().Is4() {
			p.defaults.families.IPv4 = true
		} else {
			p.defaults.families.IPv6 = true
		}
		if p.table.automatic {
			return // The gateway selects the table after PreUp.
		}
	}
	key := routeTable{p.table.id, prefix.Addr().Is6()}
	if p.entries[key] == nil {
		p.entries[key] = make(map[netip.Prefix]bool)
	}
	p.entries[key][prefix] = true
}

// The gateway table belongs to the running link. Keep it out of the saved
// plan, which can be applied again after hooks or to a replacement link.
func (p *routePlan) routesFor(gateway *policy.Gateway) (routeState, error) {
	var installed policy.Families
	if gateway != nil {
		installed = gateway.Families
	}
	automatic := p.defaults.automatic()
	if automatic != installed {
		return nil, errors.New("use tunnel.start to change automatic default route families")
	}
	if automatic == (policy.Families{}) {
		return p.entries, nil
	}
	entries := maps.Clone(p.entries)
	if automatic.IPv4 {
		entries[routeTable{gateway.Table, false}] = map[netip.Prefix]bool{defaultIPv4: true}
	}
	if automatic.IPv6 {
		entries[routeTable{gateway.Table, true}] = map[netip.Prefix]bool{defaultIPv6: true}
	}
	return entries, nil
}

// Route lookups in both families share the peer endpoints and UDP socket selectors.
type routeEndpoints struct {
	replacementRoutes        *routePlan // Routes the proposed generation will add after assigning its pools.
	departingGateway         *policy.Gateway
	departingIndex           int    // Only a replacement preflight can lose the endpoint's zone.
	futureInterface          string // A cold check can precede creation of a named endpoint zone.
	noLowerBroadcast         bool
	endpoints                []netip.AddrPort
	listenPort, firewallMark int
	userspace                bool
}

func (m *Manager) deviceEndpoints(name string, device *vpn.DeviceStats) routeEndpoints {
	return routeEndpoints{
		endpoints: device.Endpoints(), listenPort: device.ListenPort, firewallMark: device.FirewallMark,
		userspace: m.generation(name).runtime.daemon != nil,
	}
}

// A replacement has no learned socket addresses until its peers contact it.
// Keep their last addresses for route checks until the device learns new ones.
func (m *Manager) routingStats(ctx context.Context, name string) (*vpn.DeviceStats, error) {
	device, err := m.readDeviceStats(ctx, name)
	if err != nil {
		return nil, err
	}
	inheritEndpoints(device, m.generation(name).link.learned)
	return device, nil
}

func inheritEndpoints(device *vpn.DeviceStats, learned map[wgtypes.Key]netip.AddrPort) {
	if len(learned) == 0 {
		return
	}
	for i := range device.Peers {
		peer := &device.Peers[i]
		if addr, ok := learned[peer.PublicKey]; ok && peer.Endpoint == nil {
			peer.Endpoint = &addr
		}
	}
}

// A future startup may use a different pool or site. Retain the last transport
// for every passive peer until it is removed or gets a configured endpoint.
func (link *managedLink) retainPassiveHints(peers []vpn.PeerStat) {
	if link.routePlan != nil {
		link.learned = durableHints(peers, nil, link.routePlan.isPassive)
	}
}

func (p *routePlan) isPassive(key wgtypes.Key) bool { return p.passive[key] }

func durableHints(peers []vpn.PeerStat, fallback map[wgtypes.Key]netip.AddrPort, keep func(wgtypes.Key) bool) map[wgtypes.Key]netip.AddrPort {
	hints := make(map[wgtypes.Key]netip.AddrPort)
	for _, peer := range peers {
		if !keep(peer.PublicKey) {
			continue
		}
		if peer.Endpoint != nil {
			hints[peer.PublicKey] = *peer.Endpoint
		} else if addr, ok := fallback[peer.PublicKey]; ok {
			hints[peer.PublicKey] = addr
		}
	}
	return hints
}

func (m *Manager) updateLearned(name string, peers []vpn.PeerStat) error {
	g := m.generation(name)
	link := &g.link
	link.learned = durableHints(peers, link.learned, link.routePlan.isPassive)
	if g.runtime.record == nil {
		link.savedLearned = link.learned // Startup publishes these with its open journal.
		return nil
	}
	if link.hintsSaved(link.learned) {
		return nil
	}
	return m.rememberLearned(g.runtime.record, link.learned, peers)
}

// A hook or previous withdrawal can remove a peer. An access write may
// recreate the same key without its endpoint, so check presence before the
// write. Roaming and DNS changes never invalidate a configured address.
func (link *managedLink) retainEndpointPolicy(peers []wgtypes.Peer) {
	p := link.routePlan
	if p == nil {
		return
	}
	present := make(map[wgtypes.Key]bool, len(peers))
	for _, peer := range peers {
		present[peer.PublicKey] = peer.Endpoint != nil
	}
	maps.DeleteFunc(p.configuredEndpoints, func(key wgtypes.Key, _ string) bool {
		return !present[key]
	})
	for key := range p.passive {
		if _, ok := present[key]; !ok {
			// A prior withdrawal still needs to retire any repaired hint.
			delete(p.passive, key)
			link.hintsUncertain = true
		}
	}
}

// Access-only updates leave configured endpoints in place on retained peers.
// Forget a removed peer's endpoint intent before its key can be reused.
func (p *routePlan) observeConfiguredEndpoints(peers []wgtypes.Peer) map[wgtypes.Key]*string {
	if p == nil || len(p.configuredEndpoints) == 0 {
		return nil
	}
	endpoints := make(map[wgtypes.Key]*string, len(p.configuredEndpoints))
	for _, peer := range peers {
		if _, ok := p.configuredEndpoints[peer.PublicKey]; ok && peer.Endpoint != nil {
			endpoints[peer.PublicKey] = new(peer.Endpoint.String())
		}
	}
	for key := range p.configuredEndpoints {
		if endpoints[key] == nil {
			delete(p.configuredEndpoints, key)
		}
	}
	return endpoints
}

// Leave the shutdown window available for down hooks and daemon exit.
const shutdownHintTimeout = 250 * time.Millisecond

// Keep a configured endpoint only when a prepared replacement needs it.
// An earlier save can still contain an observation pending retirement.
func (link *managedLink) keepShutdownHint(key wgtypes.Key) bool {
	_, prepared := link.savedLearned[key]
	return link.routePlan == nil || link.routePlan.passive[key] || prepared && !link.hintsUncertain
}

// The next startup may use a pool that was staged only in the database. Keep
// all passive endpoints across shutdown so that startup can check its own routes.
func (m *Manager) saveShutdownHints(name string, link managedLink) error {
	r := m.generation(name).runtime.record
	// Teardown snapshots unpublished grants immediately before withdrawal.
	if r == nil || hasUnpublishedGrants(r) || link.routePlan == nil || (len(link.routePlan.passive) == 0 && link.hintsSaved(nil)) {
		return nil
	}
	ctx, cancel := context.WithTimeout(m.sessionContext, shutdownHintTimeout)
	defer cancel()
	device, err := m.readDeviceStats(ctx, name)
	if err != nil {
		// If the device is already gone, teardown still uses the saved hints.
		slog.Warn("could not refresh endpoint hints before shutdown", "interface", name, "error", err)
		return nil
	}
	// A repaired snapshot can differ from the last successful save even
	// when the live endpoints match the cache, including after withdrawal.
	hints := durableHints(device.Peers, link.learned, link.keepShutdownHint)
	return m.rememberLearned(r, hints, device.Peers)
}

func (routes routeState) hasMainSite() bool {
	for table, prefixes := range routes {
		if table.id == mainTable {
			for prefix := range prefixes {
				if prefix.Bits() > 0 {
					return true
				}
			}
		}
	}
	return false
}

// Startup can defer site conflicts. Live callers report them together with any other errors.
func (m *Manager) syncRoutePlan(name string, desired *routePlan, gateway *policy.Gateway) (pending, err error) {
	return m.syncRoutePlanWithStats(name, desired, gateway, nil)
}

func (m *Manager) syncRoutePlanWithStats(name string, desired *routePlan, gateway *policy.Gateway, device *vpn.DeviceStats) (pending, err error) {
	entries, err := desired.routesFor(gateway)
	if err != nil {
		return nil, err
	}
	link, err := m.linkBatch(name)
	if err != nil {
		return nil, err
	}
	var paths routeEndpoints
	g := m.generation(name)
	current := &g.link
	var peers []vpn.PeerStat
	// A site in the main table or a connected pool can capture a
	// peer's transport. A save can also remove the last inherited hint.
	checkSites := desired.table.id == mainTable && len(desired.entries) > 0
	if len(desired.passive) > 0 || len(current.learned) > 0 || checkSites {
		if device == nil {
			device, err = m.deviceStats(name)
			if err != nil {
				return nil, err
			}
		}
		peers = device.Peers
	}
	// A silent peer can have a repaired hint that is not in the cache yet.
	if prior := current.routePlan; prior != nil && prior != desired {
		for key := range prior.passive {
			if !desired.passive[key] {
				current.hintsUncertain = true
				break
			}
		}
	}
	current.routePlan = desired
	hintErr := m.updateLearned(name, peers)
	if checkSites {
		inheritEndpoints(device, current.learned)
		paths = m.deviceEndpoints(name, device)
	}
	pending, err = desired.syncRoutes(link, current.routes, entries, paths)
	// Peer changes have taken effect. Even a failed route batch can leave
	// some of their sites installed. Maintenance must follow this plan.
	current.watchSites = err != nil || desired.table.id == mainTable && (pending != nil || len(desired.explicitSites) > 0 || current.routes.hasMainSite())
	if err != nil {
		return pending, errors.Join(err, hintErr)
	}
	// The kernel is already serving these routes, even if persisting their hints fails.
	if g.runtime.record != nil {
		// During activation the baseline may still belong to a pending restoration.
		g.base.table = desired.table
	}
	return pending, hintErr
}

// A hook or peer roam can change the path after the initial installation.
func (x *startup) reconcileRoutes(device *vpn.DeviceStats) error {
	paths := x.m.deviceEndpoints(x.name, device)
	// Keep the observation even when a pool conflict rolls back startup.
	if hints := durableHints(device.Peers, nil, x.routes.isPassive); len(hints) > 0 {
		if err := saveLearned(x.journal, x.record, hints); err != nil {
			return err
		}
	}
	if len(x.deferred) > 0 {
		if err := checkPoolRoutes(x.ctx, x.record.Index, x.deferred, paths, false, hookRouteChanges{}); err != nil {
			return err
		}
		if err := x.m.EnsureAddresses(x.name, x.deferred); err != nil {
			return err
		}
	}
	var err error
	x.pendingRoutes, err = x.m.syncRoutePlanWithStats(x.name, x.routes, x.record.Gateway, device)
	if err != nil {
		return err
	}
	return paths.checkStartedPools(x.ctx, x.record.Index, x.next.addresses)
}
