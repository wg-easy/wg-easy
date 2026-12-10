package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// CheckConfigTarget checks the directory entry that WriteConfig will replace.
// Opening the entry with O_PATH avoids following symlinks or opening devices.
func (o *Owner) CheckConfigTarget(name string) error {
	dir, err := os.Open(o.Dir)
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	return o.configWriteError(name, checkFileTarget(dir, o.Dir, name+".conf"))
}

// CheckRemoval checks the same directory-entry restrictions as replacement.
// Unlinking a socket only requires search and write permission on its parent.
func CheckRemoval(path string) error {
	parent := filepath.Dir(path)
	dir, err := os.OpenFile(parent, unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	return checkFileTarget(dir, parent, filepath.Base(path))
}

func checkFileTarget(dir *os.File, parent, file string) error {
	if _, err := checkRenameAttributes(dir, parent, os.ModeDir); err != nil {
		return err
	}
	if err := checkConfigDirectoryAccess(dir); err != nil {
		return &os.PathError{Op: "write directory", Path: parent, Err: err}
	}
	path := filepath.Join(parent, file)
	target, err := os.OpenFile(filepath.Join(fdPath(dir), file), unix.O_PATH|unix.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer closeDirectory(target)
	info, err := target.Stat()
	if err != nil {
		return err
	}
	if info.IsDir() {
		return &os.PathError{Op: "replace", Path: path, Err: unix.EISDIR}
	}
	if err := checkStickyReplacement(dir, info); err != nil {
		return &os.PathError{Op: "replace", Path: path, Err: err}
	}
	stat, err := checkRenameAttributes(target, path, info.Mode())
	if err != nil {
		return err
	}
	if stat.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT != 0 {
		if stat.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0 {
			return &os.PathError{Op: "replace", Path: path, Err: unix.EBUSY}
		}
		return nil
	}
	// A bind mount can have the same device and inode as the original file.
	parentMount, err := mountID(dir)
	if err != nil {
		return err
	}
	targetMount, err := mountID(target)
	if err == nil && parentMount != targetMount {
		return &os.PathError{Op: "replace", Path: path, Err: unix.EBUSY}
	}
	return err
}

func checkConfigDirectoryAccess(dir *os.File) error {
	err := unix.Faccessat2(int(dir.Fd()), "", unix.W_OK|unix.X_OK, unix.AT_EMPTY_PATH|unix.AT_EACCESS)
	if err != unix.ENOSYS && err != unix.EPERM {
		return err
	}
	// Legacy access(2) evaluates filesystem ACLs using the real IDs. Only
	// use it when those credentials match the ones that will create the file.
	if os.Getuid() != os.Geteuid() || os.Getgid() != os.Getegid() {
		return nil
	}
	caps, ok := processCapabilities()
	if !ok {
		return nil
	}
	var realCaps uint32
	if os.Getuid() == 0 {
		realCaps = caps.Permitted
	}
	if (realCaps^caps.Effective)&(1<<unix.CAP_DAC_OVERRIDE) != 0 {
		return nil
	}
	// Opening the target relative to the pinned directory also checks search
	// permission with the effective credentials, including for a missing file.
	return unix.Access(fdPath(dir), unix.W_OK)
}

func checkStickyReplacement(dir *os.File, target os.FileInfo) error {
	uid := uint32(os.Geteuid())
	if uid == target.Sys().(*syscall.Stat_t).Uid {
		return nil
	}
	parent, err := dir.Stat()
	if err != nil || parent.Mode()&os.ModeSticky == 0 {
		return err
	}
	if uid == parent.Sys().(*syscall.Stat_t).Uid {
		return nil
	}
	if caps, ok := processCapabilities(); ok && caps.Effective&(1<<unix.CAP_FOWNER) == 0 {
		return unix.EPERM
	}
	return nil
}

func processCapabilities() (unix.CapUserData, bool) {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	err := unix.Capget(&header, &data[0])
	return data[0], err == nil
}

// Older kernels and container profiles may lack statx. In that case the
// caller can still detect mount points via the open descriptors' mount IDs.
func checkRenameAttributes(file *os.File, path string, mode os.FileMode) (unix.Statx_t, error) {
	var stat unix.Statx_t
	switch err := unix.Statx(int(file.Fd()), "", unix.AT_EMPTY_PATH, 0, &stat); err {
	case nil:
	case unix.ENOSYS, unix.EINVAL, unix.EOPNOTSUPP, unix.EPERM, unix.EACCES:
		stat = unix.Statx_t{}
	default:
		return stat, &os.PathError{Op: "statx", Path: path, Err: err}
	}
	const protected = unix.STATX_ATTR_IMMUTABLE | unix.STATX_ATTR_APPEND
	flags := stat.Attributes & stat.Attributes_mask & protected
	if flags == 0 && stat.Attributes_mask&protected != protected {
		legacy, err := inodeFlags(file, mode)
		if err != nil {
			return stat, &os.PathError{Op: "read inode flags", Path: path, Err: err}
		}
		// FS_IMMUTABLE_FL and FS_APPEND_FL have the same bits in FS_IOC_GETFLAGS.
		flags = uint64(legacy) & protected
	}
	if flags != 0 {
		return stat, &os.PathError{Op: "replace", Path: path, Err: unix.EPERM}
	}
	return stat, nil
}

func inodeFlags(file *os.File, mode os.FileMode) (uint32, error) {
	if !mode.IsRegular() && !mode.IsDir() {
		return 0, nil
	}
	// An O_PATH handle pins the inode but cannot issue ioctls.
	reader, err := os.OpenFile(fdPath(file), os.O_RDONLY|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrPermission) || errors.Is(err, unix.EAGAIN) {
		// Replacing the directory entry does not require opening its contents.
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer closeDirectory(reader)
	flags, err := unix.IoctlGetUint32(int(reader.Fd()), unix.FS_IOC_GETFLAGS)
	switch err {
	case unix.ENOTTY, unix.EOPNOTSUPP, unix.ENOSYS, unix.EINVAL, unix.EPERM, unix.EACCES:
		// This filesystem or container profile does not expose inode flags.
		return 0, nil
	}
	return flags, err
}

func mountID(file *os.File) (string, error) {
	path := fmt.Sprintf("/proc/self/fdinfo/%d", file.Fd())
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if id, ok := strings.CutPrefix(line, "mnt_id:\t"); ok {
			return id, nil
		}
	}
	return "", fmt.Errorf("missing mount ID in %s", path)
}
