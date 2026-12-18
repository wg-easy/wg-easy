//go:build linux || simhost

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

var errRuleMissing = errors.New("firewall rule does not exist")

func (g *GatewayFilter) run(ctx context.Context, name string, r GatewayRule, action string) (string, error) {
	args, err := r.args(name, g, action)
	if err != nil {
		return "", err
	}
	t := table{ipv6: r.IPv6}
	return t.run(ctx, args...)
}

func (g *GatewayFilter) exists(ctx context.Context, name string, r GatewayRule, removing bool) (bool, error) {
	out, err := g.run(ctx, name, r, "-C")
	if errors.Is(err, errRuleMissing) {
		return false, nil
	}
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || (exit.ExitCode() != 1 && !(removing && exit.ExitCode() == 2)) {
		return err == nil, err
	}
	missing := (table{ipv6: r.IPv6}).binary() + ": Bad rule (does a matching rule exist in that chain?)."
	if slices.Contains(strings.Split(out, "\n"), missing) {
		return false, nil
	}
	if !removing {
		// Legacy xtables also reports a missing target for a valid rule
		// that isn't installed. A listing cannot verify the extensions.
		t := table{ipv6: r.IPv6}
		if !slices.Contains(strings.Split(out, "\n"), t.binary()+": No chain/target/match by that name.") {
			return false, err
		}
		args, _ := r.args(name, g, "-I")
		batch := newTableBatch(args[1])
		batch.rule(args[2], args[3], args[4:]...)
		if probe := batch.restore(ctx, t, "--test"); probe != nil {
			return false, errors.Join(err, probe)
		}
	}
	// For cleanup, a hook may have removed the rule and its match extension.
	// A parse failure alone cannot establish whether the rule still exists.
	// Tagged rules sharing a chain can have the same target. Match the
	// protected address and distinguish the legacy UDP-wide restore.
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
		if r.Kind == "restore-mark" && slices.Contains(fields, "--dport") {
			// A newer, port-scoped rule can still be awaiting withdrawal.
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

func (g *GatewayFilter) CheckInstall(ctx context.Context, name string, filters []GatewayRule) error {
	for _, r := range filters {
		exists, err := g.exists(ctx, name, r, false)
		if err != nil {
			return err
		}
		if exists {
			return errors.New("gateway firewall tag is already in use")
		}
	}
	return nil
}

func (g *GatewayFilter) Install(ctx context.Context, name string, filters []GatewayRule, save func() error) error {
	// Verify all cleanup commands before persisting the claim.
	if err := g.CheckInstall(ctx, name, filters); err != nil {
		return err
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
	return g.Verify(ctx, name)
}

func (g *GatewayFilter) Verify(ctx context.Context, name string) error {
	for _, r := range g.Filters {
		present, err := g.exists(ctx, name, r, false)
		if err != nil {
			return err
		}
		if !present {
			return fmt.Errorf("%s missing rule %s for %s", (table{ipv6: r.IPv6}).binary(), r.Kind, name)
		}
	}
	return nil
}

func (g *GatewayFilter) CheckRemoval(ctx context.Context, name string) error {
	return g.remove(ctx, name, false)
}

func (g *GatewayFilter) Remove(ctx context.Context, name string) error {
	return g.remove(ctx, name, true)
}

func (g *GatewayFilter) remove(ctx context.Context, name string, apply bool) error {
	for _, r := range slices.Backward(g.Filters) {
		exists, err := g.exists(ctx, name, r, true)
		if err != nil {
			return err
		}
		if exists && apply {
			if _, err := g.run(ctx, name, r, "-D"); err != nil {
				return err
			}
			// Keep the journal claim until this exact selector is absent.
			if present, err := g.exists(ctx, name, r, true); err != nil {
				return err
			} else if present {
				return fmt.Errorf("%s rule %s for %s survived withdrawal", (table{ipv6: r.IPv6}).binary(), r.Kind, name)
			}
		}
	}
	return nil
}

// Keep incoming packets out of the filter table while PostUp may be
// inserting rules above the manager's INPUT and FORWARD guards.
func postUpGuard(id uint64, ipv6, outbound bool) *GatewayFilter {
	g := &GatewayFilter{Tag: fmt.Sprintf("wg-easy-post-up-%016x", id)}
	for _, t := range tables("", ipv6) {
		g.Filters = append(g.Filters, GatewayRule{Kind: blockPostUp, IPv6: t.ipv6})
		// An address change must also block traffic to the new owner
		// when PostUp inserts an OUTPUT or FORWARD accept.
		if outbound {
			g.Filters = append(g.Filters, GatewayRule{Kind: blockPostUpOutput, IPv6: t.ipv6})
		}
	}
	return g
}

func CheckPostUpGuard(ctx context.Context, name string, ipv6, outbound bool, id uint64) error {
	for _, t := range tables("", ipv6) {
		if _, err := t.run(ctx, "-t", "raw", "-S", "PREROUTING"); err != nil {
			return err
		}
	}
	g := postUpGuard(id, ipv6, outbound)
	return g.CheckInstall(ctx, name, g.Filters)
}

// Check the chains the automatic gateway needs before retiring the serving link.
func CheckGatewayTables(ctx context.Context, ipv4, ipv6 bool) error {
	for _, t := range tables("", ipv6) {
		if !t.ipv6 && !ipv4 {
			continue
		}
		for _, chain := range [][2]string{{"raw", "PREROUTING"}, {"mangle", "PREROUTING"}, {"mangle", "POSTROUTING"}} {
			if _, err := t.run(ctx, "-t", chain[0], "-S", chain[1]); err != nil {
				return err
			}
		}
	}
	return nil
}

func InstallPostUpGuard(ctx context.Context, name string, ipv6, outbound bool, id uint64, save func() error) error {
	g := postUpGuard(id, ipv6, outbound)
	return g.Install(ctx, name, g.Filters, save)
}

func RemovePostUpGuard(ctx context.Context, name string, ipv6, outbound bool, id uint64) error {
	return postUpGuard(id, ipv6, outbound).Remove(ctx, name)
}
