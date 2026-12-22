package network

import (
	"errors"
	"net/netip"
	"slices"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Only a generation change may replace the listener, uplink and pools.
// UIPort supplies a hook template argument and can change independently.
func (s Settings) stagesNetwork(base configuredTunnel) bool {
	if base.network == nil || s.Network == nil || s.Device == nil {
		return false
	}
	proposed := *s.Network
	proposed.UIPort = base.network.UIPort
	return s.Device.ListenPort != base.port || proposed != *base.network
}

// Initial activation uses the saved settings. While serving, only the private
// key and compatible transport changes may reach the device.
func (s Settings) deviceFor(base configuredTunnel) (*NetworkSettings, *vpn.DeviceSettings) {
	if base.network == nil {
		return s.Network, new(*s.Device)
	}
	return base.network, &vpn.DeviceSettings{
		PrivateKey: s.Device.PrivateKey, ListenPort: base.port, Amnezia: s.Device.Amnezia,
	}
}

// The live projection carries the saved export but only the serving network's
// grants. A route error cannot prevent using those grants for withdrawal.
type savePlan struct {
	live     tunnelConfig
	routes   *routePlan
	routeErr error
	pending  error
}

var errRetiredGrant = errors.New("a saved client still requests a key pending removal")

// A partial rotation can leave an older key claimed by a different client.
// Reject the conflicting grant before any live or access-only write.
func (a attempt) planSave(input savedSettings) (savePlan, error) {
	if a.revoked != nil {
		for _, client := range input.Clients {
			if key, err := wgtypes.ParseKey(client.PublicKey); err == nil && a.revoked[key] {
				return savePlan{}, errRetiredGrant
			}
		}
	}
	saved, err := input.parseConfig()
	if err != nil {
		return savePlan{}, err
	}
	// A retry after an inconclusive observation requests fresh grants
	// before it can prepare the replacement.
	replacing := a.operation == access && (a.Intent == restart || a.Intent == boot)
	return a.m.planUpdate(a.reconciliation, saved, replacing)
}

// A failed observation is not evidence that an operator default is
// absent. Retry on the live generation before planning a table change.
func (m *Manager) planUpdate(request reconciliation, saved tunnelConfig, replacing bool) (plan savePlan, err error) {
	// A failed observation can bypass the serving write entirely. Enforce
	// expirations even when the planner cannot safely project the grants.
	defer func() {
		if err != nil {
			err = errors.Join(err, m.checkServingGrants(request.Name, saved, request.revoked))
		}
	}()
	g := m.generation(request.Name)
	if r := g.runtime.record; r != nil && g.base.table.id == 0 && saved.RoutingTable != "off" &&
		(saved.explicitSites[defaultIPv4] || saved.explicitSites[defaultIPv6]) {
		// An owned down link still holds the operator's grants. Read
		// them for replacement or rebuild without assuming readiness.
		if _, err := m.observeDefaults(r, replacing || g.base.rebuild); err != nil {
			return savePlan{}, err
		}
	}
	plan, err = g.planUpdate(request.Name, saved)
	// Even a rejected restart can be the first observation of a changed
	// gateway. A later grant read can be a restricted fallback.
	if e := request.current; e != nil && e.step.input() != requestGrants && err == nil && plan.routeErr == nil {
		e.defaultsPending = new(plan.pending == ErrPendingDefaultRoutes)
	}
	return plan, err
}

func (g *generation) planUpdate(name string, saved tunnelConfig) (savePlan, error) {
	base := g.base
	current, err := saved.forGeneration(name, base)
	if err != nil {
		return savePlan{}, err
	}
	u := savePlan{}
	u.routes, u.routeErr = current.routePlan()
	if u.routeErr == nil && u.routes.defaults != base.defaults {
		// A gateway switch within an existing family and table is live.
		// Other gateway changes leave ordinary sites on the serving table.
		u.pending = ErrPendingDefaultRoutes
		u.routes, u.routeErr = current.desiredRoutes(base.table, &base.defaults, nil)
	}
	table := base.table
	if u.routeErr == nil {
		table = u.routes.table
	}
	u.live = current.servingGrants(base, table)
	return u, nil
}

func withTransportReset(pending error) error {
	if pending == ErrPendingDefaultRoutes {
		return errPendingBoth
	}
	return ErrPendingTransport
}

// A withdrawal cannot apply the device key or endpoint policy. Compare
// with the last full configuration even if the first SQLite read already
// contains the edit. A removed peer has no endpoint left to update.
func (u savePlan) needsDeviceUpdate(g *generation) bool {
	running := g.link.routePlan
	if running == nil || u.live.keyDigest() != g.base.keyDigest {
		return true
	}
	for key, endpoint := range u.routes.configuredEndpoints {
		if previous, ok := running.configuredEndpoints[key]; !ok || previous != endpoint {
			return true
		}
	}
	for key := range u.routes.passive {
		if !running.passive[key] {
			return true
		}
	}
	return false
}

// Access reconciliation can change peer keys, source ownership and
// filtering. It never submits transport, endpoint or route changes.
type grantSettings struct {
	deadline int64
	peers    []vpn.Peer
	filter   *firewall.Config
}

// Even if a full save could change tables immediately, an access-only
// write cannot. Always project its grants against the retained table.
func (g *generation) accessPolicy(s tunnelConfig) grantSettings {
	s = s.servingGrants(g.base, g.base.table)
	peers := make([]vpn.Peer, len(s.peers))
	for i, p := range s.peers {
		peers[i] = vpn.Peer{ID: p.ID, PublicKey: p.PublicKey, PreSharedKey: p.PreSharedKey, AllowedIPs: p.AllowedIPs}
	}
	return grantSettings{peers: peers, filter: s.Firewall, deadline: s.grantDeadline()}
}

// A pending default must not widen a peer's AllowedIPs or its firewall
// sources before that family is enabled. Removing an existing grant is
// immediate. Keep the saved peer list intact for the export and restart.
func (s tunnelConfig) servingGrants(base configuredTunnel, effective tableSetting) tunnelConfig {
	// Only a live Table=off leaves default grants under operator control.
	if s.RoutingTable == "off" && effective.id == 0 {
		return s
	}
	v4 := s.explicitSites[defaultIPv4] && !base.defaults.families.IPv4
	v6 := s.explicitSites[defaultIPv6] && !base.defaults.families.IPv6
	if !v4 && !v6 {
		return s
	}
	s.detachPeers()
	filter := *s.Firewall
	filter.Clients = slices.Clone(filter.Clients)
	s.Firewall = &filter
	for i := range s.peers {
		p := &s.peers[i]
		// A table change alone must not break an existing operator route.
		// Match the key as well as the family so a staged change cannot
		// transfer that grant to a different peer.
		owns := base.operatorDefaults.ForPeer(p.PublicKey)
		pending := func(prefix netip.Prefix) bool {
			return (v4 && prefix == defaultIPv4 || v6 && prefix == defaultIPv6) && (base.table.id != 0 || !owns(prefix))
		}
		p.AllowedIPs = slices.DeleteFunc(p.AllowedIPs, pending)
		if *filter.Enabled {
			c := &filter.Clients[i]
			c.SitePrefixes = slices.DeleteFunc(slices.Clone(c.SitePrefixes), pending)
		}
	}
	return s
}

// Withdrawal can reveal sites masked by a departing host. Keep them on
// the serving table even if the full save could move ordinary sites live.
func (g *generation) remainingSites(live tunnelConfig, verified vpn.SourceOwners) (*routePlan, error) {
	plan, err := live.desiredRoutes(g.base.table, &g.base.defaults, verified)
	if err != nil {
		return nil, err
	}
	// Withdrawing a grant cannot switch a retained peer between configured
	// and passive. Keep only the keys still present on the device.
	clear(plan.passive)
	clear(plan.configuredEndpoints)
	for _, key := range verified {
		if previous := g.link.routePlan; previous != nil {
			if endpoint, ok := previous.configuredEndpoints[key]; ok {
				plan.configuredEndpoints[key] = endpoint
				continue
			}
		}
		plan.passive[key] = true
	}
	return plan, nil
}

// Recovery can recreate the serving network with updated peer permissions.
// Keep the saved export, but expand hooks for the actual table and transport.
// A rollback can never authorize publication of the proposed client addresses.
func (s tunnelConfig) forServingStart(name string, base configuredTunnel, recorded hooks.Environment) (tunnelConfig, *routePlan, error) {
	s = s.servingGrants(base, base.table)
	s.RoutingTable = base.table.spelling(s.RoutingTable, recorded.Table)
	s.MTU, s.Hooks = base.mtu, s.hookTemplates
	device := *s.Device
	device.Amnezia = base.amnezia
	s.Device = &device
	if _, err := s.setGeneration(name, base); err != nil {
		return s, nil, err
	}
	if s.Hooks != (hooks.Commands{}) {
		s.startupConfig = s.renderConfig()
	}
	routes, err := s.desiredRoutes(base.table, &base.defaults, nil)
	return s, routes, err
}
