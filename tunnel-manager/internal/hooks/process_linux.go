package hooks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

const supervisorFlag = "--supervise-hook"

// The supervisor inherits the flock on the private journal directory. Linux
// releases it after the last copy of that open file description is closed.
func flock(journal *os.File, operation int) error {
	for {
		err := unix.Flock(int(journal.Fd()), operation)
		if err != unix.EINTR {
			return err
		}
	}
}

// WaitForHook waits for any interrupted foreground group on this volume.
func WaitForHook(journal *os.File) error {
	if err := flock(journal, unix.LOCK_EX); err != nil {
		return err
	}
	return flock(journal, unix.LOCK_UN)
}

func runHook(ctx context.Context, script string, env []string, journal *os.File) error {
	reader, lifetime, err := os.Pipe()
	if err != nil {
		return err
	}
	if err := flock(journal, unix.LOCK_EX); err != nil {
		return errors.Join(err, reader.Close(), lifetime.Close())
	}

	monitor := exec.CommandContext(ctx, "/proc/self/exe", supervisorFlag, script)
	monitor.Env, monitor.Stdin = env, reader
	// Only the supervisor reports diagnostics. The Bash child keeps its output private.
	monitor.Stderr = os.Stderr
	monitor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	monitor.ExtraFiles = []*os.File{journal}
	// Closing the pipe on cancellation has the same effect as manager death.
	closeLifetime := sync.OnceValue(lifetime.Close)
	monitor.Cancel = closeLifetime
	err = monitor.Run()
	// The journal advances according to the command's exit status.
	if closeErr := errors.Join(reader.Close(), closeLifetime(), flock(journal, unix.LOCK_UN)); closeErr != nil {
		slog.Warn("release hook supervisor resources", "error", closeErr)
	}
	return err
}

// MaybeRunSupervisor handles the private child invocation before normal startup.
func MaybeRunSupervisor() {
	if len(os.Args) != 3 || os.Args[1] != supervisorFlag {
		return
	}
	if err := supervise(os.Args[2]); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			if code := exit.ExitCode(); code > 0 {
				os.Exit(code)
			}
		} else if !errors.Is(err, context.Canceled) {
			slog.Error("hook supervisor failed", "error", err)
		}
		os.Exit(1)
	}
	os.Exit(0)
}

func supervise(script string) error {
	// Keep the lock in this supervisor alone. Even a hook that starts a
	// detached daemon must not pass the journal lease to that daemon.
	unix.CloseOnExec(3)
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set child subreaper: %w", err)
	}
	var pidfd int
	sh := exec.Command("bash", "-c", script)
	sh.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, PidFD: &pidfd}
	if err := sh.Start(); err != nil {
		return fmt.Errorf("start bash: %w", err)
	}
	if pidfd >= 0 {
		defer func() {
			if err := unix.Close(pidfd); err != nil {
				slog.Warn("close hook process descriptor", "error", err)
			}
		}()
	}

	// Keep the leader unreaped during the poll so its process group ID cannot
	// be recycled between an exit notification and the cancellation signal.
	fds := []unix.PollFd{{Fd: 0, Events: unix.POLLIN}, {Fd: int32(pidfd), Events: unix.POLLIN}}
	for pidfd >= 0 {
		_, err := unix.Poll(fds, -1)
		if err == unix.EINTR {
			continue
		}
		if err == nil && fds[0].Revents == 0 {
			return sh.Wait()
		}
		break
	}

	group := -sh.Process.Pid
	killErr := unix.Kill(group, unix.SIGKILL)
	shellErr := sh.Wait()
	// Orphaned grandchildren are adopted by this subreaper. Wait until every
	// foreground process has exited before allowing journal recovery to proceed.
	for {
		_, err := unix.Wait4(group, nil, 0, nil)
		if err == unix.ECHILD {
			break
		}
		if err != nil && err != unix.EINTR {
			return fmt.Errorf("wait for hook process group: %w", err)
		}
	}
	return errors.Join(killErr, shellErr, context.Canceled)
}
