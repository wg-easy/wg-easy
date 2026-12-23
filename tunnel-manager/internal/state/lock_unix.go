//go:build linux || simhost

package state

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

const ownerOpenFlags = unix.O_NOFOLLOW | unix.O_NONBLOCK

var errUnsafeHookFile = errors.New("unsafe hook recovery file or directory")

func (o *Owner) claim() (string, error) {
	root, err := os.Open(o.Dir)
	if err != nil {
		return "", err
	}
	defer closeDirectory(root)
	path := filepath.Join(fdPath(root), stateDir)
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	d, err := openPrivate(path, true)
	if err != nil {
		return "", err
	}
	defer closeDirectory(d)
	if _, err := readJournalEntries(d); err != nil {
		return "", err
	}
	f, err := os.OpenFile(filepath.Join(fdPath(d), ownerFile), os.O_CREATE|os.O_RDWR|ownerOpenFlags, 0600)
	if err != nil {
		return "", err
	}
	id, err := loadOrClaimOwnerID(f)
	if err == nil {
		err = removeAbandonedWrites(root, d, id)
	}
	if err != nil {
		return "", errors.Join(err, f.Close())
	}
	o.id, o.file = id, f
	return id, nil
}

func lockFile(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return errors.New("another tunnel manager owns this configuration volume")
	}
	return err
}

func checkHookFile(f *os.File, directory bool) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	s := st.Sys().(*syscall.Stat_t)
	if (s.Uid != 0 && s.Uid != uint32(os.Geteuid())) || st.Mode().Perm()&0077 != 0 ||
		(directory && !st.IsDir()) || (!directory && (!st.Mode().IsRegular() || s.Nlink != 1)) {
		return errUnsafeHookFile
	}
	return nil
}
