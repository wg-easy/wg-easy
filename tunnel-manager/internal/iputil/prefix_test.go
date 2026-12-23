package iputil

import (
	"net"
	"net/netip"
	"testing"
)

func TestPrefixFromIPNet(t *testing.T) {
	ip := net.ParseIP("192.0.2.7") // net.ParseIP stores IPv4 in 16 bytes.
	for _, tc := range []struct {
		name string
		net  net.IPNet
		want netip.Prefix
	}{
		{"short IPv4", net.IPNet{IP: ip.To4(), Mask: net.CIDRMask(24, 32)}, netip.MustParsePrefix("192.0.2.7/24")},
		{"long IPv4", net.IPNet{IP: ip, Mask: net.CIDRMask(24, 32)}, netip.MustParsePrefix("192.0.2.7/24")},
		{"mapped IPv6", net.IPNet{IP: ip, Mask: net.CIDRMask(120, 128)}, netip.MustParsePrefix("::ffff:192.0.2.7/120")},
		{"IPv6 default", net.IPNet{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}, netip.MustParsePrefix("::/0")},
		{"non-contiguous mask", net.IPNet{IP: ip, Mask: net.IPMask{255, 0, 255, 0}}, netip.Prefix{}},
		{"missing mask", net.IPNet{IP: ip}, netip.Prefix{}},
		{"wrong family", net.IPNet{IP: net.IPv6loopback, Mask: net.CIDRMask(32, 32)}, netip.Prefix{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PrefixFromIPNet(tc.net)
			if got != tc.want {
				t.Fatalf("prefix = %v, want %v", got, tc.want)
			}
			if got.IsValid() {
				n := IPNetFromPrefix(got)
				if len(n.IP)*8 != got.Addr().BitLen() || PrefixFromIPNet(n) != got {
					t.Errorf("round trip changed %v to IP %x, mask %x", got, []byte(n.IP), []byte(n.Mask))
				}
			}
		})
	}
}
