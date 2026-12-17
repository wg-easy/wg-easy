package iputil

import (
	"context"
	"net/netip"
	"strconv"
)

// ZoneIndex resolves the numeric or named scope of an IPv6 address.
func ZoneIndex(ctx context.Context, zone string) (uint32, error) {
	if zone == "" {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	i, err := strconv.ParseUint(zone, 10, 32)
	if err != nil {
		return zoneIndex(ctx, 0, zone)
	}
	if i == 0 {
		return 0, nil
	}
	return zoneIndex(ctx, int(i), "")
}

// RequiresIPv6Scope reports whether a UDP destination uses an interface zone.
func RequiresIPv6Scope(addr netip.Addr) bool {
	return addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast()
}
