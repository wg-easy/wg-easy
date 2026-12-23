// Package firewall manages wg-easy's per-interface iptables and ip6tables filters.
package firewall

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
)

var ErrMissingTool = errors.New("missing per-client firewall tool")

type Config struct {
	Enabled           *bool    `json:"enabled"`
	IPv4CIDR          string   `json:"-"`
	IPv6CIDR          string   `json:"-"`
	DefaultAllowedIPs []string `json:"defaultAllowedIps"`
	Clients           []Client `json:"-"`
}

func (cfg *Config) Filtering() (bool, error) {
	if cfg == nil || cfg.Enabled == nil {
		return false, errors.New("firewall settings require an explicit enabled flag")
	}
	return *cfg.Enabled, nil
}

// A filtered tunnel must support established replies even before its first site.
func ReplyFamilies(filtering, ipv6 bool) []string {
	if !filtering {
		return nil
	}
	if ipv6 {
		return []string{"IPv4", "IPv6"}
	}
	return []string{"IPv4"}
}

// Clients in a snapshot are enabled peers only.
type Client struct {
	PublicKey    string         `json:"publicKey,omitempty"`
	ID           int            `json:"id"`
	Name         string         `json:"name"`
	IPv4Address  string         `json:"ipv4Address"`
	IPv6Address  string         `json:"ipv6Address"`
	FirewallIPs  []string       `json:"firewallIps"`
	AllowedIPs   []string       `json:"allowedIps"`
	SitePrefixes []netip.Prefix `json:"-"`
}

var unsafeComment = regexp.MustCompile(`[^a-zA-Z0-9 _.-]`)

// A port without a protocol permits both TCP and UDP. Plain IPv6 addresses
// can end in decimal digits, so recognize a bare address before splitting.
func destination(entry string) (netip.Prefix, string, []string, error) {
	address := entry
	protocols := []string{"tcp", "udp"}
	hasProtocol := false
	if hostPort, suffix, ok := strings.CutLast(entry, "/"); ok {
		if proto := strings.ToLower(suffix); proto == "tcp" || proto == "udp" {
			address = hostPort
			protocols = []string{proto}
			hasProtocol = true
		}
	}
	if !hasProtocol {
		bare := address
		if strings.HasPrefix(bare, "[") && strings.HasSuffix(bare, "]") {
			bare = bare[1 : len(bare)-1]
		}
		if p, err := iputil.ParsePrefix(bare); err == nil {
			return p, "", []string{""}, nil
		}
	}
	host, port, err := net.SplitHostPort(address)
	n, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || n == 0 {
		return netip.Prefix{}, "", nil, fmt.Errorf("invalid firewall destination %q", entry)
	}
	p, err := iputil.ParsePrefix(host)
	return p, strconv.FormatUint(n, 10), protocols, err
}

func (c Client) destinations(defaults []string) []string {
	if len(c.FirewallIPs) > 0 {
		return c.FirewallIPs
	}
	if c.AllowedIPs != nil {
		return c.AllowedIPs
	}
	return defaults
}

// Use the spelling and argument order printed by iptables -S. A /0
// matches the entire family and xtables omits it from its listing.
func addressMatch(rule []string, flag string, p netip.Prefix) []string {
	if p.Bits() == 0 {
		return rule
	}
	return append(rule, flag, p.String())
}

func (cfg *Config) rules(name string, ipv6 bool) ([][]string, error) {
	cidr := cfg.IPv4CIDR
	if ipv6 {
		cidr = cfg.IPv6CIDR
	}
	pool, err := netip.ParsePrefix(cidr)
	if err != nil || pool.Addr().Is6() != ipv6 {
		return nil, fmt.Errorf("invalid firewall address pool %q", cidr)
	}
	var rules [][]string
	for _, c := range cfg.Clients {
		source := c.IPv4Address
		if ipv6 {
			source = c.IPv6Address
		}
		hostPrefix := iputil.HostPrefix(source, ipv6)
		if source != "" {
			if !hostPrefix.IsValid() {
				return nil, fmt.Errorf("invalid firewall source %q for client %d", source, c.ID)
			}
			comment := fmt.Sprintf("client %d: %s", c.ID, unsafeComment.ReplaceAllString(c.Name, ""))
			// xt_comment reserves one byte for the terminating NUL.
			comment = comment[:min(len(comment), 255)]
			for _, entry := range c.destinations(cfg.DefaultAllowedIPs) {
				dest, port, protocols, err := destination(entry)
				if err != nil {
					return nil, fmt.Errorf("client %d: %w", c.ID, err)
				}
				if dest.Addr().Is6() != ipv6 {
					continue
				}
				for _, proto := range protocols {
					rule := addressMatch([]string{"-s", hostPrefix.String()}, "-d", dest)
					if proto != "" {
						rule = append(rule, "-p", proto, "-m", proto, "--dport", port)
					}
					rules = append(rules, append(rule, "-m", "comment", "--comment", comment, "-j", "ACCEPT"))
				}
			}
		}
		for _, p := range c.SitePrefixes {
			if p.Addr().Is6() == ipv6 && p != hostPrefix {
				rule := addressMatch(nil, "-s", p)
				rule = addressMatch(rule, "-d", pool.Masked())
				rule = append(rule, "-o", name, "-m", "conntrack", "--ctstate", "ESTABLISHED", "--ctdir", "REPLY", "-j", "ACCEPT")
				rules = append(rules, rule)
			}
		}
	}
	return append(rules, []string{"-j", "DROP"}), nil
}
