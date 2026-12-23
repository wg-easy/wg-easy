//go:build simhost && !linux

package state

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"golang.org/x/sys/unix"
)

// macOS has no procfs. The simulator uses a private temporary directory.
func fdPath(f *os.File) string { return f.Name() }

// The simulator crashes processes, never the host. Use ordinary fsync
// instead of macOS File.Sync's drive-wide F_FULLFSYNC for every checkpoint.
func syncFile(f *os.File) error {
	defer runtime.KeepAlive(f)
	for {
		if err := unix.Fsync(int(f.Fd())); err != unix.EINTR {
			return err
		}
	}
}

func (o *Owner) CheckConfigTarget(name string) error {
	return checkFileTarget(nil, o.Dir, name+".conf")
}

func checkFileTarget(_ *os.File, parent, file string) error {
	// WriteConfig opens the directory and creates a temporary file before
	// replacing the old entry, even when that entry is already writable.
	if err := unix.Access(parent, unix.R_OK|unix.W_OK|unix.X_OK); err != nil {
		return &os.PathError{Op: "write directory", Path: parent, Err: err}
	}
	path := filepath.Join(parent, file)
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
