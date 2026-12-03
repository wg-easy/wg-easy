package hooks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	supervisorFlag = "--supervise-hook"
	journalFD      = 3 // monitor.ExtraFiles[0]
	lifetimeFD     = 4 // monitor.ExtraFiles[1]
)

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

func runHook(ctx context.Context, script io.Reader, env []string, journal *os.File) error {
	reader, lifetime, err := os.Pipe()
	if err != nil {
		return errors.Join(ErrNotStarted, err)
	}
	if err := flock(journal, unix.LOCK_EX); err != nil {
		return errors.Join(ErrNotStarted, err, reader.Close(), lifetime.Close())
	}

	monitor := exec.CommandContext(ctx, "/proc/self/exe", supervisorFlag)
	monitor.Env, monitor.Stdin = env, script
	// Only the supervisor reports diagnostics. The Bash child keeps its output private.
	monitor.Stderr = os.Stderr
	monitor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	monitor.ExtraFiles = []*os.File{journal, reader}
	// Closing the pipe on cancellation has the same effect as manager death.
	closeLifetime := sync.OnceValue(lifetime.Close)
	monitor.Cancel = closeLifetime
	err = monitor.Start()
	if err == nil {
		err = monitor.Wait()
	} else {
		err = errors.Join(ErrNotStarted, err)
	}
	// The journal advances according to the command's exit status.
	if closeErr := errors.Join(reader.Close(), closeLifetime(), flock(journal, unix.LOCK_UN)); closeErr != nil {
		slog.Warn("release hook supervisor resources", "error", closeErr)
	}
	return err
}

// MaybeRunSupervisor handles the private child invocation before normal startup.
func MaybeRunSupervisor() {
	if len(os.Args) != 2 || os.Args[1] != supervisorFlag {
		return
	}
	if err := supervise(); err != nil {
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

func supervise() error {
	// A hook or detached daemon must not inherit the journal lease or lifetime pipe.
	unix.CloseOnExec(journalFD)
	unix.CloseOnExec(lifetimeFD)
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set child subreaper: %w", err)
	}
	sh := exec.Command("bash", "-c", bashHook)
	sh.Stdin = os.Stdin
	sh.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sh.Start(); err != nil {
		return fmt.Errorf("start bash: %w", err)
	}
	// Opening the descriptor is optional. The unreaped child still owns its PID.
	pidfd, err := unix.PidfdOpen(sh.Process.Pid, 0)
	if err == nil {
		defer func() {
			if err := unix.Close(pidfd); err != nil {
				slog.Warn("close hook process descriptor", "error", err)
			}
		}()
	}

	waitErr := waitForShell(lifetimeFD, sh.Process.Pid, pidfd)
	if waitErr == nil {
		// A normal shell exit leaves intentional background jobs running. A
		// signal can kill Bash while its foreground command is still active.
		// Inspect before reaping so the group ID cannot have been recycled.
		var status unix.Siginfo
		for {
			waitErr = unix.Waitid(unix.P_PID, sh.Process.Pid, &status, unix.WEXITED|unix.WNOWAIT, nil)
			if waitErr != unix.EINTR {
				break
			}
		}
		const cldExited = 1 // CLD_EXITED, an ordinary exit(2).
		if waitErr == nil && status.Code == cldExited {
			return sh.Wait()
		}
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
	return errors.Join(killErr, shellErr, waitErr)
}

// Keep the leader unreaped until the caller chooses whether to kill its group.
// On kernels without pidfds, poll the lifetime pipe and inspect the child with
// waitid(WNOWAIT). Reaping it here would allow the group ID to be recycled.
func waitForShell(lifetime, pid, pidfd int) error {
	fds := []unix.PollFd{{Fd: int32(lifetime), Events: unix.POLLIN}, {Fd: int32(pidfd), Events: unix.POLLIN}}
	timeout := -1
	if pidfd < 0 {
		timeout = 50 // milliseconds
	}
	for {
		if _, err := unix.Poll(fds, timeout); err == unix.EINTR {
			continue
		} else if err != nil {
			return fmt.Errorf("poll hook lifetime: %w", err)
		}
		if fds[0].Revents != 0 {
			return context.Canceled
		}
		if pidfd >= 0 {
			if fds[1].Revents&unix.POLLIN != 0 {
				return nil
			}
			return fmt.Errorf("unexpected hook descriptor events: %d", fds[1].Revents)
		}
		var status unix.Siginfo
		if err := unix.Waitid(unix.P_PID, pid, &status, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil); err == unix.EINTR {
			continue
		} else if err != nil {
			return fmt.Errorf("check hook process: %w", err)
		}
		if status.Signo != 0 {
			return nil
		}
	}
}
