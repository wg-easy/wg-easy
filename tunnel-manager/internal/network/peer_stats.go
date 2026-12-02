package network

import (
	"fmt"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// PeerStats uses an immutable generation published before PreUp. It never
// takes the lifecycle lease or touches maps owned by the lifecycle goroutine.
func (m *Manager) PeerStats(name string) ([]vpn.PeerStat, error) {
	stats, err := m.deviceStats(name)
	if err != nil {
		return nil, err
	}
	return stats.Peers, nil
}

func (m *Manager) deviceStats(name string) (*vpn.DeviceStats, error) {
	if !validName(name) {
		return nil, errInvalidName
	}
	generation, ok := m.peerDevices.Load(name)
	if !ok {
		return nil, fmt.Errorf("interface %s is not running under this manager", name)
	}
	device := generation.(*peerDevice)
	checkOwner := func() error {
		owner, err := lookup(name)
		if err != nil {
			return err
		}
		if owner == nil || owner.Index != device.link.Index || owner.Name != name || owner.group != device.link.group {
			return fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
		return nil
	}
	if err := checkOwner(); err != nil {
		return nil, err
	}
	stats, err := device.control().Stats(name)
	if err != nil {
		return nil, err
	}
	if err := checkOwner(); err != nil {
		return nil, err
	}
	if current, _ := m.peerDevices.Load(name); current != generation {
		return nil, fmt.Errorf("interface %s changed while reading peer statistics", name)
	}
	return stats, nil
}
