package policy

import (
	"context"
	"errors"
	"io"
	"math"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/netlinkctx"
	"golang.org/x/sys/unix"
)

type markSelector struct{ value, mask uint32 }

// Inverting the whole rule changes whether a non-UDP selector matches,
// never whether its match depends on the UDP socket mark.
func (r rule) usesUDPMark() bool {
	return !r.nop && r.hasMark && r.mask != 0 && (r.ipProtocol == 0 || r.ipProtocol == unix.IPPROTO_UDP)
}

func availableMark(preferred uint32, rules []rule) (uint32, error) {
	excluded := []markSelector{{0, math.MaxUint32}} // Zero disables the socket mark.
	var fixed uint32
	for _, r := range rules {
		if !r.usesUDPMark() {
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

// The shared l3mdev rule does not name individual VRF tables. Even an
// empty table on a down VRF belongs to that device.
func reservedTables(links []netlink.Link, rules []rule) map[uint32]bool {
	used := map[uint32]bool{0: true, unix.RT_TABLE_DEFAULT: true, unix.RT_TABLE_MAIN: true, unix.RT_TABLE_LOCAL: true}
	for _, r := range rules {
		used[r.table] = true
	}
	for _, link := range links {
		if vrf, ok := link.(*netlink.Vrf); ok {
			used[vrf.Table] = true
		}
	}
	return used
}

func unusedTable(ctx context.Context, preferred uint32, supported []int, used map[uint32]bool, removingIndex int) (uint32, error) {
	for table := preferred; ; table++ {
		if used[table] {
			continue
		}
		occupied := false
		for _, family := range supported {
			err := walkTable(ctx, family, table, func(_ *nl.RtMsg, index int) bool {
				// A route without an explicit output device cannot be assumed
				// to disappear with the old interface.
				occupied = removingIndex == 0 || index != removingIndex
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

// Check the table attribute even on filtered dumps, both when allocating
// the gateway table and verifying its contents after installation.
func walkTable(ctx context.Context, family int, table uint32, visit func(*nl.RtMsg, int) bool) error {
	var parseErr error
	err := netlinkctx.WalkRouteTable(ctx, uint8(family), table, func(data []byte) bool {
		var more bool
		more, parseErr = visitTableRoute(data, family, table, visit)
		return more && parseErr == nil
	})
	return errors.Join(err, parseErr)
}

func visitTableRoute(data []byte, family int, table uint32, visit func(*nl.RtMsg, int) bool) (bool, error) {
	if len(data) < unix.SizeofRtMsg {
		return false, io.ErrUnexpectedEOF
	}
	msg := nl.DeserializeRtMsg(data)
	if int(msg.Family) != family || msg.Flags&unix.RTM_F_CLONED != 0 {
		return true, nil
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
	return id != table || visit(msg, index), nil
}
