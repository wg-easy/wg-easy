//go:build !simhost

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync/atomic"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
)

type processHandle struct {
	cmd      *exec.Cmd
	stopping atomic.Bool
}

// checkStaging checks what the daemon would unlink when closing its inherited
// listener. The original socket and stale sockets are safe for teardown.
func (p *Process) checkStaging(ctx context.Context) error {
	info, err := os.Lstat(p.staging)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if os.SameFile(info, p.socket) {
		return nil
	}
	return checkInactiveSocket(ctx, p.staging, info)
}

// RunningExecutable identifies the actual daemon even after its original
// pathname has been replaced. Userspace tunnels run on Linux.
func (p *Process) RunningExecutable() (os.FileInfo, error) {
	return os.Stat(fmt.Sprintf("/proc/%d/exe", p.handle.cmd.Process.Pid))
}

func (p *Process) Stop(ctx context.Context) error {
	// Reserve part of a short shutdown budget for confirming SIGKILL.
	interrupt := 2 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		interrupt = min(interrupt, time.Until(deadline)/2)
	}
	grace, cancel := context.WithTimeout(ctx, interrupt)
	defer cancel()
	p.handle.stopping.Store(true)
	if p.checkStaging(grace) != nil {
		// During shutdown the daemon must still exit. Let recovery inspect
		// the foreign entry without a graceful listener close unlinking it.
		_ = p.handle.cmd.Process.Kill()
	} else {
		_ = p.handle.cmd.Process.Signal(os.Interrupt)
	}
	select {
	case <-p.lifetime.Done():
	case <-grace.Done():
		_ = p.handle.cmd.Process.Kill()
		if p.lifetime.Err() == nil {
			reap, cancel := context.WithTimeout(ctx, shutdown.CleanupGrace)
			defer cancel()
			select {
			case <-p.lifetime.Done():
			case <-reap.Done():
				// Leave the socket names and generation for recovery while
				// watch continues waiting for the daemon to release its TUN.
				return fmt.Errorf("userspace daemon exit unconfirmed: %w", reap.Err())
			}
		}
	}
	return p.cleanup()
}
