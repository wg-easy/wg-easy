package supervisor

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestPublishSocketKeepsExistingPublicName(t *testing.T) {
	for _, existing := range []string{"file", "hardlink"} {
		t.Run(existing, func(t *testing.T) {
			dir := t.TempDir()
			staging, private, public := filepath.Join(dir, "staging"), filepath.Join(dir, "private"), filepath.Join(dir, "public")
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: staging, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := listener.Close(); err != nil {
					t.Error(err)
				}
			})
			if existing == "hardlink" {
				err = os.Link(staging, public)
			} else {
				err = os.WriteFile(public, nil, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(public)
			if err != nil {
				t.Fatal(err)
			}
			inode, err := os.Lstat(staging)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := publishSocket(staging, private, public, inode); !errors.Is(err, os.ErrExist) {
				t.Fatalf("publish with existing public name: %v", err)
			}
			if _, err := os.Lstat(private); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("private name after failed publication: %v", err)
			}
			after, err := os.Lstat(public)
			if err != nil || !os.SameFile(before, after) {
				t.Fatalf("pre-existing public name changed: %v", err)
			}
		})
	}
}
