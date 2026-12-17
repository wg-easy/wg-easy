package network

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
)

var errMissingGateway = errors.New("missing gateway")

func checkIPv6(name string) error {
	disabled, err := readDisableIPv6(name)
	if err != nil {
		return err
	}
	if disabled != "0" {
		return fmt.Errorf("cannot assign IPv6 with net.ipv6.conf.%s.disable_ipv6=%s", name, disabled)
	}
	return nil
}

// EnsureAddresses adds any missing gateway addresses to an active tunnel.
// Addresses installed by hooks remain attached for the lifetime of the link.
func (m *Manager) EnsureAddresses(name string, addresses []netip.Prefix) error {
	if addresses == nil {
		return errors.New("addresses must be an array")
	}
	var ipv6 bool
	for _, address := range addresses {
		if !address.IsValid() || address.Addr().IsUnspecified() {
			return fmt.Errorf("invalid interface address %q", address)
		}
		ipv6 = ipv6 || address.Addr().Is6()
	}

	link, err := m.linkBatch(name)
	if err != nil {
		return err
	}
	// PreUp can override the namespace default on this link. Check the
	// effective setting before adding even the first gateway in the batch.
	if ipv6 {
		if err := checkIPv6(name); err != nil {
			return err
		}
	}
	return link.ensureAddresses(m.sessionContext, name, addresses)
}

func (link *linkBatch) ensureAddresses(ctx context.Context, name string, addresses []netip.Prefix) error {
	for _, prefix := range addresses {
		if err := link.verify(); err != nil {
			return err
		}
		if err := ensureAddress(ctx, link.index, prefix); err != nil {
			return fmt.Errorf("add address %s to %s: %w", prefix, name, err)
		}
	}
	return link.verify()
}

// A down hook may change the namespace default and PreUp may override
// it on the new interface. PostUp runs too late for gateway assignment.
func (a *admission) ipv6() error {
	if !a.next.DisableIPv6 {
		if err := checkIPv6("default"); err != nil {
			return prerequisiteFailure{cause: err, shared: true}
		}
	}
	return nil
}

// Only the new link, after PreUp, tells us which addresses Linux accepts.
// A learned peer may also defer a pool until PostUp supplies a host route.
func (x *startup) addresses() error {
	m, name, s := x.m, x.name, x.next
	addresses := s.addresses
	link := m.generation(name).link
	if len(link.learned) > 0 {
		device, err := m.routingStats(x.ctx, name)
		if err != nil {
			return err
		}
		addresses, x.deferred, err = s.initialAddresses(x.ctx, link.index, m.deviceEndpoints(name, device))
		if err != nil {
			return err
		}
	}
	// Linux may install the broadcast route only when the link comes up.
	// Keep observing across raise, closing on either operation's failure.
	x.finishBroadcast = m.observePoolBroadcast(name, addresses)
	return m.EnsureAddresses(name, addresses)
}

// A peer may have roamed during PreDown. Let PostUp establish an uplink
// exception before bringing up a conflicting pool.
func (s tunnelConfig) initialAddresses(ctx context.Context, index int, paths routeEndpoints) (addresses, deferred []netip.Prefix, err error) {
	// All pools may have to wait for PostUp. An empty address batch still
	// verifies the link before it is raised.
	addresses = make([]netip.Prefix, 0, len(s.addresses))
	for _, address := range s.addresses {
		err := checkPoolRoutes(ctx, index, []netip.Prefix{address}, paths, false, hookRouteChanges{})
		switch {
		case errors.Is(err, ErrRouteConflict):
			deferred = append(deferred, address)
		case err != nil:
			return nil, nil, err
		default:
			addresses = append(addresses, address)
		}
	}
	return addresses, deferred, nil
}
