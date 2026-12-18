package hooks

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCompletedShellWinsSimultaneousDisconnect(t *testing.T) {
	reader, lifetime, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer lifetime.Close()
	sh := exec.CommandContext(t.Context(), "sh", "-c", "exit 0")
	if err := sh.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := sh.Wait(); err != nil {
			t.Errorf("shell result: %v", err)
		}
	}()
	// Make both events observable in the very first poll, without racing
	// the child or allowing the kernel to reuse its PID.
	pid := sh.Process.Pid
	waitHookState(t, pid, "Z")
	if err := lifetime.Close(); err != nil {
		t.Fatal(err)
	}
	if err := waitForShell(int(reader.Fd()), pid, -1); err != nil {
		t.Errorf("waitid lost shell completion: %v", err)
	}
	fd, err := unix.PidfdOpen(pid, 0)
	if err == unix.ENOSYS || err == unix.EPERM {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := waitForShell(int(reader.Fd()), pid, fd); err != nil {
		t.Errorf("pidfd lost shell completion: %v", err)
	}
}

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
	// Force CommandContext to deliver cancellation before it observes
	// the exit of a supervisor that has already completed successfully.
	if path := os.Getenv("WG_TEST_COMPLETED_SUPERVISOR"); path != "" && len(os.Args) == 2 && os.Args[1] == supervisorFlag {
		if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			os.Exit(1)
		}
		if _, err := io.Copy(io.Discard, os.NewFile(lifetimeFD, "lifetime")); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	MaybeRunSupervisor()
	os.Exit(m.Run())
}

func hookTestJournal(t *testing.T) (string, *os.File) {
	t.Helper()
	dir := t.TempDir()
	journal, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { journal.Close() })
	return dir, journal
}

func TestSuccessfulSupervisorExitDuringCancellation(t *testing.T) {
	dir, journal := hookTestJournal(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		env := []string{"WG_TEST_COMPLETED_SUPERVISOR=" + filepath.Join(dir, "wg0.conf.pid")}
		done <- runHook(ctx, strings.NewReader(""), env, journal)
	}()
	readHookPID(t, dir, "pid")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("completed hook reported a failure: %v", err)
	}
}

func TestGetFwmarkSetsCallerVariable(t *testing.T) {
	dir, journal := hookTestJournal(t)
	script := `
wg() { echo 0xca6c; }
fwmark=stale
get_fwmark fwmark
[[ $fwmark == 51820 ]]
for value in off '' 0x10; do
	wg() { echo "$value"; [[ $value != 0x10 ]]; }
	if get_fwmark fwmark; then exit 1; fi
	[[ $fwmark == 51820 ]]
done`
	if err := (Environment{}).Run(t.Context(), "PostUp", script, "wg0", dir, journal); err != nil {
		t.Fatal(err)
	}
}

func TestUnreadableMarkerKeepsHookUnconfirmed(t *testing.T) {
	dir, journal := hookTestJournal(t)
	if err := os.Symlink("missing", filepath.Join(dir, groupMarker)); err != nil {
		t.Fatal(err)
	}
	for _, acknowledge := range []bool{false, true} {
		err := WaitForHook(t.Context(), journal, acknowledge)
		if !errors.Is(err, ErrUnconfirmedGroup) || !errors.Is(err, unix.ELOOP) {
			t.Fatalf("marker inspection (acknowledge=%t): %v", acknowledge, err)
		}
	}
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
	dir, journal := hookTestJournal(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- (Environment{}).Run(ctx, "PreDown", `echo "$PPID" > "$CONFIG_FILE.pid"; exec sleep 30`, "wg0", dir, journal)
	}()
	pid := readHookPID(t, dir, "pid")
	stopped := true
	defer func() {
		if stopped {
			_ = unix.Kill(pid, unix.SIGCONT)
		}
	}()
	if err := unix.Kill(pid, unix.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	waitHookState(t, pid, "T")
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
	dir, journal := hookTestJournal(t)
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
	dir, journal := hookTestJournal(t)
	command := setup + `sleep 30 & echo $! > "$CONFIG_FILE.pid"; kill -KILL "$PPID"; exit 0`
	err := (Environment{}).Run(t.Context(), "PostUp", command, "wg0", dir, journal)
	pid := readHookPID(t, dir, "pid")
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
	dir, journal := hookTestJournal(t)
	command := `echo "$$" > "$CONFIG_FILE.shell"; sleep 30 & echo $! > "$CONFIG_FILE.pid"; kill -KILL "$PPID"; kill -` + signal + ` "$$"`
	err := (Environment{}).Run(t.Context(), "PostUp", command, "wg0", dir, journal)
	pid := readHookPID(t, dir, "pid")
	defer unix.Kill(pid, unix.SIGKILL)
	if !errors.Is(err, ErrUnconfirmedGroup) {
		t.Fatalf("expected inspection hold: %v", err)
	}
	// The supervisor may exit before Bash handles the signal. Manual recovery
	// must stay blocked even after the shell's exit trap has run.
	waitHookState(t, readHookPID(t, dir, "shell"), "Z")
	if err := WaitForHook(t.Context(), journal, true); !errors.Is(err, ErrUnconfirmedGroup) {
		t.Fatalf("interrupted shell acknowledged with a live child: %v", err)
	}
}

func waitHookState(t *testing.T, pid int, want string) {
	t.Helper()
	path := "/proc/" + strconv.Itoa(pid) + "/stat"
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		data, err := os.ReadFile(path)
		if want == "Z" && errors.Is(err, os.ErrNotExist) {
			return // Already reaped.
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), ") "+want+" ") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("PID %d never reached state %s", pid, want)
}

func readHookPID(t *testing.T, dir, suffix string) int {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(filepath.Join(dir, "wg0.conf."+suffix))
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
