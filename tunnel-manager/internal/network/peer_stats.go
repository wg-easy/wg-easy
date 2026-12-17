package network

import (
	"context"
	"fmt"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// PeerStats uses a generation published before PreUp. It never
// takes the lifecycle lease or touches maps owned by the lifecycle goroutine.
func (m *Manager) PeerStats(ctx context.Context, name string) ([]vpn.PeerStat, error) {
	stats, err := m.readDeviceStats(ctx, name)
	if err != nil {
		return nil, err
	}
	return stats.Peers, nil
}

func (m *Manager) setReady(name string, ready bool) {
	if generation, ok := m.peerDevices.Load(name); ok {
		generation.(*peerDevice).ready.Store(ready)
	}
}

// Ready requires completed startup, released packet guards, a responsive daemon
// for userspace tunnels, and an up link of the same generation.
func (m *Manager) Ready(ctx context.Context, name string) bool {
	ready, _ := m.checkReady(ctx, name, false)
	return ready
}

// ServingReady is the public health probe. The controller must also be able
// to verify a new or recovered device before asking SQLite to publish it.
func (m *Manager) ServingReady(ctx context.Context, name string) bool {
	ready, _ := m.checkReady(ctx, name, true)
	return ready
}

func (m *Manager) checkReady(ctx context.Context, name string, published bool) (bool, error) {
	generation, ok := m.peerDevices.Load(name)
	if !ok {
		return false, nil
	}
	device := generation.(*peerDevice)
	if !device.ready.Load() || (published && !device.published.Load()) {
		return false, nil
	}
	if device.daemon != nil {
		if device.daemon.Lifetime().Err() != nil {
			return false, nil
		}
		if !device.control().UserspaceReady(ctx) {
			return false, fmt.Errorf("could not confirm userspace readiness for %s", name)
		}
	}
	link, err := device.currentLink(ctx)
	current, ok := m.peerDevices.Load(name)
	return ok && current == generation && err == nil && link.Up && device.ready.Load() && (!published || device.published.Load()), err
}

func (d *peerDevice) linkType() string {
	if d.daemon != nil {
		return "tuntap"
	}
	return d.link.Kind
}

func (d *peerDevice) currentLink(ctx context.Context) (*Status, error) {
	link, err := lookupContext(ctx, 0, d.link.Name)
	if err != nil {
		return nil, err
	}
	if link == nil || link.Name != d.link.Name || link.Index != d.link.Index || link.group != d.link.group || link.Kind != d.linkType() {
		return nil, fmt.Errorf("%s: %w", d.link.Name, ErrForeignLink)
	}
	return link, nil
}

func (m *Manager) deviceStats(name string) (*vpn.DeviceStats, error) {
	return m.readDeviceStats(m.sessionContext, name)
}

func (m *Manager) readDeviceStats(ctx context.Context, name string) (*vpn.DeviceStats, error) {
	if !validName(name) {
		return nil, errInvalidName
	}
	generation, ok := m.peerDevices.Load(name)
	if !ok {
		return nil, fmt.Errorf("interface %s is not running under this manager", name)
	}
	device := generation.(*peerDevice)
	if _, err := device.currentLink(ctx); err != nil {
		return nil, err
	}
	stats, err := device.control().Stats(ctx, name)
	if err != nil {
		return nil, err
	}
	if _, err := device.currentLink(ctx); err != nil {
		return nil, err
	}
	if current, _ := m.peerDevices.Load(name); current != generation {
		return nil, fmt.Errorf("interface %s changed while reading peer statistics", name)
	}
	return stats, nil
}
