//go:build linux || simhost

package state

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConfigExportDirectoryAccess(t *testing.T) {
	for _, mode := range []os.FileMode{0300, 0500, 0600, 0700} {
		t.Run(fmt.Sprintf("%04o", mode), func(t *testing.T) {
			o := &Owner{Dir: t.TempDir()}
			if _, err := o.Claim(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := o.Close(); err != nil {
					t.Error(err)
				}
			})
			if err := o.WriteConfig("wg0", "previous"); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(o.Dir, mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(o.Dir, 0700); err != nil {
					t.Error(err)
				}
			})
			checkExportAgainstWrite(t, o, "wg0")
			checkExportAgainstWrite(t, o, "missing")
		})
	}
}

func checkExportAgainstWrite(t *testing.T, o *Owner, name string) {
	t.Helper()
	check := o.CheckConfigTarget(name)
	write := o.WriteConfig(name, "new")
	if (check == nil && write == nil) || (errors.Is(check, os.ErrPermission) && errors.Is(write, os.ErrPermission)) {
		return
	}
	t.Fatalf("preflight = %v, write = %v", check, write)
}

func TestPublishLearnedKeepsMatchingSnapshot(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	j := HookJournal{File: dir, path: fdPath(dir)}
	current := filepath.Join(j.path, learnedPrefix+"wg0")
	former := filepath.Join(j.path, learnedPrefix+"wg-old")
	peers := map[string]netip.AddrPort{"peer": netip.MustParseAddrPort("192.0.2.1:51820")}
	// The current name wins a tie with an obsolete snapshot.
	when := time.Unix(100, 0)
	for _, name := range []string{"wg-old", "wg0"} {
		if err := j.SaveLearned(name, LearnedEndpoints{Namespace: "local", Peers: peers}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(j.path, learnedPrefix+name), when, when); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.Stat(current)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := j.SelectLearned("wg0", "local")
	if err != nil {
		t.Fatal(err)
	}
	if err := selected.Publish(peers); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(current); err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(when) {
		t.Fatalf("replaced or touched the matching snapshot: %v (%v)", after, err)
	}
	if _, err := os.Stat(former); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("obsolete snapshot survived publication: %v", err)
	}
}
