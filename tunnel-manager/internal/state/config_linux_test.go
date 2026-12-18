package state

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRetryDirectorySync(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, downConfigs), 0700); err != nil {
		t.Fatal(err)
	}
	// O_PATH allows lookups through the pinned directory but rejects fsync.
	f, err := os.OpenFile(dir, unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	j := HookJournal{File: f, path: fdPath(f)}
	if existing, err := j.openDownConfigs(); !errors.Is(err, unix.EBADF) {
		if existing != nil {
			existing.Close()
		}
		t.Errorf("existing directory skipped sync: %v", err)
	}
	if err := removeAndSync(f, "missing.conf"); !errors.Is(err, unix.EBADF) {
		t.Errorf("absent file skipped sync: %v", err)
	}
}

func TestConfigExportDirectoryAccess(t *testing.T) {
	for _, mode := range []os.FileMode{0500, 0600, 0700} {
		t.Run(fmt.Sprintf("%04o", mode), func(t *testing.T) {
			o := &Owner{Dir: t.TempDir()}
			if _, err := o.Claim(); err != nil {
				t.Fatal(err)
			}
			cleanupCloser(t, o)
			if err := os.Chmod(o.Dir, mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(o.Dir, 0700); err != nil {
					t.Error(err)
				}
			})
			checkExportAgainstWrite(t, o)
		})
	}
}

func TestConfigExportStickyDirectory(t *testing.T) {
	for _, owned := range []string{"directory", "export", "neither"} {
		t.Run(owned, func(t *testing.T) {
			o := &Owner{Dir: t.TempDir()}
			if _, err := o.Claim(); err != nil {
				t.Fatal(err)
			}
			cleanupCloser(t, o)
			target := filepath.Join(o.Dir, "wg0.conf")
			if err := os.WriteFile(target, []byte("old"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(o.Dir, os.ModeSticky|0777); err != nil {
				t.Fatal(err)
			}
			for label, path := range map[string]string{"directory": o.Dir, "export": target} {
				if label == owned {
					continue
				}
				if err := os.Chown(path, os.Geteuid()+1, -1); err != nil {
					if errors.Is(err, os.ErrPermission) && os.Getenv("WG_TEST_STICKY_EXPORT") == "" {
						t.Skip("creating foreign-owned fixtures requires CAP_CHOWN")
					}
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Chown(path, os.Geteuid(), -1); err != nil {
						t.Error(err)
					}
				})
			}
			checkExportAgainstWrite(t, o)
		})
	}
}

func checkExportAgainstWrite(t *testing.T, o *Owner) {
	t.Helper()
	check := o.CheckConfigTarget("wg0")
	write := o.WriteConfig("wg0", "new")
	if (check == nil && write == nil) || (errors.Is(check, os.ErrPermission) && errors.Is(write, os.ErrPermission)) {
		return
	}
	t.Fatalf("preflight = %v, write = %v", check, write)
}

func TestConfigExportAttributes(t *testing.T) {
	t.Run("unreadable export", func(t *testing.T) {
		o := &Owner{Dir: t.TempDir()}
		if _, err := o.Claim(); err != nil {
			t.Fatal(err)
		}
		cleanupCloser(t, o)
		target := filepath.Join(o.Dir, "wg0.conf")
		if err := os.WriteFile(target, []byte("old"), 0); err != nil {
			t.Fatal(err)
		}
		// CI exercises both a working statx and a blocked syscall as a
		// non-root owner. Only the former can check this unreadable inode.
		var stat unix.Statx_t
		const protected = unix.STATX_ATTR_IMMUTABLE | unix.STATX_ATTR_APPEND
		known := unix.Statx(unix.AT_FDCWD, target, 0, 0, &stat) == nil && stat.Attributes_mask&protected == protected
		check := o.CheckConfigTarget("wg0")
		if !known && errors.Is(unix.Access(target, unix.R_OK), os.ErrPermission) {
			if !errors.Is(check, os.ErrPermission) {
				t.Fatalf("preflight with unchecked inode flags: %v", check)
			}
		} else if check != nil {
			t.Fatal(check)
		}
		if err := o.WriteConfig("wg0", "new"); err != nil {
			t.Fatal(err)
		}
	})
	for _, attribute := range []string{"i", "a"} {
		for _, protect := range []string{"export", "parent", "symlink destination"} {
			t.Run(attribute+"/"+protect, func(t *testing.T) {
				o := &Owner{Dir: t.TempDir()}
				if _, err := o.Claim(); err != nil {
					t.Fatal(err)
				}
				cleanupCloser(t, o)
				export := filepath.Join(o.Dir, "wg0.conf")
				path := export
				switch protect {
				case "parent":
					// Even an absent target needs a temporary file renamed in this directory.
					path = o.Dir
				case "symlink destination":
					path = filepath.Join(o.Dir, "operator-file")
					if err := os.Symlink(path, export); err != nil {
						t.Fatal(err)
					}
				}
				if path != o.Dir {
					if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if out, err := exec.Command("chattr", "+"+attribute, path).CombinedOutput(); err != nil {
					if os.Getenv("WG_TEST_CONFIG_ATTRIBUTES") == "" {
						t.Skipf("setting inode flags requires filesystem support and CAP_LINUX_IMMUTABLE: %v %s", err, out)
					}
					t.Fatalf("chattr: %v %s", err, out)
				}
				t.Cleanup(func() {
					if out, err := exec.Command("chattr", "-"+attribute, path).CombinedOutput(); err != nil {
						t.Errorf("clear inode flag: %v %s", err, out)
					}
				})
				checkErr := o.CheckConfigTarget("wg0")
				writeErr := o.WriteConfig("wg0", "replacement")
				var want error = unix.EPERM
				if protect == "symlink destination" {
					want = nil
					if data, err := os.ReadFile(path); err != nil || string(data) != "original" {
						t.Fatalf("symlink destination changed: %q, %v", data, err)
					}
				}
				if !errors.Is(checkErr, want) || !errors.Is(writeErr, want) {
					t.Fatalf("check = %v, write = %v, want %v", checkErr, writeErr, want)
				}
			})
		}
	}
}
