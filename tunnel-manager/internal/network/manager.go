// Package network manages kernel tunnel links in the manager's network namespace.
package network

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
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
	group         uint32
	altNames      []string
}

// The volume lease covers the link index and the routes installed on it.
type managedLink struct {
	device           *peerDevice // Created generation, retained through failed teardown.
	noLowerBroadcast bool
	hookRoutes       hookRouteChanges
	routePlan        *routePlan
	watchSites       bool // An installed or deferred main-table site can capture a roaming peer.
	index            int
	group            uint32
	routes           routeState
	learned          map[wgtypes.Key]netip.AddrPort // Still available to live saves while a passive peer is silent.
	savedLearned     map[wgtypes.Key]netip.AddrPort // Most recently persisted hints for the next generation.
}

// A down hook may withdraw the main-table routes its generation's up hooks
// installed. A separate metric for the same prefix can still protect a peer.
type routePriority struct {
	prefix netip.Prefix
	metric uint32
}

type hookRouteChanges struct {
	changed map[routePriority]bool
	unknown bool
}

type preparedRestart struct {
	running, next tunnelConfig
	learned       map[wgtypes.Key]netip.AddrPort
}

// A userspace executable identifies the daemon whose capabilities were checked.
// Kernel replacements carry only the protocol kind.
type restartDriver struct {
	name       string
	kind       string
	executable os.FileInfo
}

type checkedStart struct {
	driver    *restartDriver
	endpoints map[string]vpn.CheckedEndpoint
}

// Failed teardown can leave a daemon or hook record to recover after Close.
type tunnelRuntime struct {
	preDownCompleted bool             // A rejected replacement kept the link after running PreDown.
	prepared         *preparedRestart // Explicit restart snapshot, with DNS already resolved.
	daemon           *supervisor.Process
	record           *state.HookRecord
	// Keep the serving filter's identity until stopLink removes this generation.
	stoppingFilter *state.HookRecord
}

type Manager struct {
	writeMTU       func(*Status, int) error
	sessionContext context.Context
	cleanupContext context.Context
	peerDevices    sync.Map // interface name -> *peerDevice, published for concurrent readers
	owner          state.Owner
	active         map[string]managedLink
	tunnels        map[string]tunnelRuntime
	checkedStart   checkedStart // Carries preflight results to the next start RPC.
	// Link removal can finish before the generation's firewall, PostDown and journal.
	pendingCleanup map[string]*state.HookRecord
	hookOutcomes   map[string]hookCheckpoint
	configured     map[string]configuredTunnel
	crashes        chan error
}

func NewManager(configDir string) *Manager {
	m := &Manager{
		sessionContext: context.Background(),
		cleanupContext: context.Background(),
		owner:          state.Owner{Dir: configDir},
		active:         make(map[string]managedLink),
		tunnels:        make(map[string]tunnelRuntime),
		pendingCleanup: make(map[string]*state.HookRecord),
		hookOutcomes:   make(map[string]hookCheckpoint),
		configured:     make(map[string]configuredTunnel),
		crashes:        make(chan error, 1),
	}
	m.writeMTU = m.setMTU
	return m
}

// BeginSession cancels lifecycle operations on disconnect. Allow short, shared
// grace for journaled recovery, firewall containment and temporary probe cleanup
// before Close gets its own eight seconds for the down hooks.
func (m *Manager) BeginSession(ctx context.Context) func() {
	parent, previousCleanup := m.sessionContext, m.cleanupContext
	cleanup, cancel := shutdown.WithGrace(ctx, context.WithoutCancel(ctx), shutdown.CleanupGrace)
	m.sessionContext, m.cleanupContext = ctx, cleanup
	return func() {
		cancel()
		m.sessionContext, m.cleanupContext = parent, previousCleanup
	}
}

