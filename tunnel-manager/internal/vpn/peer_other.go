//go:build !linux

package vpn

import (
	"errors"
	"os"
)

func pinSocket(string, os.FileInfo) (*os.File, error) {
	return nil, errors.New("supervised userspace sockets require Linux")
}

func (Control) openKernel(string) (*Device, error) {
	return nil, errors.New("kernel WireGuard requires Linux")
}

func (Control) kernelStats(string) (*DeviceStats, error) {
	return nil, errors.New("kernel WireGuard requires Linux")
}
