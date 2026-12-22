package network

import (
	"errors"
	"net/netip"
	"slices"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// ClientSettings carries the saved fields of one enabled wg-easy client.
type ClientSettings struct {
	GrantExpiresAt int64 `json:"grantExpiresAt,omitempty"`
	// A rotation can expire before its new key reaches the device. Earlier
	// identities are removal candidates only, never grants or export fields.
	PreviousPublicKeys []string `json:"previousPublicKeys,omitempty"`
	firewall.Client
	ServerAllowedIPs []string `json:"serverAllowedIps"`
	PreSharedKey     *string  `json:"preSharedKey"`
	ServerEndpoint   *string  `json:"serverEndpoint"`
}

// Parse the network settings once, keeping the saved spellings for the export.
// Invalid prefixes remain in their peer until validation can report its client ID.
func (s Settings) parseConfig() (tunnelConfig, error) {
	if s.Network == nil || s.Device == nil || s.Clients == nil || s.Firewall == nil {
		return tunnelConfig{}, errors.New("tunnel settings require network, device, clients and firewall")
	}
	filtering, err := s.Firewall.Filtering()
	if err != nil {
		return tunnelConfig{}, err
	}
	peers := make([]vpn.Peer, len(s.Clients))
	for i, c := range s.Clients {
		peers[i] = c.peer(s.DisableIPv6)
	}
	sites, owners := parseClientSites(s.Clients, peers)
	explicitSites := make(map[netip.Prefix]bool)

	cfg := *s.Firewall
	if filtering {
		cfg.Clients = make([]firewall.Client, len(s.Clients))
	}
	savedAllowedIPs := make([][]string, len(s.Clients))
	for i, c := range s.Clients {
		p := &peers[i]
		hosts := len(p.AllowedIPs)
		values := []string{c.IPv4Address + "/32"}
		if !s.DisableIPv6 {
			values = append(values, c.IPv6Address+"/128")
		}
		for j, value := range c.ServerAllowedIPs {
			site := sites[i][j]
			if site.IsValid() && owners[site] != i {
				continue
			}
			if s.DisableIPv6 && site.Addr().Is6() {
				continue
			}
			p.AllowedIPs = append(p.AllowedIPs, site)
			explicitSites[site] = true
			values = append(values, value)
		}
		if filtering {
			cfg.Clients[i] = c.Client
			cfg.Clients[i].SitePrefixes = p.AllowedIPs[hosts:]
			if s.DisableIPv6 {
				cfg.Clients[i].IPv6Address = ""
			}
		}
		savedAllowedIPs[i] = values
	}
	s.Firewall = &cfg
	return tunnelConfig{Settings: s, peers: peers, savedAllowedIPs: savedAllowedIPs, explicitSites: explicitSites}, nil
}

// Narrowing serving grants must leave the saved peers and their export intact.
func (s *tunnelConfig) detachPeers() {
	s.peers = slices.Clone(s.peers)
	for i := range s.peers {
		s.peers[i].AllowedIPs = slices.Clone(s.peers[i].AllowedIPs)
	}
	s.savedAllowedIPs = nil
}

func (c ClientSettings) peer(disableIPv6 bool) vpn.Peer {
	hosts := []netip.Prefix{iputil.HostPrefix(c.IPv4Address, false)}
	if !disableIPv6 {
		hosts = append(hosts, iputil.HostPrefix(c.IPv6Address, true))
	}
	return vpn.Peer{
		ID:           c.ID,
		PublicKey:    c.PublicKey,
		PreSharedKey: c.PreSharedKey,
		Endpoint:     c.ServerEndpoint,
		AllowedIPs:   hosts,
	}
}

// The last client claiming a site wins. An assigned host address takes
// precedence over every site claim for that exact prefix.
func parseClientSites(clients []ClientSettings, peers []vpn.Peer) ([][]netip.Prefix, map[netip.Prefix]int) {
	sites := make([][]netip.Prefix, len(clients))
	owners := make(map[netip.Prefix]int)
	for i, c := range clients {
		sites[i] = make([]netip.Prefix, len(c.ServerAllowedIPs))
		for j, value := range c.ServerAllowedIPs {
			prefix, _ := iputil.ParsePrefix(value)
			sites[i][j] = prefix
			owners[prefix] = i
		}
	}
	for i, peer := range peers {
		for _, host := range peer.AllowedIPs {
			if _, claimed := owners[host]; claimed {
				owners[host] = i
			}
		}
	}
	return sites, owners
}

// An address change can only move an existing grant.
type AddressChange struct {
	ID          int     `json:"id"`
	IPv4Address *string `json:"ipv4Address,omitempty"`
	IPv6Address *string `json:"ipv6Address,omitempty"`
}

// Validate the effective startup assignments before consuming the continuation.
// Only a warm proposal can move active clients from outside the new pools.
func (v Settings) validAddresses(changes []AddressChange) bool {
	clients := make(map[int]*ClientSettings, len(v.Clients))
	for i := range v.Clients {
		c := &v.Clients[i]
		if c.ID <= 0 || clients[c.ID] != nil {
			return false
		}
		clients[c.ID] = c
	}
	// The allocator reserves usable addresses before moving any clients.
	// An allocation cannot claim another peer's current or proposed address.
	reserved := make(map[netip.Addr]bool)
	v4, _ := netip.ParsePrefix(v.Network.IPv4CIDR)
	v6, _ := netip.ParsePrefix(v.Network.IPv6CIDR)
	check := func(current string, replacement *string, pool netip.Prefix, ipv6 bool) bool {
		ip := iputil.HostPrefix(current, ipv6).Addr()
		if !ip.IsValid() || reserved[ip] {
			return false
		}
		reserved[ip] = true
		if replacement != nil {
			ip = iputil.HostPrefix(*replacement, ipv6).Addr()
			if !ip.IsValid() || reserved[ip] {
				return false
			}
			reserved[ip] = true
		}
		// The network, gateway and last address are never client slots.
		return pool.Contains(ip.Prev()) && pool.Contains(ip.Next()) && ip != gatewayCIDR(pool).Addr()
	}
	valid := func(c *ClientSettings, change AddressChange) bool {
		return check(c.IPv4Address, change.IPv4Address, v4, false) && check(c.IPv6Address, change.IPv6Address, v6, true)
	}
	for _, change := range changes {
		c := clients[change.ID]
		if c == nil || (change.IPv4Address == nil && change.IPv6Address == nil) || !valid(c, change) {
			return false
		}
		delete(clients, change.ID)
	}
	for _, c := range clients {
		if !valid(c, AddressChange{}) {
			return false
		}
	}
	return true
}

// Keep the serving addresses intact for rejection and use the same credentials,
// deadlines and site order when planning the replacement.
func (s Startup) proposed() Startup {
	if len(s.AddressChanges) == 0 {
		return s
	}
	changes := make(map[int]AddressChange, len(s.AddressChanges))
	for _, change := range s.AddressChanges {
		changes[change.ID] = change
	}
	s.Clients = slices.Clone(s.Clients)
	for i := range s.Clients {
		client := &s.Clients[i]
		change := changes[client.ID]
		if change.IPv4Address != nil {
			client.IPv4Address = *change.IPv4Address
		}
		if change.IPv6Address != nil {
			client.IPv6Address = *change.IPv6Address
		}
	}
	s.AddressChanges = nil
	return s
}
