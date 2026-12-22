//go:build linux || simhost

package network

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// MTU detection needs every distinct path and a fallback for peers whose
// endpoint is still unknown. Count missing endpoints before deduplicating.
type mtuInputs struct {
	routeEndpoints
	projectedTunnel    map[netip.AddrPort]bool // True selects the replacement tunnel, false leaves the route uncertain.
	selectedMTU        int
	hookOverride       bool
	disableIPv6        bool
	unknownEndpoint    bool
	markMayChange      bool
	poolsMayDefer      bool
	routesMayDisappear bool
	transportPadding   int
}

func (paths routeEndpoints) mtuInputs(peerCount, padding int) *mtuInputs {
	unknown := len(paths.endpoints) < peerCount
	paths.endpoints = paths.socketEndpoints(slices.Clone(paths.endpoints))
	slices.SortFunc(paths.endpoints, netip.AddrPort.Compare)
	paths.endpoints = slices.Compact(paths.endpoints)
	return &mtuInputs{routeEndpoints: paths, unknownEndpoint: unknown, transportPadding: padding}
}

func (inputs *mtuInputs) samePaths(previous *mtuInputs) bool {
	return previous != nil && inputs.disableIPv6 == previous.disableIPv6 &&
		inputs.listenPort == previous.listenPort && inputs.firewallMark == previous.firewallMark &&
		inputs.transportPadding == previous.transportPadding && inputs.unknownEndpoint == previous.unknownEndpoint &&
		slices.Equal(inputs.endpoints, previous.endpoints)
}

// A live update keeps learned endpoints when a saved address cannot be used.
// ProposedEndpoints records each failure on its peer for the subsequent apply.
func (m *Manager) checkLiveEndpoints(ctx context.Context, name string, s tunnelConfig, staged bool) error {
	padding := s.Device.TransportPadding()
	if staged || s.MTU != 0 {
		padding = 0 // Only active automatic MTU settings need recalculation.
	}
	checkPaths := (staged || len(s.addresses) > 0) && slices.ContainsFunc(s.peers, func(p vpn.Peer) bool { return p.Endpoint != nil })
	if !checkPaths && padding == 0 {
		return nil
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		return err
	}
	if padding > 0 || staged {
		control.ResolveEndpoints(ctx, s.peers)
	}
	device, err := m.readDeviceStats(ctx, name)
	if err != nil {
		return err
	}
	paths := routeEndpoints{listenPort: int(s.Device.ListenPort), firewallMark: device.FirewallMark, userspace: m.generation(name).runtime.daemon != nil}
	peerCount := len(s.peers)
	if s.peers == nil {
		// A device-only save keeps every peer.
		paths.endpoints = device.Endpoints()
		peerCount = len(device.Peers)
	} else {
		var checkMTU func(netip.AddrPort) error
		if staged {
			link, err := m.activeLinkContext(ctx, name)
			if err != nil {
				return err
			}
			checkMTU = paths.stagedEndpointCheck(ctx, link, device, s.DisableIPv6)
		}
		paths.endpoints, _ = control.ProposedEndpoints(ctx, s.peers, device.Peers, func(ep netip.AddrPort) error {
			if err := paths.checkPoolEndpoint(ctx, m.generation(name).link.index, s.addresses, ep); err != nil || checkMTU == nil {
				return err
			}
			return checkMTU(ep)
		})
	}
	if padding == 0 {
		return nil
	}
	inputs := paths.mtuInputs(peerCount, padding)
	inputs.disableIPv6 = s.DisableIPv6
	previous := m.generation(name).base.autoMTU
	if padding != device.TransportPadding {
		// Probe the proposed S4 without inheriting the serving PostUp override.
		previous = nil
	}
	_, err = inputs.proposedMTU(ctx, name, previous)
	return err
}

// A staged reset keeps the link MTU fixed during the peer write. Check
// each new path once. Retained peers can still receive access changes
// even if the serving transport cannot use their new endpoint.
func (paths routeEndpoints) stagedEndpointCheck(ctx context.Context, link *Status, device *vpn.DeviceStats, disableIPv6 bool) func(netip.AddrPort) error {
	checked := make(map[netip.AddrPort]error)
	for _, ep := range device.Endpoints() {
		checked[ep] = nil
	}
	return func(ep netip.AddrPort) error {
		if err, ok := checked[ep]; ok {
			return err
		}
		paths.endpoints = []netip.AddrPort{ep}
		limit, err := paths.mtuInputs(1, device.TransportPadding).detect(ctx, link.Name, disableIPv6)
		if err == nil && link.MTU > limit {
			err = fmt.Errorf("%w: serving MTU %d exceeds the path limit %d with S4=%d", ErrAutomaticMTU, link.MTU, limit, device.TransportPadding)
		}
		checked[ep] = err
		return err
	}
}

