package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// EOF handles normal shutdown. A killed server cannot wait for a blocked hook
// or release the volume lease, so let its successor recover the journal.
func watchParent(pid int) error {
	if err := unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGKILL), 0, 0, 0); err != nil {
		return fmt.Errorf("set parent death signal: %w", err)
	}
	if os.Getppid() != pid {
		return errors.New("wg-easy exited before manager startup")
	}
	return nil
}
