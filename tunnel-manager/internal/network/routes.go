package network

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"strconv"
	"strings"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

var ErrRouteConflict = errors.New("conflicting route")

var (
	defaultIPv4 = netip.PrefixFrom(netip.IPv4Unspecified(), 0)
	defaultIPv6 = netip.PrefixFrom(netip.IPv6Unspecified(), 0)
)

type routeTable struct {
	id   uint32
	ipv6 bool
}

// Linux drops link-bound routes when the link is deleted. Ownership only
// needs to live for the generation that successfully added each prefix.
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

type routePlan struct {
	learned       map[wgtypes.Key]netip.AddrPort // Routing-only endpoints inherited by a replacement link.
	passive       map[wgtypes.Key]bool
	pools         []netip.Prefix
	entries       routeState
	explicitSites map[netip.Prefix]bool
	table         tableSetting
	defaults      defaultRoutes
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

// A live update keeps the running default routes. After a partial peer write,
// only verified site prefixes can be added to them.
func (s tunnelConfig) desiredRoutes(table tableSetting, running *defaultRoutes, verified vpn.SourceOwners) (*routePlan, error) {
	desired := &routePlan{entries: make(routeState), table: table, explicitSites: s.explicitSites, pools: s.addresses, passive: make(map[wgtypes.Key]bool)}
	for _, peer := range s.peers {
		if peer.Endpoint == nil {
			if key, err := wgtypes.ParseKey(peer.PublicKey); err == nil {
				desired.passive[key] = true
			}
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

// restartMark checks the proposed gateway while the old generation is serving.
func (m *Manager) restartMark(r *state.HookRecord, s tunnelConfig, routes *routePlan) (uint32, error) {
	var mark uint32
	if base := m.configured[r.Name]; base.preUpMark != 0 && r.Env.MTU == s.MTU && r.Env.Table == s.RoutingTable &&
		r.Env.DisableIPv6 == s.DisableIPv6 && base.preUpFile == s.preUpFile() {
		mark = base.preUpMark
	}
	automatic := routes.defaults.automatic()
	if automatic == (policy.Families{}) {
		return mark, nil
	}
	gateway, _, err := automatic.Prepare(mark, s.DisableIPv6, r.Gateway, r.Index)
	if err != nil {
		return 0, err
	}
	return gateway.Mark, nil
}

// Install the default routes before activating their lookup rules. The socket
// mark is read after PreUp and device configuration on the verified link.
func (m *Manager) startRoutes(routes *routePlan, r *state.HookRecord, j *state.HookJournal) (pending, err error) {
	automatic := routes.defaults.automatic()
	if automatic == (policy.Families{}) {
		return m.syncRoutePlan(r.Name, routes, nil)
	}
	device, err := vpn.OpenDevice(m, r.Name)
	if err != nil {
		return nil, err
	}
	defer device.Release()
	gateway, rules, err := automatic.Prepare(uint32(device.FirewallMark), r.Env.DisableIPv6, nil, 0)
	if err != nil {
		return nil, err
	}
	if err := device.SetMark(gateway.Mark); err != nil {
		return nil, err
	}
	pending, err = m.syncRoutePlan(r.Name, routes, gateway)
	if err != nil {
		return pending, err
	}
	r.Gateway = gateway
	return pending, gateway.Install(m.lifetime(r.Name), r.Name, r.Index, uint16(device.ListenPort), rules, func() error { return j.Save(r, r.Phase) })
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
	endpoints                []netip.AddrPort
	listenPort, firewallMark int
	userspace                bool
}

func (m *Manager) deviceEndpoints(name string, device *vpn.DeviceStats) routeEndpoints {
	return routeEndpoints{
		endpoints: device.Endpoints(), listenPort: device.ListenPort, firewallMark: device.FirewallMark,
		userspace: m.tunnels[name].daemon != nil,
	}
}

// A replacement has no learned socket addresses until its peers contact it.
// Keep their last addresses for route checks until the device learns new ones.
func (m *Manager) routingStats(name string) (*vpn.DeviceStats, error) {
	device, err := m.deviceStats(name)
	if err != nil {
		return nil, err
	}
	m.active[name].inheritEndpoints(device)
	return device, nil
}

func (link managedLink) inheritEndpoints(device *vpn.DeviceStats) map[wgtypes.Key]netip.AddrPort {
	remaining := make(map[wgtypes.Key]netip.AddrPort)
	if len(link.learned) == 0 {
		return remaining
	}
	for i := range device.Peers {
		peer := &device.Peers[i]
		if addr, ok := link.learned[peer.PublicKey]; ok && peer.Endpoint == nil {
			peer.Endpoint = &addr
			remaining[peer.PublicKey] = addr
		}
	}
	return remaining
}

// An uplink exception can disappear between generations. Remember each passive
// endpoint covered by a proposed site or pool even while that exception exists.
func (p *routePlan) durableHints(peers []vpn.PeerStat) map[wgtypes.Key]netip.AddrPort {
	hints := make(map[wgtypes.Key]netip.AddrPort)
	for _, peer := range peers {
		if peer.Endpoint != nil && p.passive[peer.PublicKey] && p.coversEndpoint(peer.Endpoint.Addr().WithZone("")) {
			hints[peer.PublicKey] = *peer.Endpoint
		}
	}
	return hints
}

func (p *routePlan) coversEndpoint(addr netip.Addr) bool {
	for _, pool := range p.pools {
		if pool.Contains(addr) {
			return true
		}
	}
	prefixes := p.entries[routeTable{mainTable, addr.Is6()}]
	if len(prefixes) == 0 {
		return false
	}
	for bits := addr.BitLen(); bits > 0; bits-- {
		if prefixes[netip.PrefixFrom(addr, bits).Masked()] {
			return true
		}
	}
	return false
}

// The next startup may use a pool that was staged only in the database. Keep
// all passive endpoints across shutdown so that startup can check its own routes.
func (m *Manager) saveShutdownHints(name string, link managedLink) error {
	r := m.tunnels[name].record
	if r == nil || link.routePlan == nil || (len(link.routePlan.passive) == 0 && len(link.savedLearned) == 0) {
		return nil
	}
	device, err := m.routingStats(name)
	if err != nil {
		// If the device is already gone, teardown still uses the saved hints.
		slog.Warn("could not refresh endpoint hints before shutdown", "interface", name, "error", err)
		return nil
	}
	hints := make(map[wgtypes.Key]netip.AddrPort, len(link.savedLearned))
	maps.Copy(hints, link.savedLearned)
	for _, peer := range device.Peers {
		// A prepared restart may also need a currently configured endpoint.
		_, prepared := link.savedLearned[peer.PublicKey]
		if peer.Endpoint != nil && (prepared || link.routePlan.passive[peer.PublicKey]) {
			hints[peer.PublicKey] = *peer.Endpoint
		}
	}
	if maps.Equal(hints, link.savedLearned) {
		return nil
	}
	return m.rememberLearned(r, hints)
}

// MaintainRoutes follows roaming endpoints using the serving generation's route
// plan. Connected pool routes and gateway defaults alone need no periodic work.
func (m *Manager) MaintainRoutes(name string) error {
	link := m.active[name]
	r := m.tunnels[name].record
	if !link.watchSites || r == nil {
		return nil
	}
	return errors.Join(m.syncRoutePlan(name, link.routePlan, r.Gateway))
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
	entries, err := desired.routesFor(gateway)
	if err != nil {
		return nil, err
	}
	link, err := m.activeLink(name)
	if err != nil {
		return nil, err
	}
	var paths routeEndpoints
	current := m.active[name]
	var inherited, durable map[wgtypes.Key]netip.AddrPort
	// A site in the main table or a connected pool can capture a
	// peer's transport. A save can also remove the last inherited hint.
	checkSites := desired.table.id == mainTable && len(desired.entries) > 0
	if len(desired.passive) > 0 || len(current.learned) > 0 || checkSites {
		device, err := m.deviceStats(name)
		if err != nil {
			return nil, err
		}
		inherited = current.inheritEndpoints(device)
		durable = desired.durableHints(device.Peers)
		if checkSites {
			paths = m.deviceEndpoints(name, device)
		}
	}
	pending, err = desired.syncRoutes(link.Index, current.routes, entries, paths)
	if err != nil {
		return pending, err
	}
	// The kernel is already serving these routes, even if persisting their hints fails.
	maps.Copy(inherited, durable)
	current.learned, current.routePlan = inherited, desired
	current.watchSites = desired.table.id == mainTable && (pending != nil || current.routes.hasMainSite())
	if base, ok := m.configured[name]; ok {
		base.table = desired.table
		m.configured[name] = base
	}
	r := m.tunnels[name].record
	if r == nil {
		current.savedLearned = durable // Startup publishes these with its open journal.
	}
	m.active[name] = current
	if r != nil && !maps.Equal(durable, current.savedLearned) {
		return pending, m.rememberLearned(r, durable)
	}
	return pending, nil
}
