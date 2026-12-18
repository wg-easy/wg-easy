//go:build simhost

package network

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func (paths routeEndpoints) checkZones(ctx context.Context) error {
	control := vpn.Control{Userspace: paths.userspace}
	for _, ep := range paths.endpoints {
		addr := paths.socketAddress(ep.Addr())
		if err := control.CheckEndpointZone(ctx, addr, paths.futureInterface); err != nil {
			return fmt.Errorf("%w: %w", ErrRouteConflict, err)
		}
		if paths.departingIndex != 0 && addr.Zone() != "" && addr.Zone() != paths.futureInterface {
			scope, err := iputil.ZoneIndex(ctx, addr.Zone())
			if err != nil {
				return err
			}
			if int(scope) == paths.departingIndex {
				return fmt.Errorf("peer endpoint %s uses the departing interface: %w", ep, ErrRouteConflict)
			}
		}
	}
	return nil
}

func checkCoveredPool(ctx context.Context, _ int, gateway netip.Prefix, paths routeEndpoints, _ bool, _ hookRouteChanges) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	route, err := simhost.ReadUplink()
	if err != nil {
		return err
	}
	pool := gateway.Masked()
	want := map[netip.Prefix]bool{pool: true}
	blocked := make(map[netip.Prefix]netip.Addr)
	for _, ep := range paths.endpoints {
		addr := ep.Addr().WithZone("")
		live := make(routeSnapshot)
		if route.Matches(ep, paths.listenPort, paths.firewallMark) {
			live[route.Prefix.Masked()] = []liveRoute{{offTunnel: true}}
		}
		live.blockedPrefixes(addr, 0, want, 0, func() int { return -1 }, blocked)
	}
	if endpoint, ok := blocked[pool]; ok {
		return fmt.Errorf("address pool %s would install a %w to peer endpoint %s", pool, ErrRouteConflict, endpoint)
	}
	return nil
}

func (paths routeEndpoints) checkStartedPools(ctx context.Context, index int, addresses []netip.Prefix) error {
	return checkPoolRoutes(ctx, index, addresses, paths, false, hookRouteChanges{})
}

func (s tunnelConfig) checkInitialMTU(ctx context.Context, name string, inputs *mtuInputs) error {
	_, err := inputs.detect(ctx, name, s.DisableIPv6)
	return err
}

func (inputs mtuInputs) detect(ctx context.Context, _ string, disableIPv6 bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	route, err := simhost.ReadUplink()
	if err != nil {
		return 0, err
	}
	link, err := simhost.Read()
	if err != nil {
		return 0, err
	}
	const defaultMTU = 1500
	var limit mtuLimit
	if inputs.unknownEndpoint || len(inputs.endpoints) == 0 {
		limit.consider(defaultMTU, ipv6Overhead)
	}
	for _, ep := range inputs.endpoints {
		mtu := defaultMTU
		if route.Matches(ep, inputs.listenPort, inputs.firewallMark) && route.MTU > 0 {
			mtu = route.MTU
			// A more-specific connected prefix hides this uplink until
			// the link which owns the prefix is removed.
			if link != nil && link.Index != inputs.departingIndex {
				for _, prefix := range link.Addresses {
					if prefix.Bits() > route.Prefix.Bits() && prefix.Contains(ep.Addr().WithZone("")) {
						mtu = defaultMTU
					}
				}
			}
		}
		headers := ipv4Overhead
		if ep.Addr().Is6() {
			headers = ipv6Overhead
		}
		limit.consider(mtu, headers)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return limit.usable(disableIPv6, inputs.transportPadding)
}
