//go:build !linux

package vpn

import (
	"errors"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

func (*Device) configureExplicitPeers([]wgtypes.PeerConfig) error {
	return errors.New("kernel WireGuard requires Linux")
}

func (Control) kernelStats(string) (*DeviceStats, error) {
	return nil, errors.New("kernel WireGuard requires Linux")
}
