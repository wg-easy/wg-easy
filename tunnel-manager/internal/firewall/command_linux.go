//go:build !simhost

package firewall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func checkTool(binary string) error {
	_, err := exec.LookPath(binary)
	return err
}

func command(ctx context.Context, binary, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, binary, append([]string{"-w", "2"}, args...)...)
	// A command waiting on the xtables lock must not outlive its generation.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = nil // runCommand owns cancellation through the output drain.
	out, err := runCommand(ctx, cmd, input)
	if err != nil {
		commandErr := fmt.Errorf("%s %s: %w: %s", binary, strings.Join(args, " "), err, strings.TrimSpace(out))
		// Keep a completed xtables rejection distinguishable from a signal.
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == -1 && ctx.Err() != nil {
			return out, errors.Join(commandErr, ctx.Err())
		}
		return out, commandErr
	}
	return out, nil
}

func runCommand(ctx context.Context, cmd *exec.Cmd, input string) (string, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return "", err
	}
	defer reader.Close()
	cmd.Stdout, cmd.Stderr = writer, writer
	var stdin io.WriteCloser
	if input != "" {
		stdin, err = cmd.StdinPipe()
		if err != nil {
			return "", errors.Join(err, writer.Close())
		}
	}
	err = cmd.Start()
	writer.Close()
	if err != nil {
		return "", err
	}
	var out strings.Builder
	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(&out, reader)
		drained <- err
	}()
	// Wait closes StdinPipe even if a helper inherited stdin without
	// reading the whole restore batch.
	var written chan error
	if stdin != nil {
		written = make(chan error, 1)
		go func() {
			_, err := io.WriteString(stdin, input)
			stdin.Close()
			written <- err
		}()
	}
	drainErr := waitForOutput(ctx, cmd.Process.Pid, reader, drained)
	err = cmd.Wait()
	if written != nil {
		if writeErr := <-written; err == nil && drainErr == nil {
			err = writeErr
		}
	}
	// A completed rejection (e.g. a name collision) remains authoritative.
	if err != nil {
		return out.String(), err
	}
	return out.String(), drainErr
}

// Observe wrapper exit without reaping it. Its PID pins the process group
// until any cancellation callback has finished signaling surviving helpers.
func waitForOutput(ctx context.Context, pid int, reader *os.File, drained <-chan error) error {
	run, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	interrupted := make(chan error, 1)
	stop := context.AfterFunc(run, func() {
		err := unix.Kill(-pid, unix.SIGKILL)
		if err == unix.ESRCH {
			err = nil
		}
		reader.Close()
		interrupted <- errors.Join(context.Cause(run), err)
	})
	var status unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &status, unix.WEXITED|unix.WNOWAIT, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			cancel(fmt.Errorf("wait for xtables: %w", err))
		}
		break
	}
	timer := time.AfterFunc(time.Second, func() { cancel(exec.ErrWaitDelay) })
	err := <-drained
	timer.Stop()
	if !stop() {
		return <-interrupted
	}
	return err
}
