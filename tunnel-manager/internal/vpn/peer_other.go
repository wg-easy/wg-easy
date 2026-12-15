//go:build !linux

package vpn

import (
	"errors"
	"os"
)

func pinSocket(string, os.FileInfo) (*os.File, error) {
	return nil, errors.New("supervised userspace sockets require Linux")
}
