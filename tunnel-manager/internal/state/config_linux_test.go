package state

import (
	"errors"
	"os"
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
	snapshot := filepath.Join(dir, learnedPrefix+"wg0")
	if err := os.WriteFile(snapshot, []byte(`{"namespace":"local","peers":{"key":"192.0.2.1:51820"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	empty := LearnedEndpoints{Namespace: "local"}
	for _, step := range []string{"remove last endpoint", "retry absent snapshot"} {
		if err := j.SaveLearned("wg0", empty); !errors.Is(err, unix.EBADF) {
			t.Errorf("%s skipped directory sync: %v", step, err)
		}
		if _, err := os.Stat(snapshot); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s left a snapshot: %v", step, err)
		}
	}
	writable, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer writable.Close()
	retry := HookJournal{File: writable, path: fdPath(writable)}
	if err := retry.SaveLearned("wg0", empty); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(snapshot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful retry restored a deleted snapshot: %v", err)
	}
	for _, file := range []string{"retired-wg-easy-test", "retired-wg-easy-test.conf", filepath.Join(downConfigs, "wg0.conf")} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte("[Interface]\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, archive := range []string{"retired-wg-easy-test", "retired-wg-easy-test.conf"} {
		if saved, err := durableSnapshot(j.File, archive); !saved || !errors.Is(err, unix.EBADF) {
			t.Errorf("existing %s skipped sync: %v", archive, err)
		}
	}
	if _, err := j.RestoreLearned("wg0", "local"); !errors.Is(err, unix.EBADF) {
		t.Errorf("completed migration skipped sync: %v", err)
	}
	former := filepath.Join(dir, learnedPrefix+"wg-old")
	if err := os.WriteFile(former, []byte(`{"namespace":"local","peers":{"key":"192.0.2.3:51820"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	// The first rename succeeds. Its visible result must not let a retry
	// discard the only durable copy while directory sync still fails.
	for range 2 {
		if _, err := j.RestoreLearned("wg0", "local"); !errors.Is(err, unix.EBADF) {
			t.Fatalf("migration skipped sync: %v", err)
		}
		for _, name := range []string{"wg0", "wg-old"} {
			if got, err := j.ReadLearned(name, "local"); err != nil || got["key"].String() != "192.0.2.3:51820" {
				t.Fatalf("lost %s during interrupted migration: %v (%v)", name, got, err)
			}
		}
	}
	if _, err := retry.RestoreLearned("wg0", "local"); err != nil {
		t.Fatal(err)
	}
	if got, err := retry.ReadLearned("wg0", "local"); err != nil || got["key"].String() != "192.0.2.3:51820" {
		t.Fatalf("lost migrated endpoint after retry: %v (%v)", got, err)
	}
	if _, err := os.Stat(former); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful retry left the former snapshot: %v", err)
	}
	// When withdrawing the final hint, finish the former name's unlink
	// before dropping the current one, even if the unlink is already visible.
	if err := os.WriteFile(former, []byte(`{"namespace":"local","peers":{"key":"192.0.2.1:51820"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	withdraw := func(j *HookJournal) error {
		selected, err := j.SelectLearned("wg0", "local")
		if err != nil {
			return err
		}
		return selected.Publish(nil)
	}
	for _, step := range []string{"remove obsolete name", "retry obsolete removal sync"} {
		if err := withdraw(&j); !errors.Is(err, unix.EBADF) {
			t.Fatalf("%s skipped directory sync: %v", step, err)
		}
		if _, err := os.Stat(former); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s left the obsolete name: %v", step, err)
		}
		if _, err := os.Stat(snapshot); err != nil {
			t.Fatalf("%s lost current snapshot before durable cleanup: %v", step, err)
		}
	}
	if err := withdraw(&retry); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(snapshot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful retry left the last hint: %v", err)
	}
	d, err := os.OpenFile(filepath.Join(dir, downConfigs), unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if saved, err := durableSnapshot(d, "wg0.conf"); !saved || !errors.Is(err, unix.EBADF) {
		t.Errorf("saved peer-free config skipped sync: found=%t err=%v", saved, err)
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
			checkExportAgainstWrite(t, o, "wg0")
		})
	}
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
				// BusyBox chattr can exit successfully after EPERM. Set the
				// fixture flags directly and restore them on the same inode.
				file, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				cleanupCloser(t, file)
				fd := int(file.Fd())
				flag := unix.STATX_ATTR_IMMUTABLE
				if attribute == "a" {
					flag = unix.STATX_ATTR_APPEND
				}
				original, err := unix.IoctlGetUint32(fd, unix.FS_IOC_GETFLAGS)
				if err == nil {
					err = unix.IoctlSetPointerInt(fd, unix.FS_IOC_SETFLAGS, int(original)|flag)
				}
				if err != nil {
					if os.Getenv("WG_TEST_CONFIG_ATTRIBUTES") == "" {
						t.Skipf("setting inode flags requires filesystem support and CAP_LINUX_IMMUTABLE: %v", err)
					}
					t.Fatalf("set inode flag: %v", err)
				}
				t.Cleanup(func() {
					if err := unix.IoctlSetPointerInt(fd, unix.FS_IOC_SETFLAGS, int(original)); err != nil {
						t.Errorf("clear inode flag: %v", err)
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
