package network

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Startup contains the settings supplied by the application.
type Startup struct {
	RevokedKeys        []string            `json:"revokedKeys,omitempty"` // Keys to verify independently of the remaining grants.
	AddressPlan        string              `json:"addressPlan,omitempty"`
	ReplacementClients []ClientSettings    `json:"replacementClients,omitempty"` // Explicit restart after renumbering.
	Clients            []ClientSettings    `json:"clients"`
	ResolveEndpoints   bool                `json:"resolveEndpoints,omitempty"` // Cold check before committing new addresses.
	Network            *NetworkSettings    `json:"network"`
	Device             *vpn.DeviceSettings `json:"device"`
	Firewall           *firewall.Config    `json:"firewall"`
	MTU                int                 `json:"mtu"`
	RoutingTable       string              `json:"routingTable"`
	Hooks              hooks.Commands      `json:"hooks"`
	DisableIPv6        bool                `json:"disableIpv6"`
}

// Only a requested start can authorize a client renumber. Drop the ticket
// inputs when projecting settings for a live update or a restoration.
type desiredConfig struct {
	Clients      []ClientSettings    `json:"clients"`
	Network      *NetworkSettings    `json:"network"`
	Device       *vpn.DeviceSettings `json:"device"`
	Firewall     *firewall.Config    `json:"firewall"`
	MTU          int                 `json:"mtu"`
	RoutingTable string              `json:"routingTable"`
	Hooks        hooks.Commands      `json:"hooks"`
	DisableIPv6  bool                `json:"disableIpv6"`
}

func (s desiredConfig) startup() Startup {
	return Startup{
		Clients: s.Clients, Network: s.Network, Device: s.Device, Firewall: s.Firewall,
		MTU: s.MTU, RoutingTable: s.RoutingTable, Hooks: s.Hooks, DisableIPv6: s.DisableIPv6,
	}
}

func (s Startup) desired() desiredConfig {
	return desiredConfig{
		Clients: s.Clients, Network: s.Network, Device: s.Device, Firewall: s.Firewall,
		MTU: s.MTU, RoutingTable: s.RoutingTable, Hooks: s.Hooks, DisableIPv6: s.DisableIPv6,
	}
}

// tunnelConfig holds the parsed peers and files used by one start or update.
type tunnelConfig struct {
	desiredConfig
	driver        *restartDriver
	replyFamilies []string // Families to recheck through teardown before this generation starts.
	peerConfig    string
	peers         []vpn.Peer
	explicitSites map[netip.Prefix]bool
	addresses     []netip.Prefix
	config        string
	hookTemplates hooks.Commands // Re-expand against the serving table and MTU during rollback.
	hookConfig    string         // Running configuration when the public export contains staged fields.
	downConfig    string         // Teardown configuration with the recorded hook's table and MTU.
}

// NetworkSettings are the saved values for the next explicit start.
type NetworkSettings struct {
	Uplink   string `json:"uplink"`
	IPv4CIDR string `json:"ipv4Cidr"`
	IPv6CIDR string `json:"ipv6Cidr"`
	UIPort   string `json:"uiPort"`
}

// A PreUp hook can make its mark depend on the contents or path of $CONFIG_FILE.
type hookConfigFile struct {
	digest  [sha256.Size]byte
	private bool
	command string
}

func (s tunnelConfig) preUpFile() hookConfigFile {
	if s.hookConfig != "" {
		return hookConfigFile{digest: sha256.Sum256([]byte(s.hookConfig)), private: true, command: s.Hooks.PreUp}
	}
	return hookConfigFile{digest: sha256.Sum256([]byte(s.config)), command: s.Hooks.PreUp}
}

func (m *Manager) prepareUpdate(name string, saved tunnelConfig) (tunnelConfig, error) {
	g := m.generation(name)
	return saved.forGeneration(name, g.base, g.runtime.record)
}

func (s Startup) startConfig(name string) (tunnelConfig, error) {
	saved, err := s.parseConfig()
	if err != nil {
		return tunnelConfig{}, err
	}
	return saved.forGeneration(name, configuredTunnel{}, nil)
}

// Publish the server export and return the directory hooks should read from.
func (m *Manager) writeStartupConfig(journal *state.HookJournal, name string, s tunnelConfig) (string, error) {
	dir := m.owner.Dir
	if s.hookConfig != "" && s.Hooks != (hooks.Commands{}) {
		if err := journal.WriteDownConfig(name, s.hookConfig); err != nil {
			return "", err
		}
		var err error
		dir, err = journal.DownConfigDir(name)
		if err != nil {
			return "", err
		}
	}
	return dir, m.owner.WriteConfig(name, s.config)
}

