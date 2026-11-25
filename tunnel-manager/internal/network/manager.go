// Package network manages kernel tunnel links in the manager's network namespace.
package network

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/supervisor"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

var (
	ErrForeignLink = errors.New("interface is not the expected VPN tunnel")
	ErrLinkExists  = errors.New("interface already exists")
	errInvalidName = errors.New("invalid interface name")
)

var interfaceName = regexp.MustCompile(`^[a-zA-Z0-9_=+.-]{1,15}$`)

type Status struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Index         int    `json:"index"`
	MTU           int    `json:"mtu"`
	Up            bool   `json:"up"`
	Owned         bool   `json:"owned"`
	PendingRoutes error  `json:"-"`
}

// The volume lease covers the link index and the routes installed on it.
type managedLink struct {
	index  int
	routes routeState
}

// Failed teardown can leave a daemon or hook record to recover after Close.
type tunnelRuntime struct {
	daemon *supervisor.Process
	record *state.HookRecord
}

type Manager struct {
	peerDevices sync.Map // interface name -> *peerDevice, published for concurrent readers
	owner       state.Owner
	active      map[string]managedLink
	tunnels     map[string]tunnelRuntime
	configured  map[string]configuredTunnel
	crashes     chan error
}

func NewManager(configDir string) *Manager {
	return &Manager{
		owner:      state.Owner{Dir: configDir},
		active:     make(map[string]managedLink),
		tunnels:    make(map[string]tunnelRuntime),
		configured: make(map[string]configuredTunnel),
		crashes:    make(chan error, 1),
	}
}

func (m *Manager) Crashes() <-chan error { return m.crashes }

func validName(name string) bool {
	return validStoredName(name) && !strings.HasSuffix(name, "+")
}

// Previous versions accepted a trailing '+'. Its literal link and journal can
// still be inspected and removed after the installation chooses a new name.
func validStoredName(name string) bool {
	return interfaceName.MatchString(name) && name != "." && name != ".."
}

// Keep the socket paths stable so recovery can clean up after an older daemon.
func socketID(owner, name string) string {
	hash := sha256.Sum256([]byte("wg-easy-go-" + owner + "-" + name))
	return fmt.Sprintf("wgt%x", hash[:6])
}

// Status recognizes VPN tunnels by their configured primary name and backend.
func (m *Manager) Status(name string) (*Status, error) {
	if !validName(name) {
		return nil, errInvalidName
	}
	return m.status(name)
}

// Teardown also inspects names accepted by older versions.
func (m *Manager) status(name string) (*Status, error) {
	current, err := lookup(name)
	if err != nil || current == nil {
		return nil, err
	}
	if current.Name != name {
		return current, nil
	}
	if current.Kind == "tuntap" {
		daemon := m.tunnels[name].daemon
		index := m.active[name].index
		if daemon != nil && (index == 0 || current.Index == index) {
			current.Kind = daemon.Kind
		} else {
			kind, err := vpn.UserspaceKind(name)
			if err != nil {
				return nil, err
			}
			if kind != "" {
				current.Kind = kind
			}
		}
	}
	current.Owned = vpn.ValidKind(current.Kind)
	return current, nil
}

func (m *Manager) activeLink(name string) (*Status, error) {
	link, err := m.Status(name)
	if err != nil {
		return nil, err
	}
	if link == nil || !link.Owned || m.active[name].index != link.Index || !m.owner.Held() {
		return nil, fmt.Errorf("interface %s is not running under this manager", name)
	}
	return link, nil
}

// WireGuardControl returns the kernel interface name or the supervised UAPI socket.
func (m *Manager) WireGuardControl(name string) (vpn.Control, error) {
	link, err := m.activeLink(name)
	if err != nil {
		return vpn.Control{}, err
	}
	return (peerDevice{*link, m.tunnels[name].daemon}).control(), nil
}

type peerDevice struct {
	link   Status
	daemon *supervisor.Process
}

