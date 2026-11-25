package network

import (
	"errors"
	"fmt"
	"net/netip"
)

// EnsureAddresses adds any missing gateway addresses to an active tunnel.
// Addresses installed by hooks remain attached for the lifetime of the link.
func (m *Manager) EnsureAddresses(name string, addresses []netip.Prefix) error {
	if addresses == nil {
		return errors.New("addresses must be an array")
	}
	for _, address := range addresses {
		if !address.IsValid() || address.Addr().IsUnspecified() {
			return fmt.Errorf("invalid interface address %q", address)
		}
	}

	link, err := m.activeLink(name)
	if err != nil {
		return err
	}
	for _, prefix := range addresses {
		if err := ensureAddress(link.Index, prefix); err != nil {
			return fmt.Errorf("add address %s to %s: %w", prefix, name, err)
		}
	}
	return nil
}
