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

// Only a requested start can carry a client allocation.
type Startup struct {
	Settings
	AddressPlan    string
	AddressChanges []AddressChange
}

// Settings are shared by startup, live updates, grant reads and restoration.
type Settings struct {
	Clients      []ClientSettings    `json:"clients"`
	Network      *NetworkSettings    `json:"network"`
	Device       *vpn.DeviceSettings `json:"device"`
	Firewall     *firewall.Config    `json:"firewall"`
	MTU          int                 `json:"mtu"`
	RoutingTable string              `json:"routingTable"`
	Hooks        hooks.Commands      `json:"hooks"`
	DisableIPv6  bool                `json:"disableIpv6"`
}

// tunnelConfig holds the parsed peers and files used by one start or update.
type tunnelConfig struct {
	Settings
	driver          *restartDriver
	peers           []vpn.Peer
	savedAllowedIPs [][]string // Original AllowedIPs until the serving grants are narrowed.
	explicitSites   map[netip.Prefix]bool
	addresses       []netip.Prefix
	publicConfig    string         // Public export, retained when restoring the serving network.
	hookTemplates   hooks.Commands // Re-expand against the serving table and MTU during rollback.
	startupConfig   string         // Private startup input.
}

// NetworkSettings are the saved values for the next explicit start.
type NetworkSettings struct {
	Uplink   string `json:"uplink"`
	IPv4CIDR string `json:"ipv4Cidr"`
	IPv6CIDR string `json:"ipv6Cidr"`
	UIPort   string `json:"uiPort"`
}

// A PreUp hook can make its mark depend on the contents of $CONFIG_FILE.
func (s tunnelConfig) preUpDigest() [sha256.Size]byte {
	return sha256.Sum256([]byte(s.startupConfig))
}

// Keep a comparison value for the last device write, not a second copy
// of the server's private key.
func (s tunnelConfig) keyDigest() [sha256.Size]byte {
	return sha256.Sum256([]byte(s.Device.PrivateKey))
}

func (s Settings) startConfig(name string) (tunnelConfig, error) {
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
	export := s
	values, err := s.setGeneration(name, running)
	if err != nil {
		return tunnelConfig{}, err
	}
	export.addresses, export.Hooks = s.addresses, s.Hooks
	if export.stagesNetwork(running) {
		values.Uplink, values.Port = export.Network.Uplink, export.Device.ListenPort
		// A malformed legacy pool cannot block withdrawal. Keep the serving
		// prefixes in that case, just as before the edit.
		export.setPools(export.Network, &values)
		export.Hooks = values.Expand(s.hookTemplates)
	}
	s.publicConfig = export.renderConfig()
	if running.network == nil && s.Hooks != (hooks.Commands{}) {
		s.startupConfig = s.publicConfig
	}
	return s, nil
}

func (s *tunnelConfig) setGeneration(name string, running configuredTunnel) (hooks.Variables, error) {
	active, device := s.deviceFor(running)
	values := hooks.Variables{
		Interface: name,
		Table:     s.RoutingTable,
		MTU:       s.MTU,
		UIPort:    s.Network.UIPort,
		Uplink:    active.Uplink,
		Port:      device.ListenPort,
	}
	if !s.setPools(active, &values) {
		return values, errors.New("server configuration requires IPv4 and IPv6 address pools")
	}
	if ipv4 := s.addresses[0]; ipv4.Addr().IsUnspecified() {
		return values, fmt.Errorf("cannot assign IPv4 gateway %s to %s", ipv4, name)
	}
	if !s.DisableIPv6 {
		gateway := s.addresses[1]
		addr := gateway.Addr()
		// Linux treats mapped addresses as IPv6 when installing the gateway.
		if !addr.Is4In6() && (addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast()) {
			return values, fmt.Errorf("cannot assign IPv6 gateway %s to %s", gateway, name)
		}
	}
	filter := *s.Firewall
	filter.IPv4CIDR, filter.IPv6CIDR = active.IPv4CIDR, active.IPv6CIDR
	s.Firewall = &filter
	s.hookTemplates = s.Hooks
	s.Device, s.Network = device, new(*active)
	s.Hooks = values.Expand(s.hookTemplates)
	return values, nil
}

// A saved template edit cannot change the commands or environment that
// were armed when this generation started. A restoration arms its own set.
func (s tunnelConfig) renderDownConfig(base configuredTunnel, r *state.HookRecord) string {
	s.MTU, s.RoutingTable = r.Env.MTU, r.Env.Table
	s.Hooks = base.armedHooks
	return s.renderConfig()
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
	for i, peer := range s.peers {
		if len(peer.AllowedIPs) == 0 {
			continue
		}
		var allowed []string
		if s.savedAllowedIPs != nil {
			allowed = s.savedAllowedIPs[i]
		} else {
			for _, prefix := range peer.AllowedIPs {
				allowed = append(allowed, prefix.String())
			}
		}
		writePeer(&b, s.Clients[i].Name, peer, allowed)
	}
	return b.String()
}

var zeroPresharedKey = (wgtypes.Key{}).String()

func writePeer(b *strings.Builder, name string, p vpn.Peer, allowedIPs []string) {
	psk := zeroPresharedKey
	if p.PreSharedKey != nil {
		psk = *p.PreSharedKey
	}
	fmt.Fprintf(b, "# Client: %s (%d)\n[Peer]\n", singleLine.Replace(name), p.ID)
	writeConfigLine(b, "PublicKey", p.PublicKey)
	writeConfigLine(b, "PresharedKey", psk)
	writeConfigLine(b, "AllowedIPs", strings.Join(allowedIPs, ", "))
	if p.Endpoint != nil && *p.Endpoint != "" {
		writeConfigLine(b, "Endpoint", *p.Endpoint)
	}
	b.WriteByte('\n')
}

// These are private blocks emitted by writePeer. Unlike imported SQLite
// rows, both keys must have their exact generated spelling. Always check
// the syntax, even when a pinned PostDown file outlives the device.
func downPeer(block string, owners vpn.SourceOwners) (key, psk wgtypes.Key, ok bool) {
	field := func(prefix string) string {
		line, rest, _ := strings.Cut(block, "\n")
		block = rest
		value, found := strings.CutPrefix(line, prefix)
		if !found {
			return ""
		}
		return value
	}
	public, shared := field("PublicKey = "), field("PresharedKey = ")
	key, keyErr := wgtypes.ParseKey(public)
	psk, pskErr := wgtypes.ParseKey(shared)
	if keyErr != nil || pskErr != nil || key.String() != public || psk.String() != shared {
		return
	}
	for source := range strings.SplitSeq(field("AllowedIPs = "), ", ") {
		prefix, err := iputil.ParsePrefix(source)
		if err != nil || owners != nil && owners[prefix] != key {
			return
		}
	}
	if block != "\n" {
		if _, _, err := vpn.SplitEndpoint(field("Endpoint = ")); err != nil {
			return
		}
	}
	return key, psk, block == "\n"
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
		key, psk, valid := downPeer(block, owners)
		current, ok := keys[key]
		return valid && ok && psk == current
	})
}
