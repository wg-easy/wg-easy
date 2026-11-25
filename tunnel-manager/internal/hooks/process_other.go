//go:build !linux

package hooks

import (
	"context"
	"os"
	"os/exec"
)

func MaybeRunSupervisor() {}

func WaitForHook(*os.File) error { return nil }

func runHook(ctx context.Context, script string, env []string, _ *os.File) error {
	sh := exec.CommandContext(ctx, "bash", "-c", script)
	sh.Env = env
	return sh.Run()
}
