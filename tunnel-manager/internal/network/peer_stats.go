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
	return m.ready(ctx, name, false)
}

// ServingReady is the public health probe. The controller must also be able
// to verify a new or recovered device before asking SQLite to publish it.
func (m *Manager) ServingReady(ctx context.Context, name string) bool {
	return m.ready(ctx, name, true)
}

func (m *Manager) ready(ctx context.Context, name string, published bool) bool {
	generation, ok := m.peerDevices.Load(name)
	if !ok {
		return false
	}
	device := generation.(*peerDevice)
	if !device.ready.Load() || (published && !device.published.Load()) {
		return false
	}
	if device.daemon != nil && (device.daemon.Lifetime().Err() != nil || !device.control().UserspaceReady(ctx)) {
		return false
	}
	link, err := device.currentLink()
	current, ok := m.peerDevices.Load(name)
	return ok && current == generation && err == nil && link.Up && device.ready.Load() && (!published || device.published.Load())
}

func (d *peerDevice) linkType() string {
	if d.daemon != nil {
		return "tuntap"
	}
	return d.link.Kind
}

func (d *peerDevice) currentLink() (*Status, error) {
	link, err := lookup(d.link.Name)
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
	if _, err := device.currentLink(); err != nil {
		return nil, err
	}
	stats, err := device.control().Stats(ctx, name)
	if err != nil {
		return nil, err
	}
	if _, err := device.currentLink(); err != nil {
		return nil, err
	}
	if current, _ := m.peerDevices.Load(name); current != generation {
		return nil, fmt.Errorf("interface %s changed while reading peer statistics", name)
	}
	return stats, nil
}
