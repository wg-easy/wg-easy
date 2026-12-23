//go:build !simhost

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

	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/netlinkctx"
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
func (f Families) Prepare(ctx context.Context, currentMark uint32, disableIPv6 bool, previous *Gateway, removingIndex int) (*Gateway, []RoutingRule, error) {
	var host []rule
	var supported []int
	var additions []RoutingRule
	for _, ipv6 := range []bool{false, true} {
		rules, err := readRules(ctx, ipv6)
		if err != nil {
			if ipv6 && disableIPv6 && !f.IPv6 && (errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.EOPNOTSUPP)) {
				continue
			}
			return nil, nil, err
		}
		rules = previous.hostRules(rules, ipv6)
		if currentMark != 0 && f != (Families{}) {
			if err := checkSocketMark(ctx, currentMark, rules, ipv6, removingIndex); err != nil {
				return nil, nil, err
			}
		}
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
	links, err := netlinkctx.LinkList(ctx)
	if err != nil {
		return nil, nil, err
	}
	table, err := unusedTable(ctx, preferred, supported, reservedTables(links, host), removingIndex)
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
	if f.IPv4 {
		if err := sourceMark(false); err != nil {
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

func (g *Gateway) prepareFilters(ctx context.Context, index int, port uint16, deferred []netip.Prefix) ([]firewall.GatewayRule, error) {
	g.Tag, g.Port = "wg-easy-"+rand.Text(), port
	var filters []firewall.GatewayRule
	for _, ipv6 := range []bool{false, true} {
		if !g.Families.wants(ipv6) {
			continue
		}
		if index != 0 {
			addrs, err := netlinkctx.AddrList(ctx, index, family(ipv6))
			if err != nil {
				return nil, err
			}
			for _, addr := range addrs {
				filters = append(filters, firewall.GatewayRule{IPv6: ipv6, Kind: firewall.ProtectAddress, Address: addr.Addr().String()})
			}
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

// Check the planned addresses before the replacement link exists. Both now
// and during installation, xtables parses the exact matches and targets.
func (g *Gateway) CheckFirewall(ctx context.Context, name string, port uint16, addresses []netip.Prefix) error {
	if err := firewall.CheckGatewayTables(ctx, g.Families.IPv4, g.Families.IPv6); err != nil {
		return err
	}
	filters, err := g.prepareFilters(ctx, 0, port, addresses)
	if err != nil {
		return err
	}
	return g.GatewayFilter.CheckInstall(ctx, name, filters)
}

// A prepared replacement must be able to set this knob after teardown.
// Merely opening it for writing leaves the serving namespace unchanged.
func sourceMark(enable bool) error {
	const path = "/proc/sys/net/ipv4/conf/all/src_valid_mark"
	current, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(current)) == "1" {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if enable {
		_, err = file.WriteString("1\n")
	}
	return errors.Join(err, file.Close())
}

func (g *Gateway) Install(ctx context.Context, name string, index int, port uint16, rules []RoutingRule, deferred []netip.Prefix, save func() error) error {
	filters, err := g.prepareFilters(ctx, index, port, deferred)
	if err != nil {
		return err
	}
	if g.Families.IPv4 {
		if err := sourceMark(true); err != nil {
			return err
		}
	}
	if err := g.GatewayFilter.Install(ctx, name, filters, save); err != nil {
		return err
	}
	for _, r := range rules {
		live, err := readRules(ctx, r.IPv6)
		if err != nil {
			return err
		}
		if err := checkPriority(live, r.IPv6, r.Priority); err != nil {
			return err
		}
		g.Rules = append(g.Rules, r)
		if err := save(); err != nil {
			return err
		}
		// If cancellation happened during the journal write, no request
		// was sent. Drop that claim just as for a confirmed collision.
		err = ctx.Err()
		if err == nil {
			err = g.changeRule(ctx, unix.RTM_NEWRULE, r)
			// A lost acknowledgement requires proof of absence before
			// releasing ownership of this exact selector.
			if err != nil && !errors.Is(err, unix.EEXIST) {
				live, readErr := readRules(ctx, r.IPv6)
				if readErr != nil || slices.ContainsFunc(live, func(other rule) bool { return g.matches(other, r) }) {
					return errors.Join(err, readErr)
				}
			}
		}
		if err != nil {
			g.Rules = g.Rules[:len(g.Rules)-1]
			return errors.Join(err, save())
		}
		if err := g.verifyRules(ctx, r.IPv6); err != nil {
			return err
		}
	}
	return g.verifyRouting(ctx, index)
}

// The route manager verifies the default's attributes. Recheck that the
// allocated table still contains only that default and that both rules
// coexist in the same family snapshot, including after a dual-stack install.
func (g *Gateway) verifyRouting(ctx context.Context, index int) error {
	links, err := netlinkctx.LinkList(ctx)
	if err != nil {
		return err
	}
	if reservedTables(links, nil)[g.Table] {
		return fmt.Errorf("%w: automatic gateway table %d is reserved", ErrRouteConflict, g.Table)
	}
	for _, ipv6 := range []bool{false, true} {
		if !g.Families.wants(ipv6) {
			// The socket mark also applies to the other outer family.
			if err := g.verifyRules(ctx, ipv6); err != nil {
				return err
			}
			continue
		}
		var valid bool
		err := walkTable(ctx, family(ipv6), g.Table, func(msg *nl.RtMsg, output int) bool {
			valid = !valid && output == index && msg.Type == unix.RTN_UNICAST && msg.Protocol == RouteProtocol &&
				msg.Dst_len == 0 && msg.Src_len == 0 && msg.Tos == 0
			return valid // The first unexpected route invalidates the table.
		})
		if err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}
		if !valid {
			prefix := "0.0.0.0/0"
			if ipv6 {
				prefix = "::/0"
			}
			return fmt.Errorf("%w: expected only %s via link %d in automatic gateway table %d", ErrRouteConflict, prefix, index, g.Table)
		}
		if err := g.verifyRules(ctx, ipv6); err != nil {
			return err
		}
	}
	return nil
}

func (g *Gateway) verifyRules(ctx context.Context, ipv6 bool) error {
	live, err := readRules(ctx, ipv6)
	if err != nil {
		if ipv6 && !g.Families.IPv6 && (errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.EOPNOTSUPP)) {
			return nil
		}
		return err
	}
	if !g.Families.wants(ipv6) {
		return checkSocketMark(ctx, g.Mark, live, ipv6, 0)
	}
	for _, r := range g.Rules {
		if r.IPv6 != ipv6 {
			continue
		}
		owned := false
		for _, other := range live {
			if other.priority != r.Priority {
				continue
			}
			if owned || !g.matches(other, r) {
				return occupiedPriority(ipv6, r.Priority)
			}
			owned = true
		}
		if !owned {
			return fmt.Errorf("routing rule at priority %d disappeared during installation", r.Priority)
		}
	}
	host := g.hostRules(live, ipv6)
	if err := checkSocketMark(ctx, g.Mark, host, ipv6, 0); err != nil {
		return err
	}
	if reservedTables(nil, host)[g.Table] {
		return fmt.Errorf("%w: %s host rule references automatic gateway table %d", ErrRouteConflict, familyName(ipv6), g.Table)
	}
	pair, err := priorities(host, ipv6)
	if err != nil {
		return err
	}
	for _, r := range g.Rules {
		if r.IPv6 == ipv6 && !slices.Contains(pair, r) {
			return fmt.Errorf("%w: main rule changed during installation", ErrPriorities)
		}
	}
	return nil
}

// PostUp can replace a tagged rule, take over a priority or change the
// socket selector after the initial installation was verified.
func (g *Gateway) Verify(ctx context.Context, name string, index int, mark uint32) error {
	if g.Mark != mark {
		return fmt.Errorf("gateway mark changed on %s: expected %d, got %d", name, g.Mark, mark)
	}
	if err := g.verifyRouting(ctx, index); err != nil {
		return err
	}
	return g.GatewayFilter.Verify(ctx, name)
}

func (g *Gateway) CheckRemoval(ctx context.Context, name string) error {
	for _, rule := range g.Rules {
		if _, err := g.removableRule(ctx, rule); err != nil {
			return err
		}
	}
	return g.GatewayFilter.CheckRemoval(ctx, name)
}

func (g *Gateway) Remove(ctx context.Context, name string, save func() error) error {
	for len(g.Rules) > 0 {
		last := len(g.Rules) - 1
		if err := g.removeRule(ctx, g.Rules[last]); err != nil {
			return err
		}
		g.Rules = g.Rules[:last]
		if err := save(); err != nil {
			return err
		}
	}
	return g.GatewayFilter.Remove(ctx, name)
}