// A pending default must not widen a peer's AllowedIPs or its firewall
// sources before that family is enabled. Removing an existing grant is
// immediate. Keep the saved peer list intact for the export and restart.
func (s tunnelConfig) servingGrants(base configuredTunnel) tunnelConfig {
	if s.RoutingTable == "off" {
		return s
	}
	v4 := s.explicitSites[defaultIPv4] && !base.defaults.families.IPv4
	v6 := s.explicitSites[defaultIPv6] && !base.defaults.families.IPv6
	if !v4 && !v6 {
		return s
	}
	pending := func(prefix netip.Prefix) bool { return v4 && prefix == defaultIPv4 || v6 && prefix == defaultIPv6 }
	s.peers = slices.Clone(s.peers)
	filter := *s.Firewall
	filter.Clients = slices.Clone(filter.Clients)
	s.Firewall = &filter
	var peers strings.Builder
	for i := range s.peers {
		p := &s.peers[i]
		p.AllowedIPs = slices.DeleteFunc(slices.Clone(p.AllowedIPs), pending)
		allowed := make([]string, len(p.AllowedIPs))
		for j, prefix := range p.AllowedIPs {
			allowed[j] = prefix.String()
		}
		writePeer(&peers, s.Clients[i], allowed)
		if *filter.Enabled {
			c := &filter.Clients[i]
			c.SitePrefixes = slices.DeleteFunc(slices.Clone(c.SitePrefixes), pending)
		}
	}
	s.peerConfig = peers.String()
	return s
}

func (s tunnelConfig) forGeneration(name string, running configuredTunnel, record *state.HookRecord) (tunnelConfig, error) {
	saved := s.Network
	active, port := saved, s.Device.ListenPort
	if running.network != nil {
		active, port = running.network, running.port
	}
	v4, err4 := netip.ParsePrefix(active.IPv4CIDR)
	v6, err6 := netip.ParsePrefix(active.IPv6CIDR)
	if err4 != nil || !v4.Addr().Is4() || err6 != nil || !v6.Addr().Is6() {
		return tunnelConfig{}, errors.New("server configuration requires IPv4 and IPv6 address pools")
	}
	ipv4 := gatewayCIDR(v4)
	if ipv4.Addr().IsUnspecified() {
		return tunnelConfig{}, fmt.Errorf("cannot assign IPv4 gateway %s to %s", ipv4, name)
	}
	s.addresses = []netip.Prefix{ipv4}
	if !s.DisableIPv6 {
		gateway := gatewayCIDR(v6)
		addr := gateway.Addr()
		// Linux treats mapped addresses as IPv6 when installing the gateway.
		if !addr.Is4In6() && (addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast()) {
			return tunnelConfig{}, fmt.Errorf("cannot assign IPv6 gateway %s to %s", gateway, name)
		}
		s.addresses = append(s.addresses, gateway)
	}
	filter := *s.Firewall
	filter.IPv4CIDR, filter.IPv6CIDR = active.IPv4CIDR, active.IPv6CIDR
	s.Firewall = &filter
	values := hooks.Variables{
		Interface: name,
		Table:     s.RoutingTable,
		MTU:       s.MTU,
		UIPort:    saved.UIPort,
		IPv4CIDR:  v4.Masked().String(),
		IPv6CIDR:  formatCIDR(v6.Masked(), strings.Contains(active.IPv6CIDR, ".")),
		Uplink:    saved.Uplink,
		Port:      s.Device.ListenPort,
	}
	templates := s.Hooks
	s.hookTemplates = templates
	exportHooks := values.Expand(templates)
	s.Hooks = exportHooks
	s.config = s.renderConfig()

	// The file advertises the saved port and uplink. A recovery
	// still runs the new templates against this generation's port and uplink.
	if values.Uplink != active.Uplink || values.Port != port {
		values.Uplink, values.Port = active.Uplink, port
		s.Hooks = values.Expand(templates)
	}
	device := *s.Device
	staged := device.ListenPort != port || exportHooks != s.Hooks
	device.ListenPort = port
	s.Device, s.Network = &device, new(*active)
	if staged {
		s.hookConfig = s.renderConfig()
	}
	if record.HasDownHooks() {
		down := s.servingGrants(running)
		down.cleanupSettings(running, record)
		if down.peerConfig != s.peerConfig || down.MTU != s.MTU || down.RoutingTable != s.RoutingTable || down.Hooks != s.Hooks {
			s.downConfig = down.renderConfig()
		}
	}
	return s, nil
}

