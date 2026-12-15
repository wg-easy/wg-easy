package supervisor

import (
	"cmp"
	"context"
	"debug/buildinfo"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func removeSocket(path string, owner os.FileInfo) error {
	return withSocket(path, owner, os.Remove)
}

func withSocket(path string, owner os.FileInfo, operation func(string) error) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(info, owner) {
		return nil // A replacement belongs to someone else.
	}
	return operation(path)
}

// Recover releases socket names left by SIGKILL while holding the installation lease.
func Recover(name, kind, control string) error {
	return inspectSockets(name, kind, control, vpn.Control{}, true)
}

// CheckRecovery verifies the slots teardown must reclaim before PostDown.
// The serving socket's own links become recoverable when its daemon stops.
func CheckRecovery(name, kind, control string, serving vpn.Control) error {
	return inspectSockets(name, kind, control, serving, false)
}

// CheckPublicHandoff accepts an empty name or a socket that teardown will
// withdraw. A mount over the live alias can leave its daemon running.
func CheckPublicHandoff(name, kind, control string, serving *Process) error {
	staging, private, public := socketPaths(name, kind, control)
	info, err := os.Lstat(public)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if serving != nil && os.SameFile(info, serving.socket) {
		return nil
	}
	if info.Mode()&os.ModeSocket != 0 {
		for _, path := range []string{private, staging} {
			alias, err := os.Lstat(path)
			if err == nil && os.SameFile(alias, info) {
				// CheckRecovery already verified this generated socket.
				return nil
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return &os.PathError{Op: "publish socket", Path: public, Err: os.ErrExist}
}

func inspectSockets(name, kind, control string, serving vpn.Control, remove bool) error {
	staging, private, public := socketPaths(name, kind, control)
	if serving.SocketInode != nil && serving.Kind == kind && serving.Name == controlName(control) {
		// Stop also releases the published name if the other entries vanished.
		if err := withSocket(public, serving.SocketInode, state.CheckRemoval); err != nil {
			return err
		}
	}
	for _, path := range []string{private, staging} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if serving.SocketInode == nil || !os.SameFile(info, serving.SocketInode) {
			if err := checkInactiveSocket(path, info); err != nil {
				return err
			}
		}
		if !remove {
			for _, alias := range []string{public, staging, private} {
				if err := withSocket(alias, info, state.CheckRemoval); err != nil {
					return err
				}
			}
			continue
		}
		if err := errors.Join(removeSocket(public, info), removeSocket(staging, info)); err != nil {
			return err
		}
		if err := removeSocket(private, info); err != nil {
			return err
		}
	}
	return nil
}

func publishSocket(staging, private, public string, info os.FileInfo) (func() error, error) {
	if err := os.Chmod(staging, 0600); err != nil {
		return nil, err
	}
	if err := os.Link(staging, private); err != nil {
		return nil, err
	}
	if public != "" {
		if err := os.Link(private, public); err != nil {
			return nil, errors.Join(err, removeSocket(private, info))
		}
	}
	cleanup := func() error {
		if public != "" {
			if err := removeSocket(public, info); err != nil {
				return err
			}
		}
		return removeSocket(private, info)
	}
	return cleanup, nil
}

// Executable honors the deprecated quick-script override for compatible userspace daemons.
func Executable(kind string) string {
	return cmp.Or(os.Getenv("WG_QUICK_USERSPACE_IMPLEMENTATION"), kind+"-go")
}

type controlListener struct {
	*net.UnixListener
	staging string
	inode   os.FileInfo
	cleanup func() error
}

func (l *controlListener) Close() error {
	return errors.Join(l.UnixListener.Close(), removeSocket(l.staging, l.inode))
}

func openControlSocket(staging, private, public string) (*controlListener, error) {
	if err := os.MkdirAll(filepath.Dir(private), 0755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(staging), 0700); err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: staging, Net: "unix"})
	if err != nil {
		return nil, err
	}
	listener.SetUnlinkOnClose(false)
	info, err := os.Lstat(staging)
	if err != nil {
		return nil, errors.Join(err, listener.Close())
	}
	l := &controlListener{UnixListener: listener, staging: staging, inode: info}
	l.cleanup, err = publishSocket(staging, private, public, info)
	if err != nil {
		return nil, errors.Join(err, l.Close())
	}
	return l, nil
}

// CheckSocketPublication exercises the same bind and hard links as startup.
// While the old daemon serves, use only the installation's private probe names.
func CheckSocketPublication(name, kind, control string, serving bool) error {
	staging, private, public := socketPaths(name, kind, control)
	if serving {
		public = ""
	}
	listener, err := openControlSocket(staging, private, public)
	if err != nil {
		return err
	}
	return errors.Join(listener.Close(), listener.cleanup())
}

func Start(ctx context.Context, name, kind, control string, tun *os.File, crashes chan<- error) (*Process, error) {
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
	cmd := exec.Command(Executable(kind), "-f", name)
	cmd.Env = append(os.Environ(), "WG_TUN_FD=3", "WG_UAPI_FD=4", "WG_PROCESS_FOREGROUND=1")
	cmd.ExtraFiles = []*os.File{tun, fd}
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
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
	p := &Process{lifetime: lifetime, Kind: kind, ControlName: controlName(control), cmd: cmd, cleanup: cleanup, staging: staging, socket: listener.inode}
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

func (p *Process) watch(crashes chan<- error, cancel context.CancelFunc) {
	err := p.cmd.Wait()
	unexpected := !p.stopping.Load()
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
	case crashes <- fmt.Errorf("%s: %w", p.cmd.Path, err):
	default: // One failure already requested a full teardown.
	}
}
