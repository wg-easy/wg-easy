//go:build simhost && !linux

package state

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// A private, temporary test directory with no procfs on macOS. Use the
// actual journal reader, atomic replacement and checkpoint operations.
const ownerOpenFlags = unix.O_NOFOLLOW | unix.O_NONBLOCK

func fdPath(f *os.File) string { return f.Name() }

func (o *Owner) claim() (string, error) {
	dir := filepath.Join(o.Dir, stateDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(filepath.Join(dir, ownerFile), os.O_CREATE|os.O_RDWR|ownerOpenFlags, 0600)
	if err != nil {
		return "", err
	}
	id, err := loadOrClaimOwnerID(f)
	if err != nil {
		return "", errors.Join(err, f.Close())
	}
	o.id, o.file = id, f
	return id, nil
}

func lockFile(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) }

func checkHookFile(f *os.File, dir bool) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if dir != info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return os.ErrPermission
	}
	return nil
}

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
