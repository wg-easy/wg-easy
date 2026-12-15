// Package supervisor owns the lifetime and control socket of a userspace VPN.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// controlName is the manager's private UAPI socket basename. A colon is
// illegal in a Linux interface name, keeping these names distinct.
func controlName(socketID string) string { return ":" + socketID[1:] }

// wg(8) and awg(8) use the public socket. The manager connects through
// the private socket so an edit cannot follow a reused public name.
func socketPaths(name, kind, control string) (staging, private, public string) {
	private = vpn.UserspaceSocketPath(kind, controlName(control))
	dir := filepath.Dir(private)
	return filepath.Join(dir, ".wg-easy", control), private, filepath.Join(dir, name+".sock")
}

// RecoveryControl identifies the same published socket a cold manager found
// at the primary name and returns the private control used for peer reads.
func RecoveryControl(name, kind, id string) (vpn.Control, func() error, error) {
	_, private, public := socketPaths(name, kind, id)
	inode, err := os.Lstat(private)
	if err != nil {
		return vpn.Control{}, nil, err
	}
	check := func() error {
		for _, path := range []string{private, public} {
			if err := checkControlAlias(path, inode); err != nil {
				return err
			}
		}
		return nil
	}
	if err := check(); err != nil {
		return vpn.Control{}, nil, err
	}
	return vpn.Control{Name: controlName(id), Kind: kind, Userspace: true, SocketInode: inode}, check, nil
}

type Process struct {
	Kind         string
	ControlName  string
	PacketSyntax vpn.UserspacePacketSyntax
	HeaderRanges bool
	cmd          *exec.Cmd
	lifetime     context.Context
	stopping     atomic.Bool
	cleanup      func() error
	staging      string
	socket       os.FileInfo
}

// Control binds each UAPI request to the listener inherited by this daemon.
func (p *Process) Control() vpn.Control {
	return vpn.Control{
		Name: p.ControlName, Kind: p.Kind, Userspace: true, SocketInode: p.socket,
		PacketSyntax: p.PacketSyntax, HeaderRanges: p.HeaderRanges,
	}
}

// CheckControl rejects a replaced private name. A supervised process can
// still be stopped by its handle after the alias has already been removed.
func (p *Process) CheckControl() error {
	err := checkControlAlias(vpn.UserspaceSocketPath(p.Kind, p.ControlName), p.socket)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func checkControlAlias(path string, inode os.FileInfo) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 || !os.SameFile(info, inode) {
		return fmt.Errorf("userspace control socket changed at %s", path)
	}
	return nil
}

func checkInactiveSocket(path string, info os.FileInfo) error {
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("unexpected file at %s", path)
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		return errors.Join(fmt.Errorf("userspace control socket %s is still active", path), conn.Close())
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return nil
	}
	return err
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
	return os.Stat(fmt.Sprintf("/proc/%d/exe", p.cmd.Process.Pid))
}

func (p *Process) Lifetime() context.Context { return p.lifetime }

func (p *Process) Stop(ctx context.Context) error {
	grace, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	p.stopping.Store(true)
	if p.checkStaging() != nil {
		// During shutdown the daemon must still exit. Let recovery inspect
		// the foreign entry without a graceful listener close unlinking it.
		_ = p.cmd.Process.Kill()
	} else {
		_ = p.cmd.Process.Signal(os.Interrupt)
	}
	select {
	case <-p.lifetime.Done():
	case <-grace.Done():
		_ = p.cmd.Process.Kill()
		<-p.lifetime.Done()
	}
	return p.cleanup()
}
