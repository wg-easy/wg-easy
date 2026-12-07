package iputil

import (
	"net"
	"net/netip"
	"strconv"
)

// ZoneIndex resolves the numeric or named scope of an IPv6 address.
func ZoneIndex(zone string) (uint32, error) {
	if zone == "" {
		return 0, nil
	}
	if i, err := strconv.ParseUint(zone, 10, 32); err == nil {
		return uint32(i), nil
	}
	iface, err := net.InterfaceByName(zone)
	if err != nil {
		return 0, err
	}
	return uint32(iface.Index), nil
}

// RequiresIPv6Scope reports whether a UDP destination uses an interface zone.
func RequiresIPv6Scope(addr netip.Addr) bool {
	return addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast()
}
