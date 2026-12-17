//go:build linux || simhost

package network

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/supervisor"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func (d *restartDriver) checkExecutable() error {
	binary, err := userspaceExecutable(d.kind)
	if err != nil {
		return err
	}
	return d.verifyExecutable(binary)
}

func (d *restartDriver) verifyExecutable(binary os.FileInfo) error {
	if !os.SameFile(binary, d.executable) || binary.Size() != d.executable.Size() || !binary.ModTime().Equal(d.executable.ModTime()) {
		return fmt.Errorf("userspace %s executable changed after restart preflight", d.kind)
	}
	return nil
}

func (d *restartDriver) recheck(ctx context.Context, settings *vpn.AmneziaSettings) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.executable != nil {
		if err := d.checkExecutable(); err != nil {
			return err
		}
		return checkTUNAccess()
	}
	driver, err := newLinkDriver(ctx, d.kind, settings)
	if err != nil {
		return err
	}
	if driver.executable != nil {
		return fmt.Errorf("kernel %s driver unavailable after restart preflight", d.kind)
	}
	return nil
}

// Keep the volume and interface hash from socketID in a separate probe name.
// The daemon needs a public socket even for an unconfigured probe TUN.
func replacementProbeName(control string) string {
	return "wgp" + strings.TrimPrefix(control, "wgt")
}

func recoverSockets(name, control string) error {
	return visitSocketNames(name, control, supervisor.Recover)
}

func checkSocketSlots(name, owner string, serving vpn.Control) error {
	return visitSocketNames(name, socketID(owner, name), func(name, kind, control string) error {
		return supervisor.CheckRecovery(name, kind, control, serving)
	})
}

func visitSocketNames(name, control string, visit func(name, kind, control string) error) error {
	probe := replacementProbeName(control)
	for _, backend := range []string{vpn.WireGuard, vpn.AmneziaWG} {
		if err := visit(name, backend, control); err != nil {
			return err
		}
		if err := visit(probe, backend, probe); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) checkSocketPublication(r *state.HookRecord, d *restartDriver, serving bool) error {
	control := socketID(r.Owner, r.Name)
	if !serving {
		// Startup recovers private names on both backends before creating a link.
		if err := recoverSockets(r.Name, control); err != nil {
			return err
		}
	}
	if d.executable == nil {
		return nil
	}
	if serving {
		if err := supervisor.CheckPublicHandoff(r.Name, d.kind, control, m.generation(r.Name).runtime.daemon); err != nil {
			return err
		}
		probe := replacementProbeName(control)
		if err := supervisor.Recover(probe, d.kind, probe); err != nil {
			return err
		}
		return supervisor.CheckSocketPublication(probe, d.kind, probe, true)
	}
	return supervisor.CheckSocketPublication(r.Name, d.kind, control, false)
}
