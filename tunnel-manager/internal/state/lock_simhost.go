//go:build simhost && !linux

package state

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// macOS has no procfs. The simulator uses a private temporary directory.
func fdPath(f *os.File) string { return f.Name() }

func (o *Owner) CheckConfigTarget(name string) error {
	path := filepath.Join(o.Dir, name+".conf")
	if info, err := os.Lstat(path); err == nil && info.IsDir() {
		return &os.PathError{Op: "replace", Path: path, Err: unix.EISDIR}
	}
	return nil
}

func CheckRemoval(path string) error {
	return unix.Access(filepath.Dir(path), unix.W_OK|unix.X_OK)
}
