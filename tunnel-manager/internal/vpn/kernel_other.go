//go:build !linux && !simhost

package vpn

import (
	"context"
	"errors"
)

func (Control) openKernel(context.Context, string) (*Device, error) {
	return nil, errors.New("kernel WireGuard requires Linux")
}

func (Control) kernelStats(context.Context, string) (*DeviceStats, error) {
	return nil, errors.New("kernel WireGuard requires Linux")
}
