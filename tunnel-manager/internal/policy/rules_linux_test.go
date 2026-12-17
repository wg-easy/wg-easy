package policy

import (
	"math"
	"net/netip"
	"testing"
)

func TestSelectsBeforeUnknownSourcePort(t *testing.T) {
	ep := netip.MustParseAddrPort("192.0.2.9:51821")
	prefix := netip.MustParsePrefix("192.0.2.0/24")
	for _, tc := range []struct {
		first, second     uint32
		port              uint16
		certain, possible bool
	}{
		{100, 254, 0, false, true},
		{100, 254, 51820, true, true},
		{100, 254, 51819, false, false},
		{254, 100, 0, false, true},
		{254, 100, 51820, false, false},
		{254, 100, 51819, true, true},
	} {
		rules := SocketRules{ordered: []rule{
			{lookup: true, table: tc.first, suppress: math.MaxUint32, sourcePort: portSelector{low: 51820, high: 51820}},
			{lookup: true, table: tc.second, suppress: math.MaxUint32},
		}}
		certain, possible := rules.SelectsBefore(100, 254, 0, prefix, ep, 0, tc.port, 0)
		if certain != tc.certain || possible != tc.possible {
			t.Errorf("table %d first, port %d: got (%t, %t), want (%t, %t)", tc.first, tc.port, certain, possible, tc.certain, tc.possible)
		}
	}
}
