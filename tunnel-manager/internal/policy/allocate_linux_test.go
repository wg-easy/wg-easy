package policy

import (
	"math"
	"testing"
)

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
