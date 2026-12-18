//go:build linux || simhost

package state

import (
	"errors"
	"fmt"
	"os"
	"testing"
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
