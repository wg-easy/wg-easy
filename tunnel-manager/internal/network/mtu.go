//go:build linux || simhost

package network

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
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
	departingIndex     int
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
func (m *Manager) checkLiveEndpoints(ctx context.Context, name string, s tunnelConfig) error {
	checkPools := len(s.addresses) > 0 && slices.ContainsFunc(s.peers, func(p vpn.Peer) bool { return p.Endpoint != nil })
	if !checkPools && s.automaticPadding() == 0 {
		return nil
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		return err
	}
	if s.automaticPadding() > 0 {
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
		paths.endpoints, _ = control.ProposedEndpoints(ctx, s.peers, device.Peers, func(ep netip.AddrPort) error {
			return paths.checkPoolEndpoint(m.generation(name).link.index, s.addresses, ep)
		})
	}
	return s.checkPadding(name, paths, peerCount, m.generation(name).base.autoMTU)
}

func (s tunnelConfig) checkPadding(name string, paths routeEndpoints, peerCount int, previous *mtuInputs) error {
	padding := s.automaticPadding()
	if padding == 0 {
		return nil
	}
	inputs := paths.mtuInputs(peerCount, padding)
	inputs.disableIPv6 = s.DisableIPv6
	if inputs.samePaths(previous) {
		return nil
	}
	_, err := inputs.checkedLimit(name, previous)
	return err
}

// A PostUp override survives live saves. Check a padding increase against
// that exact value, both before writing and on the paths the driver kept.
func (inputs *mtuInputs) checkedLimit(name string, previous *mtuInputs) (int, error) {
	limit, err := inputs.detect(name, inputs.disableIPv6)
	if err == nil && previous != nil && previous.hookOverride &&
		inputs.transportPadding > previous.transportPadding && previous.selectedMTU > limit {
		return 0, fmt.Errorf("%w: PostUp MTU %d exceeds the path limit %d with S4=%d", ErrAutomaticMTU, previous.selectedMTU, limit, inputs.transportPadding)
	}
	return limit, err
}

func (s tunnelConfig) checkColdMTU(name string, paths routeEndpoints, routes *routePlan) error {
	padding := s.transportPadding()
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
	return s.checkInitialMTU(name, paths.mtuInputs(peerCount, padding))
}

func (m *Manager) checkRestartMTU(r *state.HookRecord, s tunnelConfig, paths routeEndpoints) error {
	padding := s.transportPadding()
	if s.MTU != 0 || padding == 0 && (!s.DisableIPv6 || r.HasDownHooks() || s.Hooks.PreUp != "") {
		// An unpadded dual-stack device clamps to 1280. Down hooks and
		// PreUp can still repair the IPv4 path before MTU selection.
		return nil
	}
	name := r.Name
	inputs := paths.mtuInputs(len(s.peers), padding)
	inputs.departingIndex = r.Index
	inputs.poolsMayDefer = len(paths.replacementRoutes.passive) != 0
	if padding != 0 && s.hasRestartHooks(r) {
		if s.Hooks.PreUp != "" && s.Hooks.PreUp != "true" && s.Hooks.PreUp != ":" && !s.samePreUp(m.generation(name).base, r) {
			return fmt.Errorf("%w: cannot predict the endpoint path of a changed PreUp hook with S4 padding. Set an explicit MTU before restarting with this hook", ErrAutomaticMTU)
		}
		if s.Hooks.PostUp != "" && s.Hooks.PostUp != m.generation(name).base.postUp {
			return fmt.Errorf("%w: cannot predict the endpoint path of a changed PostUp hook with S4 padding. Set an explicit MTU before restarting with this hook", ErrAutomaticMTU)
		}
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
		if err := s.checkInitialMTU(name, &after); err != nil {
			return err
		}
	}
	return s.checkInitialMTU(name, inputs)
}

func (m *Manager) liveMTUInputs(name string) (*mtuInputs, error) {
	device, err := m.deviceStats(name)
	if err != nil {
		return nil, err
	}
	return m.deviceEndpoints(name, device).mtuInputs(len(device.Peers), device.TransportPadding), nil
}

func (m *Manager) configureMTU(name string, mtu int, disableIPv6 bool, previous *mtuInputs) (*mtuInputs, error) {
	if mtu != 0 {
		return nil, m.SetMTU(name, mtu)
	}
	inputs, err := m.liveMTUInputs(name)
	if err != nil {
		return nil, err
	}
	return m.applyAutomaticMTU(name, disableIPv6, inputs, previous)
}

