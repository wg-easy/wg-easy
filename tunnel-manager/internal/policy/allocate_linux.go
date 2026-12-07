package policy

import (
	"errors"
	"math"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

type markSelector struct{ value, mask uint32 }

func availableMark(preferred uint32, rules []rule) (uint32, error) {
	excluded := []markSelector{{0, math.MaxUint32}} // Zero disables the socket mark.
	var fixed uint32
	for _, r := range rules {
		if !r.hasMark || !r.invert && r.ipProtocol != 0 && r.ipProtocol != unix.IPPROTO_UDP {
			continue
		}
		if !r.invert {
			excluded = append(excluded, markSelector{r.mark, r.mask})
			continue
		}
		// An inverted selector permits only marks that agree on its masked bits.
		if (preferred^r.mark)&fixed&r.mask != 0 {
			return 0, ErrMark
		}
		preferred = preferred&^r.mask | r.mark&r.mask
		fixed |= r.mask
	}
	var choose func(uint32, uint32) uint32
	choose = func(candidate, fixed uint32) uint32 {
		for _, s := range excluded {
			if (candidate^s.value)&s.mask != 0 {
				continue
			}
			free := s.mask &^ fixed
			if free == 0 {
				return 0
			}
			// Any solution must differ on a free bit. Fix one bit per
			// level so masks covering half the mark space need no linear scan.
			bit := free & -free
			if mark := choose(candidate^bit, fixed|bit); mark != 0 {
				return mark
			}
			return choose(candidate, fixed|bit)
		}
		return candidate
	}
	if mark := choose(preferred, fixed); mark != 0 {
		return mark, nil
	}
	return 0, ErrMark
}

func unusedTable(preferred uint32, supported []int, rules []rule, removingIndex int) (uint32, error) {
	used := map[uint32]bool{0: true, unix.RT_TABLE_DEFAULT: true, unix.RT_TABLE_MAIN: true, unix.RT_TABLE_LOCAL: true}
	for _, r := range rules {
		used[r.table] = true
	}
	for table := preferred; ; table++ {
		if used[table] {
			continue
		}
		occupied := false
		for _, family := range supported {
			err := netlink.RouteListFilteredIter(family, &netlink.Route{Table: int(table)}, netlink.RT_FILTER_TABLE, func(route netlink.Route) bool {
				occupied = removingIndex == 0 || route.LinkIndex != removingIndex
				return !occupied
			})
			if err != nil && !errors.Is(err, unix.ENOENT) {
				return 0, err
			}
			if occupied {
				break
			}
		}
		if !occupied {
			return table, nil
		}
	}
}
