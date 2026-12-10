package network

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Startup contains the settings supplied by the application.
type Startup struct {
	ReplacementClients []ClientSettings               `json:"replacementClients,omitempty"` // Explicit restart after renumbering.
	Clients            []ClientSettings               `json:"clients"`
	CheckedEndpoints   map[string]vpn.CheckedEndpoint `json:"checkedEndpoints,omitempty"`
	ResolveEndpoints   bool                           `json:"resolveEndpoints,omitempty"` // Cold check before committing new addresses.
	Network            *NetworkSettings               `json:"network"`
	Device             *vpn.DeviceSettings            `json:"device"`
	Firewall           *firewall.Config               `json:"firewall"`
	MTU                int                            `json:"mtu"`
	RoutingTable       string                         `json:"routingTable"`
	Hooks              hooks.Commands                 `json:"hooks"`
	DisableIPv6        bool                           `json:"disableIpv6"`
}

// tunnelConfig holds the parsed peers and files used by one start or update.
type tunnelConfig struct {
	Startup
	driver        *restartDriver
	replyFamilies []string // Families to recheck through teardown before this generation starts.
	peerConfig    string
	peers         []vpn.Peer
	explicitSites map[netip.Prefix]bool
	addresses     []netip.Prefix
	config        string
	hookTemplates hooks.Commands // Re-expand against the serving table and MTU during rollback.
	hookConfig    string         // Running configuration when the public export contains staged fields.
	downHooks     hooks.Commands // Hook templates expanded for the recorded table and MTU.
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
	var downEnv *hooks.Environment
	if r := m.tunnels[name].record; r.HasDownHooks() {
		downEnv = &r.Env
	}
	return saved.forGeneration(name, m.configured[name], downEnv)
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

func (s tunnelConfig) forGeneration(name string, running configuredTunnel, downEnv *hooks.Environment) (tunnelConfig, error) {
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
	s.addresses = []netip.Prefix{gatewayCIDR(v4)}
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

	// The file advertises the saved port and uplink. A route-induced restart
	// still runs the new templates against this generation's port and uplink.
	if values.Uplink != active.Uplink || values.Port != port {
		values.Uplink, values.Port = active.Uplink, port
		s.Hooks = values.Expand(templates)
	}
	device := *s.Device
	staged := device.ListenPort != port || exportHooks != s.Hooks
	device.ListenPort = port
	s.Device, s.Network = &device, active
	if staged {
		s.hookConfig = s.renderConfig()
	}
	if downEnv != nil {
		s.downHooks = s.Hooks
		pending4 := s.RoutingTable != "off" && s.explicitSites[defaultIPv4] && !running.defaults.families.IPv4
		pending6 := s.RoutingTable != "off" && s.explicitSites[defaultIPv6] && !running.defaults.families.IPv6
		if !pending4 && !pending6 && downEnv.MTU == s.MTU && downEnv.Table == s.RoutingTable {
			return s, nil
		}
		down := s
		if pending4 || pending6 {
			var peers strings.Builder
			for i, peer := range s.peers {
				var allowed []string
				for _, prefix := range peer.AllowedIPs {
					if (pending4 && prefix == defaultIPv4) || (pending6 && prefix == defaultIPv6) {
						continue
					}
					allowed = append(allowed, prefix.String())
				}
				writePeer(&peers, s.Clients[i], allowed)
			}
			down.peerConfig = peers.String()
		}
		down.MTU, values.MTU = downEnv.MTU, downEnv.MTU
		down.RoutingTable, values.Table = downEnv.Table, downEnv.Table
		down.Hooks = values.Expand(templates)
		s.downHooks = down.Hooks
		s.downConfig = down.renderConfig()
	}
	return s, nil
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
