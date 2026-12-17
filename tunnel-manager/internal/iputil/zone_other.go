//go:build !linux

package iputil

import (
	"context"
	"net"
)

func zoneIndex(_ context.Context, index int, name string) (uint32, error) {
	var iface *net.Interface
	var err error
	if index != 0 {
		iface, err = net.InterfaceByIndex(index)
	} else {
		iface, err = net.InterfaceByName(name)
	}
	if err != nil {
		return 0, err
	}
	return uint32(iface.Index), nil
}
