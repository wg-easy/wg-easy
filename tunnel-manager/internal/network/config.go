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
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Startup contains the settings supplied by the application.
type Startup struct {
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
	exportPeers   string // Public copy when rejected peer fields must stay out of hooks.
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

// Keep a comparison value for the last device write, not a second copy
// of the server's private key.
func (s tunnelConfig) keyDigest() [sha256.Size]byte {
	return sha256.Sum256([]byte(s.Device.PrivateKey))
}

func (s Startup) startConfig(name string) (tunnelConfig, error) {
	saved, err := s.parseConfig()
	if err != nil {
		return tunnelConfig{}, err
	}
	return saved.forGeneration(name, configuredTunnel{})
}

// A file's server addresses and hook placeholders come from the same pools.
// Whether the resulting addresses can be installed is a separate startup check.
func (s *tunnelConfig) setPools(network *NetworkSettings, values *hooks.Variables) bool {
	v4, err4 := netip.ParsePrefix(network.IPv4CIDR)
	v6, err6 := netip.ParsePrefix(network.IPv6CIDR)
	if err4 != nil || !v4.Addr().Is4() || err6 != nil || !v6.Addr().Is6() {
		return false
	}
	values.IPv4CIDR = v4.Masked().String()
	values.IPv6CIDR = formatCIDR(v6.Masked(), strings.Contains(network.IPv6CIDR, "."))
	s.addresses = []netip.Prefix{gatewayCIDR(v4)}
	if !s.DisableIPv6 {
		s.addresses = append(s.addresses, gatewayCIDR(v6))
	}
	return true
}

func (s tunnelConfig) forGeneration(name string, running configuredTunnel) (tunnelConfig, error) {
	saved := s.Network
	active, device := s.deviceFor(running)
	values := hooks.Variables{
		Interface: name,
		Table:     s.RoutingTable,
		MTU:       s.MTU,
		UIPort:    saved.UIPort,
		Uplink:    active.Uplink,
		Port:      device.ListenPort,
	}
	if !s.setPools(active, &values) {
		return tunnelConfig{}, errors.New("server configuration requires IPv4 and IPv6 address pools")
	}
	if ipv4 := s.addresses[0]; ipv4.Addr().IsUnspecified() {
		return tunnelConfig{}, fmt.Errorf("cannot assign IPv4 gateway %s to %s", ipv4, name)
	}
	if !s.DisableIPv6 {
		gateway := s.addresses[1]
		addr := gateway.Addr()
		// Linux treats mapped addresses as IPv6 when installing the gateway.
		if !addr.Is4In6() && (addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast()) {
			return tunnelConfig{}, fmt.Errorf("cannot assign IPv6 gateway %s to %s", gateway, name)
		}
	}
	filter := *s.Firewall
	filter.IPv4CIDR, filter.IPv6CIDR = active.IPv4CIDR, active.IPv6CIDR
	s.Firewall = &filter
	s.hookTemplates = s.Hooks
	export := s
	s.Device, s.Network = device, new(*active)
	s.Hooks = values.Expand(s.hookTemplates)
	s.config = s.renderConfig()
	if export.stagesNetwork(running) || s.exportPeers != "" {
		if s.exportPeers != "" {
			export.peerConfig, s.exportPeers = s.exportPeers, ""
		}
		values.Uplink, values.Port = saved.Uplink, export.Device.ListenPort
		// A malformed legacy pool cannot block withdrawal. Keep the serving
		// prefixes in that case, just as before the edit.
		export.setPools(saved, &values)
		export.Hooks = values.Expand(export.hookTemplates)
		if public := export.renderConfig(); public != s.config {
			s.hookConfig, s.config = s.config, public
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

// The first field emitted by writePeer identifies this block. A legacy
// key can contain line breaks flattened by writeConfigLine.
func downPeerKey(block string) (wgtypes.Key, string, error) {
	line, rest, _ := strings.Cut(block, "\n")
	value, _ := strings.CutPrefix(line, "PublicKey = ")
	key, err := wgtypes.ParseKey(strings.ReplaceAll(value, " ", ""))
	return key, rest, err
}

// A shutdown file can describe only a subset of a peer's sites after a
// partial route update. Keep its original block only if every grant still
// belongs to that key and its credentials have not changed.
func retainDownPeers(j *state.HookJournal, r *state.HookRecord, peers []wgtypes.Peer) error {
	if len(peers) == 0 {
		return j.WithdrawDownPeers(r)
	}
	keys := make(map[wgtypes.Key]wgtypes.Key, len(peers))
	owners := make(vpn.SourceOwners)
	for _, peer := range peers {
		keys[peer.PublicKey] = peer.PresharedKey
		for _, ip := range peer.AllowedIPs {
			owners[iputil.PrefixFromIPNet(ip).Masked()] = peer.PublicKey
		}
	}
	return j.RetainDownPeers(r, func(block string) bool {
		key, block, keyErr := downPeerKey(block)
		field := func(prefix string) string {
			line, rest, _ := strings.Cut(block, "\n")
			block = rest
			value, _ := strings.CutPrefix(line, prefix)
			return value
		}
		psk, pskErr := wgtypes.ParseKey(strings.ReplaceAll(field("PresharedKey = "), " ", ""))
		if current, ok := keys[key]; keyErr != nil || pskErr != nil || !ok || psk != current {
			return false
		}
		for source := range strings.SplitSeq(field("AllowedIPs = "), ", ") {
			prefix, err := iputil.ParsePrefix(source)
			if err != nil || owners[prefix] != key {
				return false
			}
		}
		return true
	})
}
