package hooks

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
)

func TestWaitForShellWithoutPidfd(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		reader, lifetime, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { reader.Close(); lifetime.Close() })
		script := "exit 7"
		if cancel {
			script = "exec sleep 30"
		}
		sh := exec.CommandContext(t.Context(), "sh", "-c", script)
		if err := sh.Start(); err != nil {
			t.Fatal(err)
		}
		if cancel {
			lifetime.Close()
		}
		err = waitForShell(int(reader.Fd()), sh.Process.Pid, -1)
		if cancel {
			sh.Process.Kill()
		}
		exitErr := sh.Wait()
		if cancel {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("closed lifetime pipe: %v", err)
			}
		} else if exit, ok := errors.AsType[*exec.ExitError](exitErr); err != nil || !ok || exit.ExitCode() != 7 {
			t.Fatalf("shell completion: waitForShell = %v, Wait = %v", err, exitErr)
		}
	}
}
