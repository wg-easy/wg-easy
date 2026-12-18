package network

import (
	"context"
	"errors"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Admission selects the driver at creation. Unprepared starts discover
// it when creating the actual link, before either listener consumer.
type driverSelection uint8

const (
	anyDriver driverSelection = iota
	kernelDriver
	userspaceDriver
)

func (d driverSelection) matches(plan *startPlan, m *Manager, name string) bool {
	if d == anyDriver {
		return true
	}
	if plan != nil && plan.next.driver != nil {
		return (d == userspaceDriver) == (plan.next.driver.executable != nil)
	}
	return (d == userspaceDriver) == (m.generation(name).runtime.daemon != nil)
}

func (a *admission) socketRemoval() error {
	r, serving := a.old, a.inherited
	if daemon := a.m.generation(r.Name).runtime.daemon; daemon != nil {
		serving = daemon.Control()
	}
	return proposalBlocker(checkSocketSlots(r.Name, r.Owner, serving))
}

// Driver capabilities influence the rest of admission, including endpoint
// scope. Select once, even when a down hook may supply a publication slot.
func (a *admission) selectDriver() error {
	s := &a.next
	if a.old == nil {
		if err := vpn.ValidatePeers(s.peers); err != nil {
			return err
		}
		if err := a.m.checkNewLink(a.name, a.kind); err != nil {
			return err
		}
	}
	if a.phase != beforeDown && a.phase != coldStart {
		return nil
	}
	// Resumed preparation and restoration already have a selected driver.
	if s.driver != nil {
		return s.driver.recheck(a.ctx, s.Device.Amnezia)
	}
	var err error
	if a.old != nil {
		s.driver, err = a.m.checkReplacementDriver(a.ctx, a.old, s.Device.Amnezia)
	} else {
		s.driver, err = newLinkDriver(a.ctx, a.kind, s.Device.Amnezia)
	}
	return err
}

// Unlike the generated slots needed at deletion, the replacement's public
// socket can be released by PostDown. PreUp runs after creation.
func (a *admission) creationResources() error {
	if a.phase == coldStart {
		return a.probeColdDriver()
	}
	driver := a.next.driver
	if a.departed != nil {
		if err := a.m.checkSocketPublication(a.departed, driver, false); err != nil {
			return err
		}
	}
	if a.phase != beforeDown {
		if err := driver.recheck(a.ctx, a.next.Device.Amnezia); err != nil {
			return proposalBlocker(err)
		}
	}
	if a.old != nil {
		return proposalBlocker(a.m.checkSocketPublication(a.old, driver, true))
	}
	return nil
}

func (a *admission) probeColdDriver() (err error) {
	m, name, driver := a.m, a.name, a.next.driver
	if driver.executable == nil {
		// Kernel creation also recovers generated sockets on both backends.
		owner, err := m.owner.Claim()
		if err != nil {
			return err
		}
		return checkSocketSlots(name, owner, vpn.Control{})
	}
	// Probe the daemon through normal journaled creation, even without
	// transport settings. Recovery must find it after a crash or a rename.
	if err := m.createDown(name, driver.kind, driver); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, m.Stop(name)) }()
	settings := a.next.Device.Amnezia
	if settings == nil {
		return nil
	}
	device, err := vpn.OpenDevice(a.ctx, m, name)
	if err != nil {
		return err
	}
	defer device.Release()
	return device.ProbeAmnezia(*settings)
}

// A running device exposes the backend capabilities for a save or restart.
func (m *Manager) checkAmnezia(ctx context.Context, name string, s *vpn.AmneziaSettings) error {
	if s == nil {
		return nil
	}
	d, err := vpn.OpenDevice(ctx, m, name)
	if err != nil {
		return err
	}
	defer d.Release()
	return d.CheckSavedAmnezia(*s)
}

func (x *startup) create() error {
	if err := x.m.createDown(x.name, x.kind, x.next.driver); err != nil {
		return err
	}
	x.ctx, x.cancel = x.m.operationContext(x.m.lifetime(x.name))
	var err error
	x.journal, err = x.m.owner.OpenHookJournal(x.ctx)
	return err
}

func (x *startup) configure() error {
	if err := x.checkGrants(); err != nil {
		return err
	}
	ctx, cancel := grantContext(x.ctx, x.next.grantDeadline())
	defer cancel()
	restart, err := vpn.ApplySaved(ctx, x.m, x.name, *x.next.Device, x.next.peers, nil, nil)
	if err != nil {
		return x.bindError(err)
	}
	if restart {
		return errors.New("PreUp set AmneziaWG parameters that require a fresh interface to reset")
	}
	return nil
}

func (x *startup) raise() error {
	err := x.m.raise(x.name)
	x.finishBroadcast()
	x.finishBroadcast = nil
	return x.bindError(err)
}
