package policy

import (
	"context"
	"errors"
	"io"
	"math"

	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/netlinkctx"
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

func unusedTable(ctx context.Context, preferred uint32, supported []int, rules []rule, removingIndex int) (uint32, error) {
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
			var parseErr error
			err := netlinkctx.WalkRouteTable(ctx, uint8(family), table, func(data []byte) bool {
				occupied, parseErr = occupiesTable(data, family, table, removingIndex)
				return !occupied && parseErr == nil
			})
			if parseErr != nil {
				return 0, parseErr
			}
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

// A route without an explicit output device cannot be assumed to disappear
// with the old interface. Check the table attribute even on filtered dumps.
func occupiesTable(data []byte, family int, table uint32, removingIndex int) (bool, error) {
	if len(data) < unix.SizeofRtMsg {
		return false, io.ErrUnexpectedEOF
	}
	msg := nl.DeserializeRtMsg(data)
	if int(msg.Family) != family || msg.Flags&unix.RTM_F_CLONED != 0 {
		return false, nil
	}
	attrs, err := nl.ParseRouteAttr(data[msg.Len():])
	if err != nil {
		return false, err
	}
	id, index := uint32(msg.Table), 0
	for _, attr := range attrs {
		if attr.Attr.Type != unix.RTA_TABLE && attr.Attr.Type != unix.RTA_OIF {
			continue
		}
		if len(attr.Value) != 4 {
			return false, io.ErrUnexpectedEOF
		}
		value := nl.NativeEndian().Uint32(attr.Value)
		if attr.Attr.Type == unix.RTA_TABLE {
			id = value
		} else {
			index = int(value)
		}
	}
	return id == table && (removingIndex == 0 || index != removingIndex), nil
}
