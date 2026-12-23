//go:build !linux && !simhost

package policy

import "context"

func (Families) Prepare(context.Context, uint32, bool, *Gateway, int) (*Gateway, []RoutingRule, error) {
	return nil, nil, errLinux
}
