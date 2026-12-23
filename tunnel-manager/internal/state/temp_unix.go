//go:build linux || simhost

package state

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// A new lease proves no previous writer can still publish its temporary file.
func removeAbandonedWrites(root, private *os.File, owner string) error {
	for _, dir := range []*os.File{root, private} {
		if err := cleanTempFiles(dir, owner); err != nil {
			return err
		}
	}
	down, err := openPrivate(filepath.Join(fdPath(private), downConfigs), true)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ELOOP) || errors.Is(err, errUnsafeHookFile) {
		// The writer only uses private directories and never follows symlinks.
		return nil
	}
	if err != nil {
		return err
	}
	defer closeDirectory(down)
	return cleanTempFiles(down, owner)
}

func cleanTempFiles(dir *os.File, owner string) error {
	entries, err := os.ReadDir(fdPath(dir))
	if err != nil {
		return err
	}
	removed := false
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), ".go-tmp-"+owner+"-")
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		number, err := strconv.ParseUint(suffix, 10, 32)
		if err != nil || strconv.FormatUint(number, 10) != suffix {
			continue
		}
		file, err := openPrivate(filepath.Join(fdPath(dir), entry.Name()), false)
		if errors.Is(err, errUnsafeHookFile) || errors.Is(err, unix.ELOOP) || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
		if err := unix.Unlinkat(int(dir.Fd()), entry.Name(), 0); err != nil {
			return err
		}
		removed = true
	}
	if removed {
		return syncFile(dir)
	}
	return nil
}
