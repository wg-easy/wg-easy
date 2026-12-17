package hooks

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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

func TestMain(m *testing.M) {
	MaybeRunSupervisor()
	os.Exit(m.Run())
}

func TestBusyHookLeaseRetainsMarker(t *testing.T) {
	dir := t.TempDir()
	first, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := flock(first, unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, groupMarker)
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	if err := WaitForHook(ctx, second, true); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrUnconfirmedGroup) {
		t.Fatalf("busy recovery: %v", err)
	}
	if err := (Environment{}).Run(ctx, "PreDown", ":", "wg0", dir, second); !errors.Is(err, ErrNotStarted) || !errors.Is(err, ErrUnconfirmedGroup) {
		t.Fatalf("busy launch: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal(err)
	}
	if err := flock(first, unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := WaitForHook(t.Context(), second, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("marker after acknowledgement: %v", err)
	}
}

func TestStoppedSupervisorRetainsLeaseDuringCancellation(t *testing.T) {
	dir := t.TempDir()
	journal, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- (Environment{}).Run(ctx, "PreDown", `kill -STOP "$PPID"; echo "$PPID" > "$CONFIG_FILE.pid"; exec sleep 30`, "wg0", dir, journal)
	}()
	pid := readHookPID(t, dir)
	stopped := true
	defer func() {
		if stopped {
			_ = unix.Kill(pid, unix.SIGCONT)
		}
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUnconfirmedGroup) || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled supervisor: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation waited for stopped supervisor")
	}
	if err := WaitForHook(ctx, journal, false); !errors.Is(err, context.Canceled) || !errors.Is(err, ErrUnconfirmedGroup) {
		t.Fatalf("manager released supervisor lease: %v", err)
	}
	if err := unix.Kill(pid, unix.SIGCONT); err != nil {
		t.Fatal(err)
	}
	stopped = false
	retry, stop := context.WithTimeout(t.Context(), 4*time.Second)
	defer stop()
	if err := WaitForHook(retry, journal, false); err != nil {
		t.Fatal(err)
	}
}

func TestHookCanRedirectMarkerDescriptor(t *testing.T) {
	dir := t.TempDir()
	journal, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	for _, redirects := range []string{`exec 3>"$CONFIG_FILE.log"`, `exec 3>"$CONFIG_FILE.log" 10>&3`} {
		command := redirects + "; printf data >&3"
		if err := (Environment{}).Run(t.Context(), "PostUp", command, "wg0", dir, journal); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(dir, "wg0.conf.log")); err != nil || string(data) != "data" {
			t.Fatalf("redirected hook output = %q (%v)", data, err)
		}
	}
}

func TestLostSupervisorWithSuccessfulBackgroundJob(t *testing.T) {
	t.Run("original", func(t *testing.T) { successfulBackgroundJob(t, "") })
	t.Run("redirected", func(t *testing.T) { successfulBackgroundJob(t, `exec 3>"$CONFIG_FILE.log"; `) })
}

func successfulBackgroundJob(t *testing.T, setup string) {
	dir := t.TempDir()
	journal, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	command := setup + `sleep 30 & echo $! > "$CONFIG_FILE.pid"; kill -KILL "$PPID"; exit 0`
	err = (Environment{}).Run(t.Context(), "PostUp", command, "wg0", dir, journal)
	pid := readHookPID(t, dir)
	defer unix.Kill(pid, unix.SIGKILL)
	if !errors.Is(err, ErrUnconfirmedGroup) {
		t.Fatalf("expected inspection hold: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := WaitForHook(t.Context(), journal, true)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrUnconfirmedGroup) || time.Now().After(deadline) {
			t.Fatalf("successful foreground hook blocked acknowledgement: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := unix.Kill(pid, 0); err != nil {
		t.Fatalf("background job did not survive: %v", err)
	}
}

func TestLostSupervisorWithTerminatedShell(t *testing.T) {
	for _, signal := range []string{"TERM", "XCPU", "XFSZ"} {
		t.Run(signal, func(t *testing.T) { interruptedShell(t, signal) })
	}
}

func interruptedShell(t *testing.T, signal string) {
	dir := t.TempDir()
	journal, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	command := `sleep 30 & echo $! > "$CONFIG_FILE.pid"; kill -KILL "$PPID"; kill -` + signal + ` "$$"`
	err = (Environment{}).Run(t.Context(), "PostUp", command, "wg0", dir, journal)
	pid := readHookPID(t, dir)
	defer unix.Kill(pid, unix.SIGKILL)
	if !errors.Is(err, ErrUnconfirmedGroup) {
		t.Fatalf("expected inspection hold: %v", err)
	}
	// The supervisor may exit before Bash handles the signal. Manual recovery
	// must stay blocked even after the shell's exit trap has run.
	for deadline := time.Now().Add(250 * time.Millisecond); time.Now().Before(deadline); {
		if err := WaitForHook(t.Context(), journal, true); !errors.Is(err, ErrUnconfirmedGroup) {
			t.Fatalf("interrupted shell acknowledged with a live child: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readHookPID(t *testing.T, dir string) int {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(filepath.Join(dir, "wg0.conf.pid"))
		if err == nil && len(data) > 0 {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil || pid < 2 {
				t.Fatalf("invalid PID %q", data)
			}
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("hook never published its PID")
	return 0
}
