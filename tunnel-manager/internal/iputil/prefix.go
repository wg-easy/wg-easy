// Package iputil parses addresses shared by tunnel settings and firewall rules.
package iputil

import (
	"fmt"
	"net"
	"net/netip"
)

// ParsePrefix accepts host shorthand and preserves the family of mapped IPv6 addresses.
func ParsePrefix(value string) (netip.Prefix, error) {
	if p, err := netip.ParsePrefix(value); err == nil {
		return p.Masked(), nil
	}
	addr, err := netip.ParseAddr(value)
	if err != nil || addr.Zone() != "" {
		return netip.Prefix{}, fmt.Errorf("invalid IP or prefix %q", value)
	}
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

// HostPrefix returns a /32 or /128 for an assigned client address.
// A malformed address, zone or family mismatch yields an invalid prefix.
func HostPrefix(value string, ipv6 bool) netip.Prefix {
	addr, err := netip.ParseAddr(value)
	if err != nil || addr.Zone() != "" || addr.Is6() != ipv6 {
		return netip.Prefix{}
	}
	return netip.PrefixFrom(addr, addr.BitLen())
}

// IPNetFromPrefix preserves the address family and host bits for wgctrl and netlink.
func IPNetFromPrefix(p netip.Prefix) net.IPNet {
	return net.IPNet{IP: p.Addr().AsSlice(), Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen())}
}

// PrefixFromIPNet uses the mask width to distinguish IPv4 stored in 16 bytes
// from an IPv4-mapped IPv6 prefix. Invalid address/mask pairs yield a zero Prefix.
func PrefixFromIPNet(n net.IPNet) netip.Prefix {
	addr, ok := netip.AddrFromSlice(n.IP)
	bits, width := n.Mask.Size()
	if width == net.IPv4len*8 {
		addr = addr.Unmap()
	}
	if !ok || width != addr.BitLen() {
		return netip.Prefix{}
	}
	return netip.PrefixFrom(addr, bits)
}
