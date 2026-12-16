package network

import (
	"fmt"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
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

// Userspace binds at configure. The kernel binds when the link is raised.
func listener(backend driverSelection) prerequisite {
	return prerequisite{
		backend: backend,
		handoff: preUpHook,
		check:   (*admission).probeListener,
		deferred: func(a *admission) error {
			// PreUp can arrange a cold handoff or reclaim the old port.
			// A distinct warm port must be available across all down hooks.
			if a.phase == coldStart || int(a.next.Device.ListenPort) == a.previousPort {
				return nil
			}
			return a.probeListener()
		},
		verify: func(x *startup) error {
			device, err := x.m.readDeviceStats(x.ctx, x.name)
			if err != nil {
				return err
			}
			return verifyListener(x, device)
		},
		afterPostUp: verifyListener,
	}
}

func (a *admission) probeListener() error {
	port := a.next.Device.ListenPort
	unchanged := int(port) == a.previousPort
	if unchanged && a.old != nil {
		return nil // The serving generation still owns this port.
	}
	if err := CheckListenPort(a.name, port); err != nil {
		// A released original port is needed for restoration as well.
		return prerequisiteFailure{cause: err, shared: unchanged}
	}
	return nil
}

func verifyListener(x *startup, device *vpn.DeviceStats) error {
	if port := x.next.Device.ListenPort; device.ListenPort != int(port) {
		return fmt.Errorf("expected UDP listen port %d for %s, observed %d", port, x.name, device.ListenPort)
	}
	return nil
}

// A down hook or PreUp can free the gateway's priorities, routes or
// firewall extensions. The socket mark still feeds route and MTU prediction.
// Installation verifies individual rules. PostUp can replace them afterwards.
func gatewayResource() prerequisite {
	return prerequisite{
		handoff: throughPreUp,
		check: func(a *admission) error {
			return proposalBlocker(a.probeGateway(true))
		},
		deferred: func(a *admission) error {
			return proposalBlocker(a.probeGateway(false))
		},
		afterPostUp: func(x *startup, device *vpn.DeviceStats) error {
			if gateway := x.record.Gateway; gateway != nil {
				return gateway.Verify(x.ctx, x.name, uint32(device.FirewallMark))
			}
			return nil
		},
	}
}

func (a *admission) probeGateway(due bool) error {
	s, r, routes := a.next, a.old, a.routes
	var old *policy.Gateway
	if r != nil {
		old = r.Gateway
		if base := a.m.generation(r.Name).base; base.preUpMark != 0 && r.Env.MTU == s.MTU && r.Env.Table == s.RoutingTable &&
			r.Env.DisableIPv6 == s.DisableIPv6 && base.preUpFile == s.preUpFile() {
			a.mark = base.preUpMark
		}
	}
	next := routes.defaults.automatic()
	if next == (policy.Families{}) {
		if (a.checkOnly || due) && !routes.table.automatic {
			return routes.checkNumericDefaults(a.departingIndex())
		}
		return nil
	}
	if !a.checkOnly && !due {
		if a.phase != beforeDown {
			return nil
		}
		// With no families, Prepare predicts only the mark. A standalone
		// save check still needs the actual priorities and source mark.
		next = policy.Families{}
	}
	gateway, _, err := next.Prepare(a.mark, s.DisableIPv6, old, a.departingIndex())
	if err != nil {
		return err
	}
	a.mark = gateway.Mark
	if !due {
		return nil
	}
	if err := firewall.CheckGatewayTables(a.ctx, next.IPv4, next.IPv6); err != nil {
		return err
	}
	return gateway.CheckFirewall(a.ctx, a.name, s.Device.ListenPort, s.addresses)
}
