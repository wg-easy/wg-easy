package network

import (
	"errors"
	"fmt"
	"syscall"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Userspace binds at configure. The kernel binds when the link is raised.
func listener(backend driverSelection) prerequisite {
	return prerequisite{
		backend:  backend,
		handoff:  preUpHook,
		check:    func(a *admission) error { return a.probeListener(false) },
		deferred: func(a *admission) error { return a.probeListener(true) },
		verify: func(x *startup) error {
			device, err := x.m.readDeviceStats(x.ctx, x.name)
			if err != nil {
				return err
			}
			return x.verifyListener(device)
		},
	}
}

func (a *admission) probeListener(preUp bool) error {
	port := a.next.Device.ListenPort
	unchanged := int(port) == a.previousPort
	if unchanged && a.old != nil {
		return nil // The serving generation still owns this port.
	}
	// PreUp can arrange a cold handoff or reclaim the released port.
	// A distinct warm port must be available across all down hooks.
	if preUp && (a.phase == coldStart || unchanged) {
		return nil
	}
	if err := CheckListenPort(a.name, port); err != nil {
		// A released original port is needed for restoration as well.
		if unchanged {
			return prerequisiteFailure{cause: err, shared: true}
		}
		return prerequisiteFailure{cause: err, rejection: rejectNetwork}
	}
	return nil
}

func (x *startup) verifyListener(device *vpn.DeviceStats) error {
	if port := x.next.Device.ListenPort; device.ListenPort != int(port) {
		return fmt.Errorf("expected UDP listen port %d for %s, observed %d", port, x.name, device.ListenPort)
	}
	return nil
}

// A probe reserves no socket. Userspace can bind when the device is
// configured, while the kernel binds when the link is brought up.
func (x *startup) bindError(err error) error {
	if errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("bind UDP listen port %d for %s: %w", x.next.Device.ListenPort, x.name, err)
	}
	return err
}
