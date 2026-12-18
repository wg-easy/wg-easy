//go:build linux || simhost

package network

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
)

func (t routeTable) defaultPrefix() netip.Prefix {
	if t.ipv6 {
		return defaultIPv6
	}
	return defaultIPv4
}

func (r routeState) sortedTables() []routeTable {
	return slices.SortedFunc(maps.Keys(r), func(a, b routeTable) int {
		return cmp.Or(cmp.Compare(a.id, b.id), a.defaultPrefix().Addr().Compare(b.defaultPrefix().Addr()))
	})
}

func (t routeTable) metric() uint32 {
	if t.ipv6 {
		return 1024
	}
	// Linux treats priority zero as a wildcard on IPv4 route deletion.
	return 1
}

// Check defaults against the routes that survive deletion of the old link.
// A hook can put routes in any table, including ones wg-easy does not own.
func (p *routePlan) checkNumericDefaults(ctx context.Context, index int) error {
	var removedNexthops map[uint32]bool
	for _, table := range p.entries.sortedTables() {
		prefix := table.defaultPrefix()
		if !p.entries[table][prefix] {
			continue
		}
		live, err := table.read(ctx, index, false)
		if err != nil {
			return fmt.Errorf("read routing table %d: %w", table.id, err)
		}
		metric := table.metric()
		for _, entry := range live[prefix] {
			if entry.removedWithLink || entry.metric > metric {
				continue
			}
			if index != 0 && entry.nextHopID != 0 {
				if removedNexthops == nil {
					removedNexthops, err = nexthopsRemovedWithLink(ctx, index)
					if err != nil {
						return fmt.Errorf("read nexthops for table %d: %w", table.id, err)
					}
				}
				if removedNexthops[entry.nextHopID] {
					continue
				}
			}
			return fmt.Errorf("cannot restart with %s in table %d: %w at metric %d", prefix, table.id, ErrRouteConflict, entry.metric)
		}
	}
	return nil
}
