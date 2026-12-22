//go:build simhost

package policy

import "context"

// The simulated namespace reserves all socket marks. Never probe the
// test runner's routing policy to prepare an automatic gateway.
func (Families) Prepare(context.Context, uint32, bool, *Gateway, int) (*Gateway, []RoutingRule, error) {
	return nil, nil, ErrMark
}