func (d peerDevice) control() vpn.Control {
	if d.daemon != nil {
		return vpn.Control{Name: d.daemon.ControlName, Kind: d.link.Kind, Userspace: true, PacketSyntax: d.daemon.PacketSyntax}
	}
	return vpn.Control{Name: d.link.Name, Kind: d.link.Kind}
}

func validateExplicitMTU(mtu int) error {
	if mtu < 1024 || mtu > 9000 {
		return errors.New("MTU must be between 1024 and 9000")
	}
	return nil
}

// SetMTU applies an explicit MTU to a link started by this manager.
func (m *Manager) SetMTU(name string, mtu int) error {
	if err := validateExplicitMTU(mtu); err != nil {
		return err
	}
	return m.setLinkMTU(name, mtu)
}

func (m *Manager) setLinkMTU(name string, mtu int) error {
	link, err := m.activeLink(name)
	if err != nil {
		return err
	}
	if link.MTU == mtu {
		return nil
	}
	return setMTU(link.Index, mtu)
}

func (m *Manager) raise(name string) error {
	link, err := m.activeLink(name)
	if err != nil {
		return err
	}
	return bringUp(link.Index)
}

// Recovery may find the same link after a failed stop. Keep its known routes.
func (m *Manager) trackLink(name string, index int) {
	link := m.active[name]
	if link.routes == nil {
		link.routes = make(routeState)
	}
	link.index = index
	m.active[name] = link
}

func (m *Manager) createDown(name, kind string) error {
	if !validName(name) {
		return errInvalidName
	}
	if !vpn.ValidKind(kind) {
		return errors.New("unsupported tunnel kind")
	}
	if _, ok := m.active[name]; ok {
		return fmt.Errorf("stop interface %s before starting another generation", name)
	}
	current, err := lookup(name)
	if err != nil {
		return err
	}
	if current != nil {
		return fmt.Errorf("%s: %w", name, ErrLinkExists)
	}
	owner, err := m.owner.Claim()
	if err != nil {
		return err
	}
	journal, err := m.owner.OpenHookJournal()
	if err != nil {
		return err
	}
	record, err := journal.Read(name)
	journal.Release()
	if err != nil {
		return err
	}
	if record != nil {
		return fmt.Errorf("recover interface %s before starting it", name)
	}
	control := socketID(owner, name)
	if err := recoverSockets(name, control); err != nil {
		return err
	}
	process, err := create(name, kind, control, m.crashes)
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	m.tunnels[name] = tunnelRuntime{daemon: process}
	m.active[name] = managedLink{}
	current, err = m.status(name)
	if err == nil && (current == nil || !current.Owned || current.Kind != kind) {
		err = fmt.Errorf("interface %s changed during startup", name)
	}
	if err != nil {
		return errors.Join(err, m.stopLink(name, owner))
	}
	m.trackLink(name, current.Index)
	m.peerDevices.Store(name, &peerDevice{*current, process})
	return nil
}

func (m *Manager) stopLink(name, owner string) error {
	m.peerDevices.Delete(name)
	if tunnel := m.tunnels[name]; tunnel.daemon != nil {
		if err := tunnel.daemon.Stop(); err != nil {
			return err
		}
		tunnel.daemon = nil
		m.tunnels[name] = tunnel
	}
	current, err := m.status(name)
	if err != nil {
		return err
	}
	if current != nil {
		index := m.active[name].index
		if !current.Owned || (index != 0 && current.Index != index) {
			return fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
		if err := remove(current.Index); err != nil {
			return err
		}
	}
	if err := recoverSockets(name, socketID(owner, name)); err != nil {
		return err
	}
	delete(m.active, name)
	delete(m.tunnels, name)
	return nil
}

// Close tears down the links started through this manager and releases its lease.
func (m *Manager) Close() error {
	defer m.peerDevices.Clear()
	clear(m.configured)
	if !m.owner.Held() {
		return nil
	}
	var err error
	for name := range m.active {
		err = errors.Join(err, m.Stop(name))
	}
	clear(m.active)
	return errors.Join(err, m.owner.Close())
}
