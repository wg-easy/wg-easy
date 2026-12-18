package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
	"golang.org/x/sys/unix"
)

const (
	supervisorFlag = "--supervise-hook"
	groupMarker    = "go-hook-group"
	shellSuccess   = "foreground-completed"
	noLaunchStatus = "not-started\n"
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

// An uncontested lease lets teardown finish even just after disconnect. A
// successor must not wait indefinitely for a supervisor still reaping children.
func acquireLease(ctx context.Context, journal *os.File) error {
	for {
		err := flock(journal, unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(ErrUnconfirmedGroup, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// WaitForHook waits for any interrupted foreground group on this volume.
func WaitForHook(ctx context.Context, journal *os.File, acknowledge bool) error {
	if err := acquireLease(ctx, journal); err != nil {
		return err
	}
	if acknowledge && ctx.Err() != nil {
		return errors.Join(ctx.Err(), flock(journal, unix.LOCK_UN))
	}
	return errors.Join(checkHookGroup(int(journal.Fd()), acknowledge), flock(journal, unix.LOCK_UN))
}

// A killed supervisor cannot certify that its foreground children exited.
// The volume lease serializes acknowledgement with starting another hook.
func checkHookGroup(fd int, acknowledge bool) error {
	markerFD, err := unix.Openat(fd, groupMarker, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return errors.Join(ErrUnconfirmedGroup, err)
	}
	marker := os.NewFile(uintptr(markerFD), groupMarker)
	defer marker.Close()
	if !acknowledge {
		return ErrUnconfirmedGroup
	}
	// A foreground shell that finished successfully can leave an intentional
	// background job holding the marker. Without that evidence, wait for
	// every holder, even on an explicit restart.
	if err := flock(marker, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return errors.Join(ErrUnconfirmedGroup, err)
		}
		data, err := io.ReadAll(io.LimitReader(marker, int64(len(shellSuccess)+1)))
		if err != nil || string(data) != shellSuccess {
			return errors.Join(ErrUnconfirmedGroup, err)
		}
	}
	if err := unix.Unlinkat(fd, groupMarker, 0); err != nil {
		return errors.Join(ErrUnconfirmedGroup, err)
	}
	return nil
}

func runHook(ctx context.Context, script io.Reader, env []string, journal *os.File) error {
	// An independent open file description lets us close our copy without
	// dropping a supervisor's flock or allowing a retry to bypass it.
	fd, err := unix.Openat(int(journal.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return errors.Join(ErrNotStarted, err)
	}
	lease := os.NewFile(uintptr(fd), journal.Name())
	defer lease.Close()
	if err := acquireLease(ctx, lease); err != nil {
		return errors.Join(ErrNotStarted, err)
	}
	reader, lifetime, err := os.Pipe()
	if err != nil {
		return errors.Join(ErrNotStarted, err)
	}
	// For a deadline known in advance, signal the supervisor early enough
	// to reap the children and checkpoint a confirmed failure before expiry.
	run := ctx
	if deadline, ok := ctx.Deadline(); ok {
		reserve := min(shutdown.CleanupGrace/2, time.Until(deadline)/2)
		var cancel context.CancelFunc
		run, cancel = context.WithDeadline(ctx, deadline.Add(-reserve))
		defer cancel()
	}
	monitor := exec.CommandContext(run, "/proc/self/exe", supervisorFlag)
	monitor.Env, monitor.Stdin = env, script
	// Only the supervisor reports diagnostics. The Bash child keeps its output private.
	var status bytes.Buffer
	monitor.Stdout, monitor.Stderr = &status, os.Stderr
	monitor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	monitor.ExtraFiles = []*os.File{lease, reader}
	// Closing the pipe on cancellation has the same effect as manager death.
	closeLifetime := sync.OnceValue(lifetime.Close)
	monitor.Cancel = closeLifetime
	err = monitor.Start()
	if err == nil {
		// After cancellation the supervisor continues to reap children. Keep
		// its lease and the in-flight journal phase until that is confirmed.
		finished := make(chan error, 1)
		go func() { finished <- monitor.Wait() }()
		drain, cancel := shutdown.WithGrace(ctx, context.WithoutCancel(ctx), shutdown.CleanupGrace/2)
		defer cancel()
		select {
		case err = <-finished:
			// CommandContext can report cancellation after the supervisor
			// already cleared its marker and committed a successful exit.
			if err != nil && errors.Is(err, run.Err()) && monitor.ProcessState.Success() {
				err = nil
			}
		case <-drain.Done():
			return errors.Join(ErrUnconfirmedGroup, drain.Err(), reader.Close(), closeLifetime())
		}
		if err != nil && status.String() == noLaunchStatus {
			err = errors.Join(ErrNotStarted, err)
		}
		err = errors.Join(err, checkHookGroup(fd, false))
	} else {
		err = errors.Join(ErrNotStarted, err)
	}
	// The journal advances according to the command's exit status.
	if closeErr := errors.Join(reader.Close(), closeLifetime()); closeErr != nil {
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
		if errors.Is(err, ErrNotStarted) {
			_, _ = io.WriteString(os.Stdout, noLaunchStatus)
		}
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

const supervisedHook = `readonly __wg_marker_path="$1"
shift
exec {__wg_marker}>&3
readonly __wg_marker
# Bash may run EXIT with the previous command's status on a fatal signal.
# Preserve termination by signal without certifying a successful exit.
for __wg_signal in HUP INT TERM PIPE ALRM USR1 USR2 XCPU XFSZ VTALRM SYS ABRT SEGV ILL BUS FPE TRAP; do
    trap "trap - EXIT $__wg_signal; builtin kill -$__wg_signal \$BASHPID" "$__wg_signal"
done
unset __wg_signal
trap 'if (( $? == 0 )); then
    for __wg_fd in 3 "$__wg_marker"; do
        if [[ /proc/self/fd/$__wg_fd -ef "$__wg_marker_path" ]]; then
            builtin printf %s ` + shellSuccess + ` >&"$__wg_fd" || :
            break
        fi
    done
fi' EXIT
` + bashHook

func supervise() error {
	// A hook or detached daemon must not inherit the journal lease or lifetime pipe.
	unix.CloseOnExec(journalFD)
	unix.CloseOnExec(lifetimeFD)
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return errors.Join(ErrNotStarted, fmt.Errorf("set child subreaper: %w", err))
	}
	fd, err := unix.Openat(journalFD, groupMarker, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if err != nil {
		return errors.Join(ErrNotStarted, fmt.Errorf("record hook group: %w", err))
	}
	clearGroup := func() error { return unix.Unlinkat(journalFD, groupMarker, 0) }
	marker := os.NewFile(uintptr(fd), groupMarker)
	defer marker.Close()
	if err := flock(marker, unix.LOCK_EX); err != nil {
		return errors.Join(ErrNotStarted, err, clearGroup())
	}
	// The supervisor can die before clearing the marker. Record successful
	// foreground completion so that a background job need not block manual
	// recovery. Hooks can redirect any descriptor, including the backup.
	// Only write through one that still points to this journal's marker.
	path, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return errors.Join(ErrNotStarted, err, clearGroup())
	}
	sh := exec.Command("bash", "-c", supervisedHook, "bash", path)
	sh.Stdin = os.Stdin
	sh.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	sh.ExtraFiles = []*os.File{marker}
	if err := sh.Start(); err != nil {
		return errors.Join(ErrNotStarted, fmt.Errorf("start bash: %w", err), clearGroup())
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
	if waitErr != nil {
		if err := sh.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return errors.Join(waitErr, err)
		}
	}
	shellErr := sh.Wait()
	if shellErr == nil && (waitErr == nil || errors.Is(waitErr, context.Canceled)) {
		// The shell can also exit between the last poll and Kill. Wait then
		// proves success, and deliberate background jobs must survive.
		return clearGroup()
	}
	if err := reapHookChildren(); err != nil {
		return errors.Join(waitErr, shellErr, err)
	}
	return errors.Join(waitErr, shellErr, clearGroup())
}

// Each time a child exits, its descendants become children of this dedicated
// subreaper, even if they started another process group or session.
func reapHookChildren() error {
	flags := unix.WALL | unix.WNOHANG
	for {
		pid, err := unix.Wait4(-1, nil, flags, nil)
		if err == unix.ECHILD {
			return nil
		}
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return fmt.Errorf("wait for hook children: %w", err)
		}
		if pid != 0 {
			flags = unix.WALL | unix.WNOHANG
			continue
		}
		if err := killHookChildren(); err != nil {
			return err
		}
		flags = unix.WALL // Wait for a signalled child before scanning again.
	}
}

func killHookChildren() error {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}
	found := false
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		// Only signal our own direct children. WNOWAIT pins their PIDs until
		// the next wait4; no other thread in this supervisor reaps children.
		var status unix.Siginfo
		for {
			err = unix.Waitid(unix.P_PID, pid, &status, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT|unix.WALL, nil)
			if err != unix.EINTR {
				break
			}
		}
		if err == unix.ECHILD || err == unix.ESRCH {
			continue
		}
		if err != nil {
			return fmt.Errorf("identify hook child: %w", err)
		}
		found = true
		if err := unix.Kill(pid, unix.SIGKILL); err != nil && err != unix.ESRCH {
			return fmt.Errorf("stop hook child: %w", err)
		}
	}
	if !found {
		return errors.New("cannot locate surviving hook children in procfs")
	}
	return nil
}

// Keep the shell unreaped for the caller's Wait.
// On kernels without pidfds, poll the lifetime pipe and inspect the child with
// waitid(WNOWAIT).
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
		// Prefer a completed shell over a concurrent disconnect. Check
		// waitid even with a pidfd if the lifetime pipe woke us first.
		if pidfd >= 0 {
			if fds[1].Revents&unix.POLLIN != 0 {
				return nil
			}
			if fds[0].Revents == 0 {
				return fmt.Errorf("unexpected hook descriptor events: %d", fds[1].Revents)
			}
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
		if fds[0].Revents != 0 {
			return context.Canceled
		}
	}
}