func (m *Manager) operationContext(lifetime context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(m.sessionContext)
	stop := context.AfterFunc(lifetime, cancel)
	if lifetime.Err() != nil {
		cancel()
	}
	return ctx, func() {
		stop()
		cancel()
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

// Status checks the generation of a tracked link. Netlink can also identify
// an untracked kernel VPN backend on the configured primary name.
func (m *Manager) Status(name string) (*Status, error) {
	if !validName(name) {
		return nil, errInvalidName
	}
	return m.status(name, nil)
}

// Teardown also inspects names accepted by older versions.
func (m *Manager) status(name string, record *state.HookRecord) (*Status, error) {
	current, err := lookup(name)
	if err != nil || current == nil {
		return nil, err
	}
	active, tracked := m.active[name]
	if current.Name != name || (tracked && (active.group != current.group || (active.index != 0 && active.index != current.Index))) {
		return current, nil
	}
	if active.device != nil && current.Kind != active.device.linkType() {
		return current, nil
	}
	if current.Kind == "tuntap" {
		// Network namespaces can share the public UAPI socket directory. The
		// daemon's reply identifies a backend only after we recognize the
		// local TUN through its tracked generation or same-namespace journal.
		if active.group == 0 && (record == nil || !current.hasRecordMarker(record)) {
			return current, nil
		}
		daemon := m.tunnels[name].daemon
		if daemon != nil {
			current.Kind = daemon.Kind
		} else {
			ctx := m.sessionContext
			if record != nil {
				ctx = m.cleanupContext
			}
			kind, err := vpn.UserspaceKind(ctx, name)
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
	if link == nil || !link.Owned || m.active[name].index == 0 || !m.owner.Held() {
		return nil, fmt.Errorf("interface %s is not running under this manager", name)
	}
	return link, nil
}

// Address and route requests select a numeric interface index. Keep checking
// the same generation across a batch, including any rollback after a failure.
type linkBatch struct {
	index   int
	inspect func() (*Status, error)
	err     error
}

func (m *Manager) linkBatch(name string) (*linkBatch, error) {
	if !validName(name) {
		return nil, errInvalidName
	}
	generation, ok := m.peerDevices.Load(name)
	if !ok || !m.owner.Held() {
		return nil, fmt.Errorf("interface %s is not running under this manager", name)
	}
	device := generation.(*peerDevice)
	batch := &linkBatch{index: device.link.Index, inspect: device.currentLink}
	return batch, batch.verify()
}

func (b *linkBatch) verify() error {
	if b.err == nil {
		_, b.err = b.inspect()
	}
	return b.err
}

// WireGuardControl returns the kernel interface name or the supervised UAPI socket.
func (m *Manager) WireGuardControl(name string) (vpn.Control, error) {
	link, err := m.activeLink(name)
	if err != nil {
		return vpn.Control{}, err
	}
	device := peerDevice{link: *link, daemon: m.tunnels[name].daemon}
	return device.control(), nil
}

type peerDevice struct {
	link   Status
	daemon *supervisor.Process
	ready  atomic.Bool
}

func (d *peerDevice) control() vpn.Control {
	if d.daemon != nil {
		return d.daemon.Control()
	}
	return vpn.Control{Name: d.link.Name, Index: d.link.Index, Group: d.link.group, Kind: d.link.Kind}
}

// SetMTU applies the selected MTU to the owned link.
func (m *Manager) SetMTU(name string, mtu int) error {
	link, err := m.activeLink(name)
	if err != nil {
		return err
	}
	if link.MTU == mtu {
		return nil
	}
	return m.writeMTU(link, mtu)
}

func (m *Manager) raise(name string) error {
	link, err := m.activeLink(name)
	if err != nil {
		return err
	}
	return m.bringUp(link)
}

// Recovery may find the same link after a failed stop. Keep its known routes.
func (m *Manager) trackLink(name string, current *Status) {
	link := m.active[name]
	if link.routes == nil {
		link.routes = make(routeState)
	}
	link.index, link.group = current.Index, current.group
	m.active[name] = link
}

func (m *Manager) checkNewLink(name, kind string) error {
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
	return nil
}

func (m *Manager) createDown(name, kind string, driver *restartDriver) error {
	if err := m.checkNewLink(name, kind); err != nil {
		return err
	}
	owner, err := m.owner.Claim()
	if err != nil {
		return err
	}
	journal, err := m.owner.OpenHookJournal()
	if err != nil {
		return err
	}
	defer journal.Release()
	legacy, err := journal.LegacyHookPending()
	if err != nil || legacy {
		if err != nil {
			return err
		}
		return legacyHookHold
	}
	record, err := journal.Read(name)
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
	// Linux sets the group during kernel link creation. A fresh group also
	// distinguishes a replacement when its VPN kind, name and index match.
	group := max(1, rand.Uint32())
	namespace, err := networkNamespace()
	if err != nil {
		return err
	}
	intent := &state.HookRecord{Name: name, Namespace: namespace, LinkGroup: group}
	intent.Env.Amnezia = kind == vpn.AmneziaWG
	if err := journal.Save(intent, state.HookCreating); err != nil {
		return err
	}
	process, err := create(m.sessionContext, name, kind, control, group, driver, m.crashes)
	if err != nil {
		return errors.Join(fmt.Errorf("create %s: %w", name, err), m.Stop(name))
	}
	m.tunnels[name] = tunnelRuntime{daemon: process}
	delete(m.pendingCleanup, name)
	device := &peerDevice{link: Status{Name: name, Kind: kind}, daemon: process}
	m.active[name] = managedLink{group: group, device: device}
	current, err := m.status(name, nil)
	if err == nil && (current == nil || !current.Owned || current.Kind != kind) {
		err = fmt.Errorf("interface %s changed during startup", name)
	}
	if err != nil {
		return errors.Join(err, m.Stop(name))
	}
	m.trackLink(name, current)
	device.link = *current
	m.peerDevices.Store(name, device)
	return nil
}

func (link *Status) hasRecordMarker(record *state.HookRecord) bool {
	if record.LinkGroup != 0 {
		return link.group == record.LinkGroup
	}
	// Older managers put the volume's ownership tag in an alternate name.
	return slices.Contains(link.altNames, "wg-easy-go-"+record.Owner+"-"+record.Name)
}

func (m *Manager) stopLink(name, owner string, record *state.HookRecord) error {
	m.peerDevices.Delete(name)
	if tunnel := m.tunnels[name]; tunnel.daemon != nil {
		if err := tunnel.daemon.Stop(m.cleanupContext); err != nil {
			return err
		}
		tunnel.daemon = nil
		m.tunnels[name] = tunnel
	}
	if err := removeCheckedLink(name, func() (*Status, error) {
		if record != nil {
			link, _, err := m.linkForTeardown(record)
			return link, err
		}
		link, err := m.status(name, nil)
		if err == nil && link != nil && !link.Owned {
			return nil, fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
		return link, err
	}); err != nil {
		return err
	}
	if err := recoverSockets(name, socketID(owner, name)); err != nil {
		return err
	}
	delete(m.active, name)
	delete(m.tunnels, name)
	return nil
}

// Close finishes pending teardown, stops active links and releases the volume lease.
func (m *Manager) Close() error {
	defer m.peerDevices.Clear()
	clear(m.configured)
	if !m.owner.Held() {
		return nil
	}
	parent, previousCleanup := m.sessionContext, m.cleanupContext
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	m.sessionContext, m.cleanupContext = ctx, ctx
	defer func() { m.sessionContext, m.cleanupContext = parent, previousCleanup }()
	var err error
	for name := range m.pendingCleanup {
		err = errors.Join(err, m.stop(name, resumeRecordedTeardown))
	}
	for name, link := range m.active {
		err = errors.Join(err, m.saveShutdownHints(name, link), m.teardown(name, shutdownTeardown, name, true, nil))
	}
	clear(m.active)
	clear(m.pendingCleanup)
	return errors.Join(err, m.owner.Close())
}
