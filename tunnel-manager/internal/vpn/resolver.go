//go:build !simhost

package vpn

import (
	"context"
	"net"
	"net/netip"
)

func lookupEndpointIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, network, host)
}
