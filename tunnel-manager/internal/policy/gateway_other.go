//go:build !linux

package policy

import (
	"context"
	"errors"
	"net/netip"
)

var errLinux = errors.New("automatic default routes require Linux")

func (Families) Prepare(context.Context, uint32, bool, *Gateway, int) (*Gateway, []RoutingRule, error) {
	return nil, nil, errLinux
}
func (*Gateway) CheckFirewall(context.Context, string, uint16, []netip.Prefix) error { return errLinux }
func (*Gateway) Install(context.Context, string, int, uint16, []RoutingRule, []netip.Prefix, func() error) error {
	return errLinux
}
func (*Gateway) Remove(context.Context, string, func() error) error { return errLinux }
func (*Gateway) Verify(context.Context, string, uint32) error       { return errLinux }
