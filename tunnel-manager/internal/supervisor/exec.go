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
)

type processHandle struct {
	cmd      *exec.Cmd
	stopping atomic.Bool
}

// checkStaging checks what the daemon would unlink when closing its inherited
// listener. The original socket and stale sockets are safe for teardown.
func (p *Process) checkStaging() error {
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
	return checkInactiveSocket(p.staging, info)
}

// RunningExecutable identifies the actual daemon even after its original
// pathname has been replaced. Userspace tunnels run on Linux.
func (p *Process) RunningExecutable() (os.FileInfo, error) {
	return os.Stat(fmt.Sprintf("/proc/%d/exe", p.handle.cmd.Process.Pid))
}

func (p *Process) Stop(ctx context.Context) error {
	grace, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	p.handle.stopping.Store(true)
	if p.checkStaging() != nil {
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
		<-p.lifetime.Done()
	}
	return p.cleanup()
}
