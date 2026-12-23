//go:build simhost

package supervisor

import (
	"context"
	"errors"
	"os"
	"sync"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

type processHandle struct {
	executable os.FileInfo
	cancel     context.CancelFunc
}

// StartSimulated publishes actual Unix socket aliases in the test namespace.
// Device operations use the raw device store in place of a UAPI listener.
func StartSimulated(link *simhost.Link, control string, executable os.FileInfo) (*Process, error) {
	staging, private, public := socketPaths(link.Device.Name, link.Protocol, control)
	listener, err := openControlSocket(staging, private, public)
	if err != nil {
		return nil, err
	}
	if err := removeSocket(staging, listener.inode); err != nil {
		return nil, errors.Join(err, listener.Close(), listener.cleanup())
	}
	if err := link.Create(); err != nil {
		return nil, errors.Join(err, listener.Close(), listener.cleanup())
	}
	lifetime, cancel := context.WithCancel(context.Background())
	closeListener := sync.OnceValue(listener.Close)
	cleanup := func() error {
		current, err := simhost.Read()
		if err == nil && current != nil && current.Index == link.Index && current.Group == link.Group &&
			current.Protocol == link.Protocol && current.Device.Type == link.Device.Type {
			err = simhost.Remove()
		}
		return errors.Join(err, closeListener(), listener.cleanup())
	}
	return &Process{Kind: link.Protocol, ControlName: controlName(control), lifetime: lifetime,
		socket: listener.inode, cleanup: cleanup, handle: processHandle{executable: executable, cancel: cancel}}, nil
}

func (p *Process) RunningExecutable() (os.FileInfo, error) {
	return p.handle.executable, nil
}

func (p *Process) Stop(context.Context) error {
	p.handle.cancel()
	return p.cleanup()
}
