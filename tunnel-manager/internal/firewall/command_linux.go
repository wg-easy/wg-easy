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
)

func checkTool(binary string) error {
	_, err := exec.LookPath(binary)
	return err
}

func command(ctx context.Context, binary, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, binary, append([]string{"-w", "2"}, args...)...)
	// A command waiting on the xtables lock must not outlive its generation.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error {
		// Kill a waiting wrapper and its helper together. A surviving child
		// can hold the output pipe or finish a stale firewall change.
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	out, err := runCommand(ctx, cmd, input)
	if err != nil {
		commandErr := fmt.Errorf("%s %s: %w: %s", binary, strings.Join(args, " "), err, strings.TrimSpace(out))
		// CommandContext reports the signal as an ExitError when it kills a
		// running command. Keep a completed xtables rejection distinguishable.
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == -1 && ctx.Err() != nil {
			return out, errors.Join(commandErr, ctx.Err())
		}
		return out, commandErr
	}
	return out, nil
}

// Once the wrapper exits, os/exec stops watching the context. Own the
// output pipe so an inherited descriptor cannot keep the next firewall
// operation waiting for the entire drain timeout after a disconnect.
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
	// Wait closes StdinPipe when the wrapper exits, even if a helper
	// inherited stdin without reading the whole restore batch.
	var written chan error
	if stdin != nil {
		written = make(chan error, 1)
		go func() {
			_, err := io.WriteString(stdin, input)
			stdin.Close()
			written <- err
		}()
	}
	err = cmd.Wait()
	if written != nil {
		if writeErr := <-written; err == nil {
			err = writeErr
		}
	}
	drain, cancel := context.WithTimeoutCause(ctx, time.Second, exec.ErrWaitDelay)
	defer cancel()
	stop := context.AfterFunc(drain, func() { reader.Close() })
	drainErr := <-drained
	stop()
	// A completed rejection (e.g. a name collision) remains authoritative.
	if err != nil {
		return out.String(), err
	}
	if errors.Is(drainErr, os.ErrClosed) {
		drainErr = context.Cause(drain)
	}
	return out.String(), drainErr
}
