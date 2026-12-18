//go:build !simhost

package vpn

import (
	"context"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

func socketDirectory() string { return "/var/run" }

// Open reads the device through its kernel interface or userspace socket.
func (c Control) Open(ctx context.Context, name string) (*Device, error) {
	if c.Userspace {
		dump, err := c.socket().readDevice(ctx, c, true)
		if err != nil {
			return nil, err
		}
		return &Device{Device: &dump.device, userspaceHeaders: dump.headers, control: c, configure: func(cfg wgtypes.Config) error {
			return c.socket().request(ctx, userspaceConfig(cfg), nil)
		}}, nil
	}
	return c.openKernel(ctx, name)
}

func (c Control) Stats(ctx context.Context, name string) (*DeviceStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.Userspace {
		return c.kernelStats(ctx, name)
	}
	dump, err := c.socket().readDevice(ctx, c, false)
	if err != nil {
		return nil, err
	}
	return publicStats(&dump.device), nil
}

// UserspaceReady waits for the daemon to acknowledge an empty UAPI update.
// It changes no settings and its cost is independent of the number of peers.
func (c Control) UserspaceReady(ctx context.Context) bool {
	socket := c.socket()
	socket.timeout = time.Second
	return socket.request(ctx, "set=1\n\n", nil) == nil
}
