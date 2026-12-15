//go:build !simhost

package firewall

import (
	"context"
	"errors"
	"fmt"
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
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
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
	// A helper can inherit the output pipe even after iptables exits.
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		commandErr := fmt.Errorf("%s %s: %w: %s", binary, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		// CommandContext reports the signal as an ExitError when it kills a
		// running command. Keep a completed xtables rejection distinguishable.
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == -1 && ctx.Err() != nil {
			return string(out), errors.Join(commandErr, ctx.Err())
		}
		return string(out), commandErr
	}
	return string(out), nil
}
