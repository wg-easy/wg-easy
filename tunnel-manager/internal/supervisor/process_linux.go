//go:build !simhost

package supervisor

import (
	"cmp"
	"context"
	"debug/buildinfo"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"syscall"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Executable honors the deprecated quick-script override for compatible userspace daemons.
func Executable(kind string) string {
	return cmp.Or(os.Getenv("WG_QUICK_USERSPACE_IMPLEMENTATION"), kind+"-go")
}

func Start(ctx context.Context, name, kind, control string, tun, binary *os.File, crashes chan<- error) (*Process, error) {
	staging, private, public := socketPaths(name, kind, control)
	listener, err := openControlSocket(staging, private, public)
	if err != nil {
		return nil, err
	}
	cleanup := listener.cleanup
	fd, err := listener.File()
	if err != nil {
		return nil, errors.Join(err, listener.Close(), cleanup())
	}
	// The daemon watches the public inode with inotify. Finish publishing all
	// hard links before it installs that watch.
	if err := listener.Close(); err != nil {
		return nil, errors.Join(err, fd.Close(), cleanup())
	}
	cmd := daemonCommand(name, tun, fd, binary)
	if err := cmd.Start(); err != nil {
		return nil, errors.Join(err, fd.Close(), cleanup())
	}
	if err := fd.Close(); err != nil {
		// The daemon already inherited its own descriptor.
		slog.Warn("close manager copy of userspace control socket", "interface", name, "error", err)
	}
	reportsDefaultHeader, err := vpn.ProbeUserspace(ctx, private, listener.inode)
	if err != nil {
		_ = cmd.Process.Kill()
		return nil, errors.Join(err, cmd.Wait(), cleanup())
	}
	lifetime, cancel := context.WithCancel(context.Background())
	p := &Process{lifetime: lifetime, Kind: kind, ControlName: controlName(control), handle: processHandle{cmd: cmd}, cleanup: cleanup, staging: staging, socket: listener.inode}
	if kind == vpn.AmneziaWG {
		var info *buildinfo.BuildInfo
		if !reportsDefaultHeader {
			// A compatible executable can lack Go build information.
			info, _ = buildinfo.ReadFile(fmt.Sprintf("/proc/%d/exe", cmd.Process.Pid))
		}
		p.PacketSyntax = vpn.DetectPacketSyntax(reportsDefaultHeader, info)
		p.HeaderRanges = vpn.SupportsHeaderRanges(p.PacketSyntax, info)
	}
	go p.watch(crashes, cancel)
	return p, nil
}

func daemonCommand(name string, tun, socket, binary *os.File) *exec.Cmd {
	// ExtraFiles maps the checked executable to fd 5 in the child. Keep
	// the original argv[0] for daemons that select behavior by basename.
	cmd := exec.Command("/proc/self/fd/5", "-f", name)
	cmd.Args[0] = binary.Name()
	cmd.Env = append(os.Environ(), "WG_TUN_FD=3", "WG_UAPI_FD=4", "WG_PROCESS_FOREGROUND=1")
	cmd.ExtraFiles = []*os.File{tun, socket, binary}
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return cmd
}

func (p *Process) watch(crashes chan<- error, cancel context.CancelFunc) {
	err := p.handle.cmd.Wait()
	unexpected := !p.handle.stopping.Load()
	// Teardown can start as soon as the crash is delivered. A down hook
	// must see that the daemon is already gone and use its own lifetime.
	cancel()
	if !unexpected {
		return
	}
	if err == nil {
		err = errors.New("unexpected exit")
	}
	select {
	case crashes <- fmt.Errorf("%s: %w", p.handle.cmd.Args[0], err):
	default: // One failure already requested a full teardown.
	}
}