// A failed MTU write can follow successful changes to both the device and
// its peers. Check the serving MTU against the endpoints the device kept.
func (m *Manager) restoreServingMTU(name string, s tunnelConfig, previous vpn.AmneziaSettings) (*mtuInputs, error) {
	d, err := vpn.OpenDevice(m.sessionContext, m, name)
	if err != nil {
		return nil, err
	}
	defer d.Release()
	// The link write can succeed before its acknowledgement is lost. If
	// reverting to a smaller MTU, lower it before restoring larger padding.
	base := m.generation(name).base
	target, inputs := base.mtu, base.autoMTU
	if inputs != nil && inputs.hookOverride {
		target = inputs.selectedMTU
	}
	if target == 0 {
		inputs, err = m.liveMTUInputs(name)
		if err != nil {
			return nil, err
		}
		inputs.transportPadding = *previous.S4
		target, err = inputs.detect(name, s.DisableIPv6)
		if err != nil {
			return nil, err
		}
		inputs.selectedMTU, inputs.disableIPv6 = target, s.DisableIPv6
	}
	link, err := m.activeLink(name)
	if err != nil {
		return nil, err
	}
	if target < link.MTU {
		if err := m.SetMTU(name, target); err != nil {
			return nil, err
		}
	}
	if !reflect.DeepEqual(d.PaddingSettings(), previous) {
		var settings vpn.AmneziaSettings
		if s.Device.Amnezia != nil {
			settings = *s.Device.Amnezia
		}
		if err := d.RestorePadding(settings, previous); err != nil {
			return nil, err
		}
		verified, err := vpn.OpenDevice(m.sessionContext, m, name)
		if err != nil {
			return nil, err
		}
		verified.Release()
		if !reflect.DeepEqual(verified.PaddingSettings(), previous) {
			return nil, errors.New("restored transport padding differs from the serving settings")
		}
	}
	if target > link.MTU {
		return inputs, m.SetMTU(name, target)
	}
	return inputs, nil
}

func (m *Manager) applyAutomaticMTU(name string, disableIPv6 bool, inputs, previous *mtuInputs) (*mtuInputs, error) {
	inputs.disableIPv6 = disableIPv6
	// A failed manual write may have reached the kernel. Even on a cache
	// hit, SetMTU verifies the link and writes only if the value differs.
	if inputs.samePaths(previous) {
		return previous, m.SetMTU(name, previous.selectedMTU)
	}
	if previous != nil && previous.hookOverride {
		if inputs.transportPadding > previous.transportPadding {
			if _, err := inputs.checkedLimit(name, previous); err != nil {
				return nil, err
			}
		}
		inputs.selectedMTU, inputs.hookOverride = previous.selectedMTU, true
	} else {
		mtu, err := inputs.detect(name, disableIPv6)
		if err != nil {
			return nil, err
		}
		inputs.selectedMTU = mtu
	}
	if err := m.SetMTU(name, inputs.selectedMTU); err != nil {
		return nil, err
	}
	return inputs, nil
}

func (m *Manager) refreshPostUpMTU(name string, disableIPv6 bool, before int) (*mtuInputs, error) {
	link, err := m.activeLink(name)
	if err != nil {
		return nil, err
	}
	if link.MTU != before {
		// Keep the hook's MTU even if it also changed the socket mark or peers.
		inputs, err := m.liveMTUInputs(name)
		if err == nil {
			inputs.hookOverride, inputs.selectedMTU, inputs.disableIPv6 = true, link.MTU, disableIPv6
		}
		return inputs, err
	}
	// The hook can change an underlay route without changing any socket selectors.
	return m.configureMTU(name, 0, disableIPv6, nil)
}

// MaintainRoutes follows roaming endpoints for both main-table sites and
// automatic MTU. Reconcile sites before looking up the new transport paths.
func (m *Manager) MaintainRoutes(name string) error {
	link := m.generation(name).link
	r := m.generation(name).runtime.record
	previous := m.generation(name).base.autoMTU
	watchMTU := previous != nil && !previous.hookOverride && (previous.unknownEndpoint || len(previous.endpoints) > 0)
	watchPeers := link.routePlan != nil && len(link.routePlan.passive) > 0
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
		if !maps.Equal(hints, link.savedLearned) {
			routeErr = m.rememberLearned(r, hints)
		}
	}
	if inputs != nil {
		var updated *mtuInputs
		updated, err = m.applyAutomaticMTU(name, previous.disableIPv6, inputs, previous)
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
