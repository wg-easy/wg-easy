package firewall

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
)

func (g *GatewayFilter) run(ctx context.Context, name string, r GatewayRule, action string) (string, error) {
	args, err := r.args(name, g, action)
	if err != nil {
		return "", err
	}
	t := table{ipv6: r.IPv6}
	return t.run(ctx, args...)
}

func (g *GatewayFilter) exists(ctx context.Context, name string, r GatewayRule) (bool, error) {
	out, err := g.run(ctx, name, r, "-C")
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 {
		return err == nil, err
	}
	missing := (table{ipv6: r.IPv6}).binary() + ": Bad rule (does a matching rule exist in that chain?)."
	if slices.Contains(strings.Split(out, "\n"), missing) {
		return false, nil
	}
	// Legacy xtables can also report a missing target on the first check.
	// Tagged rules sharing a chain have distinct targets, except the DROP
	// rules for individual protected addresses. iptables may add /32 or /128.
	listing, listErr := g.run(ctx, name, r, "-S")
	if listErr != nil {
		return false, errors.Join(err, listErr)
	}
	args, _ := r.args(name, g, "-C")
	target := args[slices.Index(args, "-j")+1]
	for line := range strings.SplitSeq(listing, "\n") {
		if !strings.Contains(line, g.Tag) {
			continue
		}
		fields := ruleArgs(line)
		jump := slices.Index(fields, "-j")
		if jump < 0 || jump+1 == len(fields) {
			return false, err
		}
		if fields[jump+1] != target {
			continue
		}
		if r.Kind == ProtectAddress {
			dst := slices.Index(fields, "-d")
			if dst < 0 || dst+1 == len(fields) {
				return false, err
			}
			addr, _, _ := strings.Cut(fields[dst+1], "/")
			ip, parseErr := netip.ParseAddr(addr)
			if parseErr != nil {
				return false, err
			}
			if ip.String() != r.Address {
				continue
			}
		}
		return false, err
	}
	return false, nil
}

func (g *GatewayFilter) Install(ctx context.Context, name string, filters []GatewayRule, save func() error) error {
	// The random tag identifies the whole batch. Verify all cleanup commands
	// work before persisting the claim, then insert in precedence order.
	for _, r := range filters {
		exists, err := g.exists(ctx, name, r)
		if err != nil {
			return err
		}
		if exists {
			return errors.New("gateway firewall tag is already in use")
		}
	}
	g.Filters = filters
	if err := save(); err != nil {
		return err
	}
	for _, r := range filters {
		if _, err := g.run(ctx, name, r, "-I"); err != nil {
			return err
		}
	}
	return nil
}

func (g *GatewayFilter) Remove(name string) error {
	ctx := context.Background()
	for _, r := range slices.Backward(g.Filters) {
		exists, err := g.exists(ctx, name, r)
		if err != nil {
			return err
		}
		if exists {
			if _, err := g.run(ctx, name, r, "-D"); err != nil {
				return err
			}
		}
	}
	return nil
}

// Keep incoming packets out of the filter table while PostUp may be
// inserting rules above the manager's INPUT and FORWARD guards.
func postUpGuard(id uint64, ipv6 bool) *GatewayFilter {
	g := &GatewayFilter{
		Tag:     fmt.Sprintf("wg-easy-post-up-%016x", id),
		Filters: []GatewayRule{{Kind: blockPostUp}},
	}
	if ipv6 {
		g.Filters = append(g.Filters, GatewayRule{Kind: blockPostUp, IPv6: true})
	}
	return g
}

func CheckPostUpGuard(ctx context.Context, ipv6 bool) error {
	for _, t := range tables("", ipv6) {
		if _, err := t.run(ctx, "-t", "raw", "-S", "PREROUTING"); err != nil {
			return err
		}
	}
	return nil
}

func InstallPostUpGuard(ctx context.Context, name string, ipv6 bool, id uint64, save func() error) error {
	g := postUpGuard(id, ipv6)
	return g.Install(ctx, name, g.Filters, save)
}

func RemovePostUpGuard(name string, ipv6 bool, id uint64) error {
	return postUpGuard(id, ipv6).Remove(name)
}
