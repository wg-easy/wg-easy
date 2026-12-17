//go:build linux || simhost

package supervisor

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"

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
			if err := checkInactiveSocket(context.Background(), path, info); err != nil {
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
