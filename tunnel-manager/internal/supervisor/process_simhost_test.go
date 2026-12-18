//go:build simhost

package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func socketTestDir(t *testing.T) string {
	t.Helper()
	previous := simhost.Dir
	dir, err := os.MkdirTemp("", "wg-stop-")
	if err != nil {
		t.Fatal(err)
	}
	simhost.Dir = dir
	t.Cleanup(func() { simhost.Dir = previous; os.RemoveAll(dir) })
	return dir
}

func TestRecoverRetainsStagingAliasOnPublicRemovalFailure(t *testing.T) {
	socketTestDir(t)
	const name, kind, id = "wg0", "wireguard", "wgt12"
	staging, private, public := socketPaths(name, kind, id)
	listener, err := openControlSocket(staging, private, public)
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.UnixListener.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(private); err != nil {
		t.Fatal(err)
	}
	err = inspectSockets(name, kind, id, vpn.Control{}, func(path string) error {
		if path == public {
			return syscall.EBUSY
		}
		return os.Remove(path)
	})
	if !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("busy public socket: %v", err)
	}
	if err := Recover(name, kind, id); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{public, staging} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s survived recovery: %v", path, err)
		}
	}
}

func TestSimulatedStopRetriesCleanupAfterListenerClosed(t *testing.T) {
	dir := socketTestDir(t)
	link := &simhost.Link{Index: 12, Protocol: "wireguard"}
	link.Device.Name = "wg0"
	process, err := StartSimulated(link, "wgt12", nil)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "link.json")
	if err := os.WriteFile(file, []byte("unreadable"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := process.Stop(t.Context()); err == nil {
		t.Fatal("ignored unreadable device")
	}
	if err := link.Write(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := process.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if live, err := simhost.Read(); err != nil || live != nil {
			t.Fatalf("link survived stop: %v, %v", live, err)
		}
	}
}