func (inputs *mtuInputs) proposedMTU(ctx context.Context, name string, previous *mtuInputs) (int, error) {
	if inputs.samePaths(previous) {
		return previous.selectedMTU, nil
	}
	if previous != nil && previous.hookOverride {
		if inputs.transportPadding == 0 {
			return previous.selectedMTU, nil
		}
		return inputs.checkedLimit(ctx, name, previous.selectedMTU)
	}
	return inputs.detect(ctx, name, inputs.disableIPv6)
}

// A PostUp override survives live saves. Check it against retained paths.
func (inputs *mtuInputs) checkedLimit(ctx context.Context, name string, override int) (int, error) {
	limit, err := inputs.detect(ctx, name, inputs.disableIPv6)
	if err != nil || override == 0 {
		return limit, err
	}
	if override > limit {
		return 0, fmt.Errorf("%w: PostUp MTU %d exceeds the path limit %d with S4=%d", ErrAutomaticMTU, override, limit, inputs.transportPadding)
	}
	return override, nil
}

func (s tunnelConfig) checkColdMTU(ctx context.Context, name string, paths routeEndpoints, routes *routePlan) error {
	padding := s.Device.TransportPadding()
	// With IPv6 enabled the detector clamps an unpadded path to 1280.
	if s.MTU != 0 || !s.DisableIPv6 && padding == 0 {
		return nil
	}
	// Only genuinely passive peers require the roaming default. DNS peers
	// will have a specific address by the time startup configures the MTU.
	peerCount := len(paths.endpoints) + len(routes.passive)
	if peerCount == 0 && len(s.peers) != 0 {
		return nil
	}
	return s.checkInitialMTU(ctx, name, paths.mtuInputs(peerCount, padding))
}

func (s tunnelConfig) checkRestartMTU(ctx context.Context, r *state.HookRecord, paths routeEndpoints) error {
	padding := s.Device.TransportPadding()
	if s.MTU != 0 || padding == 0 && (!s.DisableIPv6 || r.HasDownHooks() || s.Hooks.PreUp != "") {
		// An unpadded dual-stack device clamps to 1280. Down hooks and
		// PreUp can still repair the IPv4 path before MTU selection.
		return nil
	}
	inputs := paths.mtuInputs(len(s.peers), padding)
	inputs.poolsMayDefer = len(paths.replacementRoutes.passive) != 0
	var err error
	if padding != 0 && s.hasRestartHooks(r) {
		// Down hooks can withdraw host routes. Up hooks can choose a mark,
		// and teardown can change which automatic mark is available.
		after := *inputs
		after.routesMayDisappear = r.HasDownHooks()
		if after.routesMayDisappear {
			after.firewallMark = 0
			if s.Hooks.PostUp != "" {
				after.listenPort = 0
			}
		}
		after.markMayChange = s.Hooks.PreUp != "" || s.Hooks.PostUp != "" || paths.firewallMark != 0
		err = s.checkInitialMTU(ctx, r.Name, &after)
	}
	if err == nil {
		err = s.checkInitialMTU(ctx, r.Name, inputs)
	}
	return withMTUGuidance(err)
}

func (m *Manager) liveMTUInputs(ctx context.Context, name string) (*mtuInputs, error) {
	device, err := m.readDeviceStats(ctx, name)
	if err != nil {
		return nil, err
	}
	return m.deviceEndpoints(name, device).mtuInputs(len(device.Peers), device.TransportPadding), nil
}

func (m *Manager) configureMTU(ctx context.Context, name string, mtu int, disableIPv6 bool, previous *mtuInputs) (*mtuInputs, error) {
	if mtu != 0 {
		return nil, m.SetMTU(name, mtu)
	}
	inputs, err := m.liveMTUInputs(ctx, name)
	if err != nil {
		return nil, err
	}
	return m.applyAutomaticMTU(ctx, name, disableIPv6, inputs, previous)
}

// A failed MTU write may have reached the kernel. Keep a working
// automatic MTU on the endpoints retained after the peer update.
func (m *Manager) restoreServingMTU(name string, disableIPv6 bool) (*mtuInputs, error) {
	base := m.generation(name).base
	previous := base.autoMTU
	if previous == nil {
		return nil, m.restoreLinkMTU(name, base.mtu)
	}
	// A plain WireGuard roam can wait for maintenance. Unpadded
	// PostUp overrides also survive a change of endpoint.
	if base.kind == vpn.WireGuard || previous.hookOverride && previous.transportPadding == 0 {
		return previous, m.restoreLinkMTU(name, previous.selectedMTU)
	}
	inputs, err := m.liveMTUInputs(m.sessionContext, name)
	if err != nil {
		return nil, err
	}
	inputs.disableIPv6, inputs.hookOverride = disableIPv6, previous.hookOverride
	if previous.hookOverride {
		inputs.selectedMTU = previous.selectedMTU
	}
	inputs.selectedMTU, err = inputs.checkedLimit(m.sessionContext, name, inputs.selectedMTU)
	if err != nil {
		return nil, err
	}
	return inputs, m.restoreLinkMTU(name, inputs.selectedMTU)
}

