package firewall

import (
	"context"
	"errors"
	"os/exec"
	"slices"
)

func (g *GatewayFilter) run(ctx context.Context, name string, r GatewayRule, action string) error {
	args, err := r.args(name, g, action)
	if err != nil {
		return err
	}
	t := table{ipv6: r.IPv6}
	_, err = t.run(ctx, args...)
	return err
}

func (g *GatewayFilter) exists(ctx context.Context, name string, r GatewayRule) (bool, error) {
	err := g.run(ctx, name, r, "-C")
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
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
		if err := g.run(ctx, name, r, "-I"); err != nil {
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
			if err := g.run(ctx, name, r, "-D"); err != nil {
				return err
			}
		}
	}
	return nil
}
