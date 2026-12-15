package network

import (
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
	return link.ensureAddresses(name, addresses)
}

func (link *linkBatch) ensureAddresses(name string, addresses []netip.Prefix) error {
	for _, prefix := range addresses {
		if err := link.verify(); err != nil {
			return err
		}
		if err := ensureAddress(link.index, prefix); err != nil {
			return fmt.Errorf("add address %s to %s: %w", prefix, name, err)
		}
	}
	return link.verify()
}