// The rollback acknowledgement can be lost too. A fresh observation of
// the same generation at its serving MTU is sufficient to keep it running.
func (m *Manager) restoreLinkMTU(name string, target int) error {
	if err := m.SetMTU(name, target); err != nil {
		if link, readErr := m.activeLink(name); readErr != nil || link.MTU != target {
			return errors.Join(err, readErr)
		}
	}
	return nil
}

func (m *Manager) applyAutomaticMTU(ctx context.Context, name string, disableIPv6 bool, inputs, previous *mtuInputs) (*mtuInputs, error) {
	inputs.disableIPv6 = disableIPv6
	// A failed manual write may have reached the kernel. Even on a cache
	// hit, SetMTU verifies the link and writes only if the value differs.
	if inputs.samePaths(previous) {
		return previous, m.SetMTU(name, previous.selectedMTU)
	}
	mtu, err := inputs.proposedMTU(ctx, name, previous)
	if err != nil {
		return nil, err
	}
	inputs.selectedMTU = mtu
	inputs.hookOverride = previous != nil && previous.hookOverride
	if err := m.SetMTU(name, inputs.selectedMTU); err != nil {
		return nil, err
	}
	return inputs, nil
}

func (m *Manager) refreshPostUpMTU(ctx context.Context, name string, disableIPv6 bool, before int) (*mtuInputs, error) {
	link, err := m.activeLink(name)
	if err != nil {
		return nil, err
	}
	if link.MTU != before {
		// A rebuild must not reinstate an override rejected during rollback.
		// Check the mark, peers and transport padding left by the hook.
		inputs, err := m.liveMTUInputs(ctx, name)
		if err == nil {
			inputs.hookOverride, inputs.selectedMTU, inputs.disableIPv6 = true, link.MTU, disableIPv6
			if inputs.transportPadding > 0 {
				_, err = inputs.checkedLimit(ctx, name, link.MTU)
			}
		}
		return inputs, err
	}
	// The hook can change an underlay route without changing any socket selectors.
	return m.configureMTU(ctx, name, 0, disableIPv6, nil)
}

// MaintainRoutes follows roaming endpoints for both main-table sites and
// automatic MTU. Reconcile sites before looking up the new transport paths.
func (m *Manager) MaintainRoutes(name string) error {
	link := m.generation(name).link
	r := m.generation(name).runtime.record
	previous := m.generation(name).base.autoMTU
	watchMTU := previous != nil && !previous.hookOverride && (previous.unknownEndpoint || len(previous.endpoints) > 0)
	watchPeers := link.routePlan != nil && (len(link.routePlan.passive) > 0 || link.hintsUncertain)
	if r == nil || (!link.watchSites && !watchMTU && !watchPeers) {
		return nil
	}
	device, err := m.deviceStats(name)
	if err != nil {
		return err
	}
	var inputs *mtuInputs
	if watchMTU {
		// Inherited routing hints are not endpoints on the live device.
		inputs = m.deviceEndpoints(name, device).mtuInputs(len(device.Peers), device.TransportPadding)
	}
	var routeErr error
	if link.watchSites {
		routeErr = errors.Join(m.syncRoutePlanWithStats(name, link.routePlan, r.Gateway, device))
	} else if watchPeers {
		inheritEndpoints(device, link.learned)
		hints := link.routePlan.durableHints(device.Peers)
		m.generation(name).link.learned = hints
		if !link.hintsSaved(hints) {
			routeErr = m.rememberLearned(r, hints)
		}
	}
	if inputs != nil {
		var updated *mtuInputs
		updated, err = m.applyAutomaticMTU(m.sessionContext, name, previous.disableIPv6, inputs, previous)
		if err == nil {
			m.generation(name).base.autoMTU = updated
		}
	}
	return errors.Join(routeErr, err)
}

const ipv4Overhead, ipv6Overhead = 60, 80

type mtuLimit struct {
	underlay, overhead int
}

func (l *mtuLimit) consider(path, headers int) {
	if l.underlay == 0 || path-headers < l.underlay-l.overhead {
		l.underlay, l.overhead = path, headers
	}
}

func (l mtuLimit) usable(disableIPv6 bool, padding int) (int, error) {
	underlay, overhead := l.underlay, l.overhead+padding
	mtu := underlay - overhead
	if !disableIPv6 && mtu < 1280 {
		if padding != 0 {
			return 0, fmt.Errorf("%w: path MTU %d minus %d bytes of tunnel overhead (including S4=%d) leaves %d, below the IPv6 minimum of 1280", ErrAutomaticMTU, underlay, overhead, padding, mtu)
		}
		mtu = 1280
	}
	if mtu < 68 {
		return 0, fmt.Errorf("%w: path MTU %d minus %d bytes of tunnel overhead leaves %d, below the IPv4 minimum of 68", ErrAutomaticMTU, underlay, overhead, mtu)
	}
	return mtu, nil
}
