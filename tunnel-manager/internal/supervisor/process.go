// Package supervisor owns the lifetime and control socket of a userspace VPN.
package supervisor

import (
	"context"
	"os"
	"os/exec"
	"sync/atomic"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// controlName is the manager's private UAPI socket basename. A colon is
// illegal in a Linux interface name, keeping these names distinct.
func controlName(socketID string) string { return ":" + socketID[1:] }

type Process struct {
	Kind              string
	ControlName       string
	PacketSyntax      vpn.UserspacePacketSyntax
	ScalarHeadersOnly bool
	cmd               *exec.Cmd
	lifetime          context.Context
	stopping          atomic.Bool
	cleanup           func() error
}

func (p *Process) Lifetime() context.Context { return p.lifetime }

func (p *Process) Stop() error {
	p.stopping.Store(true)
	_ = p.cmd.Process.Signal(os.Interrupt)
	select {
	case <-p.lifetime.Done():
	case <-time.After(2 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.lifetime.Done()
	}
	return p.cleanup()
}
