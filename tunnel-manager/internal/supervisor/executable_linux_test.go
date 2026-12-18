//go:build !simhost

package supervisor

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLaunchUsesVerifiedExecutableAfterReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vpn daemon")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	binary := os.NewFile(uintptr(fd), path)
	defer binary.Close()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := daemonCommand("wg-test", os.Stdin, os.Stdin, binary).Run(); err != nil {
		t.Fatal(err)
	}
}
