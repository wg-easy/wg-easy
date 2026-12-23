//go:build simhost

// The test executable shares the manager's stdio server and journal. The
// simulated OS is selected only at build time, never by a protocol option.
package main

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/api"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func main() {
	hooks.MaybeRunSupervisor()
	runtime.LockOSThread()
	if simhost.Dir == "" {
		log.Fatal("missing WG_TEST_HOST")
	}
	manager := network.NewManager(simhost.Dir)
	err := api.Serve(os.Stdin, wire{}, manager)
	if err := errors.Join(err, manager.Close()); err != nil {
		log.Fatal(err)
	}
}

// A process crash differs from EOF: the kernel link and journal survive
// without orderly manager cleanup. Match raw bytes on the test-only wire.
type wire struct{}

func (wire) Write(reply []byte) (int, error) {
	file := filepath.Join(simhost.Dir, "crash-before-reply")
	if match, err := os.ReadFile(file); err == nil && len(match) > 0 && bytes.Contains(reply, match) {
		if err := os.Remove(file); err != nil {
			return 0, err
		}
		os.Exit(1)
	}
	return os.Stdout.Write(reply)
}
