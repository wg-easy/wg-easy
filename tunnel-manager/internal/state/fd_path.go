//go:build linux || !simhost

package state

import (
	"fmt"
	"os"
)

func fdPath(f *os.File) string {
	return fmt.Sprintf("/proc/self/fd/%d", f.Fd())
}

func syncFile(f *os.File) error { return f.Sync() }
