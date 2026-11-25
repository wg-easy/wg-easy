//go:build !linux

package state

import (
	"errors"
	"os"
)

const ownerOpenFlags = 0

var errClaimUnsupported = errors.New("claiming a tunnel configuration volume requires Linux")

func openOwnerFile(string) (*os.File, error) {
	return nil, errClaimUnsupported
}

func lockFile(*os.File) error {
	return errClaimUnsupported
}

func checkHookFile(*os.File, bool) error { return errors.New("hook recovery requires Linux") }
