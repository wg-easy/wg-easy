package policy

import (
	"errors"
	"math"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestUnusedTableSkipsEmptyVRF(t *testing.T) {
	links := []netlink.Link{
		&netlink.Vrf{LinkAttrs: netlink.LinkAttrs{Name: "blue"}, Table: 51820},
		&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: 51822}},
	}
	host := []rule{{l3mdev: true}, {table: 51821}}
	// No route dumps are needed when every table is empty.
	table, err := unusedTable(t.Context(), 51820, nil, reservedTables(links, host), 0)
	if err != nil || table != 51822 {
		t.Fatalf("table %d (%v), want 51822", table, err)
	}
}

func TestAvailableMark(t *testing.T) {
	const preferred = 51820
	masked := rule{hasMark: true, mark: 0x6c, mask: 0xff}
	high := rule{hasMark: true, mask: 0x80000000}
	inverted := rule{hasMark: true, invert: true, mark: 0x80001234, mask: math.MaxUint32}
	for _, tc := range []struct {
		name  string
		rules []rule
		want  uint32 // Zero indicates no solution.
	}{
		{"unused", nil, preferred},
		{"masked in either family", []rule{masked, high}, 0x8000ca6d},
		{"inverted exemption", []rule{masked, high, inverted}, inverted.mark},
		{"conflicting exemptions", []rule{inverted, {hasMark: true, invert: true, mark: 1, mask: 1}}, 0},
		{"every mark excluded", []rule{{hasMark: true, mask: 1}, {hasMark: true, mark: 1, mask: 1}}, 0},
		{"TCP-only rules", []rule{{hasMark: true, mask: 1, ipProtocol: unix.IPPROTO_TCP}, {hasMark: true, mark: 1, mask: 1, ipProtocol: unix.IPPROTO_TCP}}, preferred},
		{"inverted TCP rules", []rule{{invert: true, hasMark: true, mask: 1, ipProtocol: unix.IPPROTO_TCP}, {invert: true, hasMark: true, mark: 1, mask: 1, ipProtocol: unix.IPPROTO_TCP}}, preferred},
		{"inverted UDP rule", []rule{{invert: true, hasMark: true, mark: 1, mask: 1, ipProtocol: unix.IPPROTO_UDP}}, preferred | 1},
		{"only zero allowed", []rule{{hasMark: true, invert: true, mask: math.MaxUint32}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := availableMark(preferred, tc.rules)
			if got != tc.want || (err != nil) != (tc.want == 0) {
				t.Fatalf("got %#x (%v), want %#x", got, err, tc.want)
			}
		})
	}
}

func TestHostRuleBeforeMainAtSamePriority(t *testing.T) {
	main := rule{priority: 32766, table: unix.RT_TABLE_MAIN, suppress: math.MaxUint32, lookup: true}
	host := rule{priority: 32766, table: 100, lookup: true}
	if _, err := priorities([]rule{host, main}, false); !errors.Is(err, ErrPriorities) {
		t.Fatalf("shared priority: %v", err)
	}
	if _, err := priorities([]rule{main, host}, false); err != nil {
		t.Fatal(err)
	}
}
