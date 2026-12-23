//go:build !linux

package hooks

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
)

func MaybeRunSupervisor() {}

func WaitForHook(context.Context, *os.File, bool) error { return nil }

func runHook(ctx context.Context, script io.Reader, env []string, _ *os.File) error {
	sh := exec.CommandContext(ctx, "bash", "-c", bashHook)
	sh.Env, sh.Stdin = env, script
	if err := sh.Start(); err != nil {
		return errors.Join(ErrNotStarted, err)
	}
	return sh.Wait()
}
