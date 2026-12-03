package supervisor

import (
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
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// wg(8) and awg(8) use the public socket. The manager connects through
// the private socket so an edit cannot follow a reused public name.
func socketPaths(name, kind, control string) (staging, private, public string) {
	private = vpn.UserspaceSocketPath(kind, controlName(control))
	dir := filepath.Dir(private)
	return filepath.Join(dir, ".wg-easy", control), private, filepath.Join(dir, name+".sock")
}

func removeSocket(path string, owner os.FileInfo) error {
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
	return os.Remove(path)
}

// Recover releases socket names left by SIGKILL while holding the installation lease.
func Recover(name, kind, control string) error {
	staging, private, public := socketPaths(name, kind, control)
	for _, path := range []string{private, staging} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("unexpected file at %s", path)
		}
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			return errors.Join(fmt.Errorf("userspace control socket %s is still active", path), conn.Close())
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return err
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

func publishSocket(staging, private, public string) (func() error, error) {
	info, err := os.Lstat(staging)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(staging, 0600); err != nil {
		return nil, err
	}
	if err := os.Link(staging, private); err != nil {
		return nil, err
	}
	if err := os.Link(private, public); err != nil {
		return nil, errors.Join(err, removeSocket(private, info))
	}
	cleanup := func() error {
		if err := removeSocket(public, info); err != nil {
			return err
		}
		return removeSocket(private, info)
	}
	return cleanup, nil
}

func Start(name, kind, control string, tun *os.File, crashes chan<- error) (*Process, error) {
	staging, private, public := socketPaths(name, kind, control)
	if err := os.MkdirAll(filepath.Dir(public), 0755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(staging), 0700); err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: staging, Net: "unix"})
	if err != nil {
		return nil, err
	}
	cleanup, err := publishSocket(staging, private, public)
	if err != nil {
		return nil, errors.Join(err, listener.Close())
	}
	fd, err := listener.File()
	if err != nil {
		return nil, errors.Join(err, listener.Close(), cleanup())
	}
	// The daemon watches the public inode with inotify. Finish publishing all
	// hard links before it installs that watch.
	if err := listener.Close(); err != nil {
		return nil, errors.Join(err, fd.Close(), cleanup())
	}
	// Honor the deprecated quick-script override for compatible userspace daemons.
	executable := os.Getenv("WG_QUICK_USERSPACE_IMPLEMENTATION")
	if executable == "" {
		executable = kind + "-go"
	}
	cmd := exec.Command(executable, "-f", name)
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
	reportsDefaultHeader, err := vpn.ProbeUserspace(private)
	if err != nil {
		_ = cmd.Process.Kill()
		return nil, errors.Join(err, cmd.Wait(), cleanup())
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Process{lifetime: ctx, Kind: kind, ControlName: controlName(control), cmd: cmd, cleanup: cleanup}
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
