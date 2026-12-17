//go:build !linux && !simhost

package network

import (
	"context"
	"errors"
	"net/netip"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/supervisor"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

var errLinuxRequired = errors.New("kernel tunnel interfaces require Linux")

type mtuInputs struct{}

func (m *Manager) observePoolBroadcast(string, []netip.Prefix) func() { return func() {} }

func (m *Manager) watchHookRoutes(string) func() { return func() {} }

func lookupContext(context.Context, int, string) (*Status, error) {
	return nil, errLinuxRequired
}

func (*Manager) checkReplacementDriver(context.Context, *state.HookRecord, *vpn.AmneziaSettings) (*restartDriver, error) {
	return nil, errLinuxRequired
}
func create(context.Context, string, string, string, uint32, *restartDriver, chan<- error) (*supervisor.Process, error) {
	return nil, errLinuxRequired
}
func recoverLegacyStagedLink(context.Context, string, string) error { return errLinuxRequired }
func recoverSockets(string, string) error                           { return errLinuxRequired }
func checkSocketSlots(string, string, vpn.Control) error            { return errLinuxRequired }
func (*Manager) checkSocketPublication(*state.HookRecord, *restartDriver, bool) error {
	return errLinuxRequired
}
func (*Manager) suspendGeneration(string, *state.HookRecord) error { return errLinuxRequired }
func (*Manager) bringUp(*Status) error                             { return errLinuxRequired }
func (*Manager) setMTU(*Status, int) error                         { return errLinuxRequired }
func removeCheckedLink(context.Context, string, func(context.Context) (*Status, error)) error {
	return errLinuxRequired
}

func verifyGateways(context.Context, int, []netip.Prefix) error            { return errLinuxRequired }
func ensureAddress(context.Context, int, netip.Prefix) error               { return errLinuxRequired }
func readDisableIPv6(string) (string, error)                               { return "", errLinuxRequired }
func (*restartDriver) recheck(context.Context, *vpn.AmneziaSettings) error { return errLinuxRequired }
func newLinkDriver(context.Context, string, *vpn.AmneziaSettings) (*restartDriver, error) {
	return nil, errLinuxRequired
}
func (*routePlan) syncRoutes(*linkBatch, routeState, routeState, routeEndpoints) (error, error) {
	return nil, errLinuxRequired
}
func (*Manager) filterServingRoutes(*routePlan, *state.HookRecord, vpn.SourceOwners) error {
	return errLinuxRequired
}
func (*routePlan) checkNumericDefaults(context.Context, int) error { return errLinuxRequired }
func (*routePlan) checkLearnedSites(context.Context, int, routeEndpoints, hookRouteChanges) error {
	return errLinuxRequired
}
func (routeEndpoints) checkZones(context.Context) error { return errLinuxRequired }
func checkPoolRoutes(context.Context, int, []netip.Prefix, routeEndpoints, bool, hookRouteChanges) error {
	return errLinuxRequired
}
func (routeEndpoints) checkStartedPools(context.Context, int, []netip.Prefix) error {
	return errLinuxRequired
}
func (m *Manager) restoreServingMTU(string, tunnelConfig, *vpn.AmneziaSettings) (*mtuInputs, error) {
	return nil, errLinuxRequired
}
func (m *Manager) checkLiveEndpoints(context.Context, string, tunnelConfig, bool) (int, error) {
	return 0, errLinuxRequired
}
func (m *Manager) lowerMTU(string, int) error { return errLinuxRequired }
func (m *Manager) preparePaddingIncrease(context.Context, string, tunnelConfig) error {
	return errLinuxRequired
}
func (tunnelConfig) checkColdMTU(context.Context, string, routeEndpoints, *routePlan) error {
	return errLinuxRequired
}
func (m *Manager) checkRestartMTU(context.Context, *state.HookRecord, tunnelConfig, routeEndpoints) error {
	return errLinuxRequired
}
func (m *Manager) configureMTU(context.Context, string, int, bool, *mtuInputs) (*mtuInputs, error) {
	return nil, errLinuxRequired
}
func (m *Manager) MaintainRoutes(string) error { return nil } // No running Linux links.
func (m *Manager) refreshPostUpMTU(context.Context, string, bool, int) (*mtuInputs, error) {
	return nil, errLinuxRequired
}