// A saved template edit cannot change the commands or environment that
// were armed when this generation started. A restoration arms its own set.
func (s *tunnelConfig) cleanupSettings(base configuredTunnel, r *state.HookRecord) {
	s.MTU, s.RoutingTable = r.Env.MTU, r.Env.Table
	s.Hooks = hooks.Commands{
		PreUp: base.preUpFile.command, PostUp: base.postUp,
		PreDown: r.PreDown, PostDown: r.PostDown,
	}
}

// Recovery can recreate the serving network with updated peer permissions.
// Keep the saved export, but expand hooks for the actual table and transport.
// A rollback can never authorize publication of the proposed client addresses.
func (s tunnelConfig) forServingStart(name string, base configuredTunnel, recorded hooks.Environment) (tunnelConfig, *routePlan, error) {
	export := s.config
	// Project grants before restoring the old table. It may have been
	// "off" while the proposed table includes a new managed default.
	s = s.servingGrants(base)
	s.RoutingTable = base.table.spelling(s.RoutingTable, recorded.Table)
	s.MTU, s.Hooks = base.mtu, s.hookTemplates
	device := *s.Device
	device.Amnezia = base.amnezia
	s.Device = &device
	s.hookConfig, s.downConfig = "", ""
	s, err := s.forGeneration(name, base, nil)
	if err != nil {
		return s, nil, err
	}
	if s.config != export {
		s.hookConfig = s.config
	}
	s.config = export
	routes, err := s.desiredRoutes(base.table, &base.defaults, nil)
	return s, routes, err
}

func gatewayCIDR(pool netip.Prefix) netip.Prefix {
	addr := pool.Addr()
	if !pool.IsSingleIP() && addr == pool.Masked().Addr() {
		addr = addr.Next()
	}
	return netip.PrefixFrom(addr, pool.Bits())
}

// Keep mapped IPv6 gateways in hexadecimal, as in existing exports.
func formatCIDR(p netip.Prefix, dotted bool) string {
	if p.Addr().Is4In6() && !dotted {
		ip := p.Addr().As16()
		return fmt.Sprintf("::ffff:%x:%x/%d", binary.BigEndian.Uint16(ip[12:14]), binary.BigEndian.Uint16(ip[14:]), p.Bits())
	}
	return p.String()
}

var singleLine = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

// Saved values occupy one line each, including values rejected by a live update.
func writeConfigLine(b *strings.Builder, key, value string) {
	fmt.Fprintf(b, "%s = %s\n", key, singleLine.Replace(value))
}

func (s tunnelConfig) renderConfig() string {
	return s.renderInterface() + s.peerConfig
}

func (s tunnelConfig) renderInterface() string {
	var b strings.Builder
	b.WriteString("# Note: Do not edit this file directly.\n# Your changes will be overwritten!\n\n# Server\n[Interface]\n")
	writeConfigLine(&b, "PrivateKey", s.Device.PrivateKey)
	addresses := make([]string, len(s.addresses))
	for i, prefix := range s.addresses {
		addresses[i] = formatCIDR(prefix, false)
	}
	writeConfigLine(&b, "Address", strings.Join(addresses, ", "))
	fmt.Fprintf(&b, "ListenPort = %d\n", s.Device.ListenPort)
	if s.MTU != 0 {
		fmt.Fprintf(&b, "MTU = %d\n", s.MTU)
	}
	writeConfigLine(&b, "Table", s.RoutingTable)
	if awg := s.Device.Amnezia; awg != nil {
		writeAmneziaConfig(&b, awg)
	}
	b.WriteByte('\n')
	writeConfigLine(&b, "PreUp", s.Hooks.PreUp)
	writeConfigLine(&b, "PostUp", s.Hooks.PostUp)
	writeConfigLine(&b, "PreDown", s.Hooks.PreDown)
	writeConfigLine(&b, "PostDown", s.Hooks.PostDown)
	b.WriteByte('\n')
	return b.String()
}

var zeroPresharedKey = (wgtypes.Key{}).String()

func writePeer(b *strings.Builder, c ClientSettings, allowedIPs []string) {
	psk := zeroPresharedKey
	if c.PreSharedKey != nil {
		psk = *c.PreSharedKey
	}
	fmt.Fprintf(b, "# Client: %s (%d)\n[Peer]\n", singleLine.Replace(c.Name), c.ID)
	writeConfigLine(b, "PublicKey", c.PublicKey)
	writeConfigLine(b, "PresharedKey", psk)
	writeConfigLine(b, "AllowedIPs", strings.Join(allowedIPs, ", "))
	if c.ServerEndpoint != nil && *c.ServerEndpoint != "" {
		writeConfigLine(b, "Endpoint", *c.ServerEndpoint)
	}
	b.WriteByte('\n')
}
