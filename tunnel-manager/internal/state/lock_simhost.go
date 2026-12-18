//go:build simhost && !linux

package state

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// macOS has no procfs. The simulator uses a private temporary directory.
func fdPath(f *os.File) string { return f.Name() }

func (o *Owner) CheckConfigTarget(name string) error {
	// WriteConfig opens the directory and creates a temporary file before
	// replacing the old entry, even when that entry is already writable.
	if err := unix.Access(o.Dir, unix.R_OK|unix.W_OK|unix.X_OK); err != nil {
		return &os.PathError{Op: "write directory", Path: o.Dir, Err: err}
	}
	path := filepath.Join(o.Dir, name+".conf")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return &os.PathError{Op: "replace", Path: path, Err: unix.EISDIR}
	}
	return nil
}

func CheckRemoval(path string) error {
	return unix.Access(filepath.Dir(path), unix.W_OK|unix.X_OK)
}
