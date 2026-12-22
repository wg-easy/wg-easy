package network

import (
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// A down hook or PreUp can free the gateway's priorities, routes or
// firewall extensions. The socket mark still feeds route and MTU prediction.
// PostUp can change the verified rules and table.
func gatewayResource() prerequisite {
	probe := func(a *admission, due bool) error {
		if err := a.probeGateway(due); err != nil {
			return prerequisiteFailure{cause: err, rejection: rejectRouting}
		}
		return nil
	}
	return prerequisite{
		handoff:  throughPreUp,
		check:    func(a *admission) error { return probe(a, true) },
		deferred: func(a *admission) error { return probe(a, false) },
	}
}

func (x *startup) verifyGateway(device *vpn.DeviceStats) error {
	if gateway := x.record.Gateway; gateway != nil {
		return gateway.Verify(x.ctx, x.name, x.record.Index, uint32(device.FirewallMark))
	}
	return nil
}

func (a *admission) probeGateway(due bool) error {
	s, r, routes := a.next, a.old, a.routes
	var old *policy.Gateway
	if r != nil {
		old = r.Gateway
		if base := a.m.generation(r.Name).base; base.preUpMark != 0 && s.samePreUp(base, r) {
			a.mark = base.preUpMark
		}
	}
	next := routes.defaults.automatic()
	if next == (policy.Families{}) {
		if due && !routes.table.automatic {
			return routes.checkNumericDefaults(a.ctx, a.departingIndex())
		}
		return nil
	}
	if !due {
		if a.phase != beforeDown {
			return nil
		}
		// Predict the mark now. A remaining hook can free the priorities.
		next = policy.Families{}
	}
	gateway, _, err := next.Prepare(a.ctx, a.mark, s.DisableIPv6, old, a.departingIndex())
	if err != nil {
		return err
	}
	a.mark = gateway.Mark
	if !due {
		return nil
	}
	return gateway.CheckFirewall(a.ctx, a.name, s.Device.ListenPort, s.addresses)
}

// Install the default routes before activating their lookup rules. The socket
// mark is read after PreUp and device configuration on the verified link.
func (x *startup) startRoutes(routes *routePlan) (pending, err error) {
	m, r := x.m, x.record
	automatic := routes.defaults.automatic()
	if automatic == (policy.Families{}) {
		return m.syncRoutePlan(r.Name, routes, nil)
	}
	device, err := vpn.OpenDevice(m.sessionContext, m, r.Name)
	if err != nil {
		return nil, err
	}
	defer device.Release()
	gateway, rules, err := automatic.Prepare(x.ctx, uint32(device.FirewallMark), r.Env.DisableIPv6, nil, 0)
	if err != nil {
		return nil, err
	}
	if err := device.SetMark(gateway.Mark); err != nil {
		return nil, err
	}
	pending, err = m.syncRoutePlan(r.Name, routes, gateway)
	if err != nil {
		return pending, err
	}
	r.Gateway = gateway
	return pending, gateway.Install(x.ctx, r.Name, r.Index, uint16(device.ListenPort), rules, x.deferred, func() error { return x.journal.Save(r, r.Phase) })
}

func (a *admission) gatewayRemoval() error {
	if gateway := a.old.Gateway; gateway != nil {
		return proposalBlocker(gateway.CheckRemoval(a.ctx, a.old.Name))
	}
	return nil
}

// Keep the journal claim until every selector is confirmed absent.
func (x *teardown) removeGateway() error {
	r := x.record
	if r.Gateway == nil {
		return nil
	}
	save := func() error { return x.journal.Save(r, r.Phase) }
	if err := r.Gateway.Remove(x.m.cleanupContext, r.Name, save); err != nil {
		return err
	}
	r.Gateway = nil
	return save()
}
