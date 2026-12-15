//go:build !linux && !simhost

package vpn

import "errors"

func (Control) openKernel(string) (*Device, error) {
	return nil, errors.New("kernel WireGuard requires Linux")
}

func (Control) kernelStats(string) (*DeviceStats, error) {
	return nil, errors.New("kernel WireGuard requires Linux")
}
