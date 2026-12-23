//go:build !linux && !simhost

package state

import (
	"errors"
	"os"
)

const ownerOpenFlags = 0

var errClaimUnsupported = errors.New("claiming a tunnel configuration volume requires Linux")

func (o *Owner) claim() (string, error) {
	return "", errClaimUnsupported
}

func (o *Owner) CheckConfigTarget(name string) error { return errClaimUnsupported }

func checkFileTarget(*os.File, string, string) error { return errClaimUnsupported }

func lockFile(*os.File) error {
	return errClaimUnsupported
}

func checkHookFile(*os.File, bool) error { return errors.New("hook recovery requires Linux") }
