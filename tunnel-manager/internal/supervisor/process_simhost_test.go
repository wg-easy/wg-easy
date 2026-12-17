//go:build simhost

package supervisor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func TestSimulatedStopRetriesCleanupAfterListenerClosed(t *testing.T) {
	previous := simhost.Dir
	dir, err := os.MkdirTemp("", "wg-stop-")
	if err != nil {
		t.Fatal(err)
	}
	simhost.Dir = dir
	t.Cleanup(func() { simhost.Dir = previous; os.RemoveAll(dir) })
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
