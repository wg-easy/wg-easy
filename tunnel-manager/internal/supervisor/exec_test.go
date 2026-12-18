//go:build !simhost

package supervisor

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"
)

func TestStopRequiresConfirmedDaemonExit(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	// Withhold the watcher's confirmation even if the child has exited.
	lifetime, confirm := context.WithCancel(t.Context())
	defer confirm()
	cleaned := false
	p := Process{
		handle:   processHandle{cmd: cmd},
		lifetime: lifetime,
		cleanup:  func() error { cleaned = true; return nil },
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := p.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) || cleaned {
		t.Fatalf("unconfirmed stop: %v, cleanup = %v", err, cleaned)
	}
	confirm()
	if err := p.Stop(t.Context()); err != nil || !cleaned {
		t.Fatalf("confirmed stop: %v, cleanup = %v", err, cleaned)
	}
}
