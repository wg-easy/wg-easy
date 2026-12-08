package policy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"golang.org/x/sys/unix"
)

func (f Families) wants(ipv6 bool) bool {
	if ipv6 {
		return f.IPv6
	}
	return f.IPv4
}

// Prepare plans an automatic gateway without changing host state. During
// restart preflight, omit the rules and link that teardown will remove.
func (f Families) Prepare(currentMark uint32, disableIPv6 bool, previous *Gateway, removingIndex int) (*Gateway, []RoutingRule, error) {
	var host []rule
	var supported []int
	var additions []RoutingRule
	for _, ipv6 := range []bool{false, true} {
		rules, err := readRules(ipv6)
		if err != nil {
			if ipv6 && disableIPv6 && !f.IPv6 && (errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.EOPNOTSUPP)) {
				continue
			}
			return nil, nil, err
		}
		rules = previous.hostRules(rules, ipv6)
		host = append(host, rules...)
		supported = append(supported, family(ipv6))
		if f.wants(ipv6) {
			pair, err := priorities(rules, ipv6)
			if err != nil {
				return nil, nil, err
			}
			additions = append(additions, pair...)
		}
	}
	preferred := currentMark
	if preferred == 0 {
		preferred = 51820
	}
	table, err := unusedTable(preferred, supported, host, removingIndex)
	if err != nil {
		return nil, nil, err
	}
	mark := currentMark
	if mark == 0 {
		mark, err = availableMark(table, host)
		if err != nil {
			return nil, nil, err
		}
	}
	gateway := &Gateway{
		Mark:     mark,
		Families: f,
		Table:    table,
	}
	return gateway, additions, nil
}

func (g *Gateway) filters(index int, deferred []netip.Prefix) ([]firewall.GatewayRule, error) {
	var filters []firewall.GatewayRule
	link := &netlink.Device{Index: index}
	for _, ipv6 := range []bool{false, true} {
		if !g.Families.wants(ipv6) {
			continue
		}
		addrs, err := netlink.AddrList(link, family(ipv6))
		if err != nil {
			return nil, err
		}
		for _, addr := range addrs {
			ip, ok := netip.AddrFromSlice(addr.IP)
			if !ok {
				return nil, fmt.Errorf("invalid tunnel address %v", addr)
			}
			filters = append(filters, firewall.GatewayRule{IPv6: ipv6, Kind: firewall.ProtectAddress, Address: ip.String()})
		}
		for _, prefix := range deferred {
			if addr := prefix.Addr(); addr.Is6() == ipv6 {
				rule := firewall.GatewayRule{IPv6: ipv6, Kind: firewall.ProtectAddress, Address: addr.String()}
				if !slices.Contains(filters, rule) {
					filters = append(filters, rule)
				}
			}
		}
		if !ipv6 {
			filters = append(filters, firewall.GatewayRule{Kind: firewall.MarkListener})
		}
		// Insertion at the head restores connmarks before the listener marks a fresh handshake.
		filters = append(filters, firewall.GatewayRule{IPv6: ipv6, Kind: firewall.SaveMark}, firewall.GatewayRule{IPv6: ipv6, Kind: firewall.RestoreMark})
	}
	return filters, nil
}

func enableSourceMark() error {
	const path = "/proc/sys/net/ipv4/conf/all/src_valid_mark"
	current, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(current)) == "1" {
		return err
	}
	return os.WriteFile(path, []byte("1\n"), 0)
}

func (g *Gateway) Install(ctx context.Context, name string, index int, port uint16, rules []RoutingRule, deferred []netip.Prefix, save func() error) error {
	g.Tag, g.Port = "wg-easy-"+rand.Text(), port
	filters, err := g.filters(index, deferred)
	if err != nil {
		return err
	}
	if g.Families.IPv4 {
		if err := enableSourceMark(); err != nil {
			return err
		}
	}
	if err := g.GatewayFilter.Install(ctx, name, filters, save); err != nil {
		return err
	}
	for _, r := range rules {
		live, err := readRules(r.IPv6)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(live, func(other rule) bool { return other.priority == r.Priority }) {
			return occupiedPriority(r.IPv6, r.Priority)
		}
		g.Rules = append(g.Rules, r)
		if err := save(); err != nil {
			return err
		}
		if err := netlink.RuleAdd(g.selector(r)); err != nil {
			// EEXIST is a definitive refusal. With a lost acknowledgement,
			// retain the journal entry until the exact selector is confirmed absent.
			if !errors.Is(err, unix.EEXIST) {
				live, readErr := readRules(r.IPv6)
				if readErr != nil || slices.ContainsFunc(live, func(other rule) bool { return g.matches(other, r) }) {
					return errors.Join(err, readErr)
				}
			}
			g.Rules = g.Rules[:len(g.Rules)-1]
			return errors.Join(err, save())
		}
		live, err = readRules(r.IPv6)
		if err != nil {
			return err
		}
		owned := false
		for _, other := range live {
			if other.priority != r.Priority {
				continue
			}
			if owned || !g.matches(other, r) {
				return occupiedPriority(r.IPv6, r.Priority)
			}
			owned = true
		}
		if !owned {
			return fmt.Errorf("routing rule at priority %d disappeared during installation", r.Priority)
		}
		pair, err := priorities(g.hostRules(live, r.IPv6), r.IPv6)
		if err != nil {
			return err
		}
		if !slices.Contains(pair, r) {
			return fmt.Errorf("%w: main rule changed during installation", ErrPriorities)
		}
	}
	return nil
}

func (g *Gateway) Remove(name string, save func() error) error {
	for len(g.Rules) > 0 {
		last := len(g.Rules) - 1
		if err := g.removeRule(g.Rules[last]); err != nil {
			return err
		}
		g.Rules = g.Rules[:last]
		if err := save(); err != nil {
			return err
		}
	}
	return g.GatewayFilter.Remove(name)
}
