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

func TestSelectsBeforeJumps(t *testing.T) {
	ep := netip.MustParseAddrPort("192.0.2.9:51821")
	prefix := netip.MustParsePrefix("192.0.2.0/24")
	jump := rule{priority: 100, gotoPriority: 200}
	early := rule{priority: 150, lookup: true, table: 254, suppress: math.MaxUint32}
	target := rule{priority: 200, lookup: true, table: 100, suppress: math.MaxUint32}
	main := rule{priority: 32766, lookup: true, table: 254, suppress: math.MaxUint32}
	skip := rule{priority: 100, gotoPriority: main.priority}
	missing := rule{priority: 100, gotoPriority: 175}
	departing := rule{priority: 175, departing: true, lookup: true}
	conditional := rule{priority: 50, gotoPriority: 200, unknownSelector: true}
	for _, tc := range []struct {
		name              string
		rules             []rule
		certain, possible bool
	}{
		{"next rule", []rule{jump, target, main}, true, true},
		{"skip current", []rule{jump, early, target, main}, true, true},
		{"skip proposed", []rule{skip, target, main}, false, false},
		{"chain", []rule{{priority: 50, gotoPriority: 100}, jump, early, target, main}, true, true},
		{"missing target", []rule{missing, target, main}, true, true},
		{"fallthrough reaches current", []rule{missing, early, target, main}, false, false},
		{"departing target", []rule{missing, departing, target, main}, false, true},
		{"changed target", []rule{missing, departing, {priority: 175, nop: true}, target, main}, false, true},
		{"conditional jump to next rule", []rule{conditional, target, main}, true, true},
		{"unknown selector", []rule{conditional, early, target, main}, false, true},
		// The possible first jump could land inside the second jump's skipped range.
		{"overlapping jumps", []rule{conditional, skip, target, main}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := SocketRules{ordered: tc.rules}
			certain, possible := rules.SelectsBefore(100, 254, 0, prefix, ep, 0, 51820, 0)
			if certain != tc.certain || possible != tc.possible {
				t.Errorf("got (%t, %t), want (%t, %t)", certain, possible, tc.certain, tc.possible)
			}
			// Both tables answer, so the MTU walk should see the proposed
			// table on exactly the paths that can capture this endpoint.
			var visited bool
			rules.VisitLookups(ep, 0, 51820, 0, func(l Lookup) bool {
				visited = visited || l.Table == target.table
				return true
			})
			if visited != possible {
				t.Errorf("MTU walk visited proposed table = %t, SelectsBefore possible = %t", visited, possible)
			}
		})
	}
}

// Compare the merged policy walk with every concrete outcome of the unknown
// selectors. Both branches can reach the last lookup, even when an earlier
// table answers only some of the possible flows.
func TestVisitLookupsMatchesConcreteFlows(t *testing.T) {
	ep := netip.MustParseAddrPort("192.0.2.9:51821")
	rules := SocketRules{ordered: []rule{
		{priority: 1, gotoPriority: 4},
		{priority: 2, lookup: true, table: 1},
		{priority: 3, gotoPriority: 5},
		{priority: 4, lookup: true, table: 2},
		{priority: 5, lookup: true, table: 3},
	}}
	for unknown := range 1 << len(rules.ordered) {
		for i := range rules.ordered {
			rules.ordered[i].unknownSelector = unknown&(1<<i) != 0
		}
		for answers := range 1 << 3 {
			var want, got [3]bool
			wantDone := true
			for skip := range 1 << len(rules.ordered) {
				if skip&^unknown != 0 {
					continue // Only unknown selectors can fail to match.
				}
				answered := false
				for priority := 1; priority <= len(rules.ordered); priority++ {
					if skip&(1<<(priority-1)) != 0 {
						continue
					}
					r := rules.ordered[priority-1]
					if r.gotoPriority != 0 {
						priority = int(r.gotoPriority) - 1
						continue
					}
					want[r.table-1] = true
					if answers&(1<<(r.table-1)) != 0 {
						answered = true
						break
					}
				}
				wantDone = wantDone && answered
			}
			done := rules.VisitLookups(ep, 0, 51820, 0, func(lookup Lookup) bool {
				table := lookup.Table
				got[table-1] = true
				return answers&(1<<(table-1)) != 0
			})
			if got != want || done != wantDone {
				t.Fatalf("unknown=%05b answers=%03b: visited %v, complete %v, want %v, complete %v", unknown, answers, got, done, want, wantDone)
			}
		}
	}
}
