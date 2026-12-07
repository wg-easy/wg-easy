package network

import (
	"errors"
	"net/netip"
	"slices"
	"strings"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// ClientSettings carries the saved fields of one enabled wg-easy client.
type ClientSettings struct {
	firewall.Client
	ServerAllowedIPs []string `json:"serverAllowedIps"`
	WithdrawnHosts   []string `json:"withdrawnHosts,omitempty"`
	PreSharedKey     *string  `json:"preSharedKey"`
	ServerEndpoint   *string  `json:"serverEndpoint"`
	ExportEndpoint   *string  `json:"exportEndpoint,omitempty"`
}

// Parse the network settings once, keeping the saved spellings for the export.
// Invalid prefixes remain in their peer until validation can report its client ID.
func (s Startup) parseConfig() (tunnelConfig, error) {
	return s.configWithExport(nil)
}

// Rejected peer fields are rendered only in the saved file during access reconciliation.
type PeerExport struct {
	Endpoint     *string  `json:"endpoint"`
	InvalidSites []string `json:"invalidSites"`
}

func (s Startup) configWithExport(rejected map[int]PeerExport) (tunnelConfig, error) {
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
	var export strings.Builder
	for i, c := range s.Clients {
		p := &peers[i]
		hosts := len(p.AllowedIPs)
		var values []string
		cfgClient := c.Client
		// 15.5 prepended the assigned hosts to the same AllowedIPs line.
		// A later subtraction can withdraw one of those hosts as well.
		cfgClient.IPv4Address, cfgClient.IPv6Address = "", ""
		for _, host := range p.AllowedIPs {
			if host.Addr().Is6() {
				values = append(values, c.IPv6Address+"/128")
				cfgClient.IPv6Address = c.IPv6Address
			} else {
				values = append(values, c.IPv4Address+"/32")
				cfgClient.IPv4Address = c.IPv4Address
			}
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
			cfg.Clients[i] = cfgClient
			cfg.Clients[i].SitePrefixes = p.AllowedIPs[hosts:]
		}
		if c.ExportEndpoint != nil {
			c.ServerEndpoint = c.ExportEndpoint
		}
		if fields, ok := rejected[c.ID]; ok {
			if fields.Endpoint != nil {
				c.ServerEndpoint = fields.Endpoint
			}
			values = append(values, fields.InvalidSites...)
		}
		writePeer(&export, c, values)
	}
	s.Firewall = &cfg
	return tunnelConfig{Startup: s, peers: peers, peerConfig: export.String(), explicitSites: explicitSites}, nil
}

func (c ClientSettings) peer(disableIPv6 bool) vpn.Peer {
	hosts := []netip.Prefix{iputil.HostPrefix(c.IPv4Address, false)}
	if !disableIPv6 {
		hosts = append(hosts, iputil.HostPrefix(c.IPv6Address, true))
	}
	for _, value := range c.WithdrawnHosts {
		prefix, err := iputil.ParsePrefix(value)
		if err == nil {
			hosts = slices.DeleteFunc(hosts, func(host netip.Prefix) bool { return host == prefix })
		}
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
