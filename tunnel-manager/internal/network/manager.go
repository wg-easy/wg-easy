// Package network manages kernel tunnel links in the manager's network namespace.
package network

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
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
	AddressPlan   string `json:"addressPlan,omitempty"`
	PendingRoutes error  `json:"-"`
	group         uint32
	altNames      []string
	inheritedTUN  bool
}

// The volume lease covers the link index and the routes installed on it.
type managedLink struct {
	device           *peerDevice // Created generation, retained through failed teardown.
	noLowerBroadcast bool
	inheritedTUN     bool // Verified before tracking a previous worker’s userspace link.
	hookRoutes       hookRouteChanges
	routePlan        *routePlan
	watchSites       bool // An installed or deferred main-table site can capture a roaming peer.
	index            int
	group            uint32
	routes           routeState
	learned          map[wgtypes.Key]netip.AddrPort // Still available to live saves while a passive peer is silent.
	savedLearned     map[wgtypes.Key]netip.AddrPort // Most recently persisted hints for the next generation.
	hintsUncertain   bool                           // Recovery or an unacknowledged write may have replaced the snapshot.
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

// A userspace executable identifies the daemon whose capabilities were checked.
// Kernel replacements carry only the protocol kind.
type restartDriver struct {
	kind       string
	executable os.FileInfo
}

// Failed teardown can leave a daemon or hook record to recover after Close.
type tunnelRuntime struct {
	// Keep the publication fingerprints with this exact managed generation across
	// failed SQLite transactions and lost replies, including a new session.
	unpublished      *activationSnapshot
	pendingExport    string            // Private until SQLite commits the address plan.
	consuming        *state.HookRecord // Expected journal after an unacknowledged proof removal.
	pendingRoutes    bool              // Startup published this generation with unfinished route work.
	preDownCompleted bool              // A rejected replacement kept the link after running PreDown.
	daemon           *supervisor.Process
	record           *state.HookRecord
	retired          removalTargets // Pending withdrawals to enforce before down hooks.
	// Keep the serving filter's identity until stopLink removes this generation.
	stoppingFilter *state.HookRecord
}

// A generation owns its link, serving settings and teardown checkpoints.
// The slot outlives link removal until PostDown and journal cleanup finish.
// Only the lifecycle goroutine accesses it. Readers use peerDevices.
type generation struct {
	link         managedLink
	runtime      tunnelRuntime
	base         configuredTunnel
	cleanup      *state.HookRecord
	renameTarget string // Close can resume a rename before or after link deletion.
	checkpoint   *hookCheckpoint
	replacement  replacement
	// A restoration outlives rejected proposals and temporary driver probes.
	restore *restoration
}

func (g *generation) tracked() bool {
	return g.link.index != 0 || g.link.group != 0 || g.link.device != nil
}

func (m *Manager) generation(name string) *generation {
	g := m.generations[name]
	if g == nil {
		g = &generation{}
		m.generations[name] = g
	}
	return g
}

type Manager struct {
	writeMTU       func(*Status, int) error
	grantCommit    sync.Mutex // Orders session cancellation with the final journal rename.
	sessionContext context.Context
	cleanupContext context.Context
	closeDeadline  time.Time
	closeFailure   error
	peerDevices    sync.Map // interface name -> *peerDevice, published for concurrent readers
	owner          state.Owner
	generations    map[string]*generation
	controllers    map[string]*controller
	pending        *continuation // Only the serialized lifecycle worker may suspend or resume an attempt.
	crashes        chan error
}

func NewManager(configDir string) *Manager {
	m := &Manager{
		sessionContext: context.Background(),
		cleanupContext: context.Background(),
		owner:          state.Owner{Dir: configDir},
		generations:    make(map[string]*generation),
		controllers:    make(map[string]*controller),
		crashes:        make(chan error, 1),
	}
	m.writeMTU = m.setMTU
	return m
}

const shutdownBudget = 8 * time.Second

// OpenSession lets the dispatcher cancel work on EOF or a daemon exit.
// The lifecycle worker calls end once all requests have stopped.
func (m *Manager) OpenSession() (ctx context.Context, disconnect context.CancelFunc, end func()) {
	ctx, cancel := context.WithCancel(context.Background())
	finish := m.beginSession(ctx)
	disconnect = func() {
		m.grantCommit.Lock()
		defer m.grantCommit.Unlock()
		cancel()
	}
	return ctx, disconnect, func() {
		finish()
		disconnect()
	}
}

// beginSession cancels lifecycle operations on disconnect. Final reads,
// short cleanup grace and Close all spend the same shutdown budget.
func (m *Manager) beginSession(ctx context.Context) func() {
	// A reused manager retains its journal checkpoints, but a new caller
	// must prepare its own proposal from a fresh SQLite snapshot.
	discardProposals := func() {
		m.pending = nil
		for _, g := range m.generations {
			g.replacement.clear()
		}
	}
	discardProposals()
	// Record disconnect while the lifecycle worker may still be busy.
	// A new session starts with a fresh budget, even on a reused manager.
	m.closeDeadline, m.closeFailure = time.Time{}, nil
	disconnected := make(chan time.Time, 1)
	stop := context.AfterFunc(ctx, func() { disconnected <- time.Now() })
	parent, previousCleanup := m.sessionContext, m.cleanupContext
	cleanup, cancel := shutdown.WithGrace(ctx, context.WithoutCancel(ctx), shutdown.CleanupGrace)
	m.sessionContext, m.cleanupContext = ctx, cleanup
	return func() {
		if !stop() {
			m.closeDeadline = (<-disconnected).Add(shutdownBudget)
			if deadline, ok := ctx.Deadline(); ok && deadline.Before(m.closeDeadline) {
				m.closeDeadline = deadline
			}
		}
		cancel()
		discardProposals()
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
	return m.status(m.sessionContext, name, nil)
}

// Teardown also inspects names accepted by older versions.
func (m *Manager) status(ctx context.Context, name string, record *state.HookRecord) (*Status, error) {
	current, err := lookupContext(ctx, 0, name)
	if err != nil || current == nil {
		return nil, err
	}
	g := m.generation(name)
	active, tracked := g.link, g.tracked()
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
		daemon := g.runtime.daemon
		if daemon != nil {
			if record != nil {
				if err := daemon.CheckControl(); err != nil {
					return nil, errors.Join(ErrForeignLink, err)
				}
			}
			current.Kind = daemon.Kind
		} else {
			kind, err := vpn.UserspaceKind(ctx, name)
			if err != nil {
				return nil, err
			}
			if kind != "" {
				current.Kind = kind
				current.inheritedTUN = true
			}
		}
	}
	current.Owned = vpn.ValidKind(current.Kind)
	return current, nil
}

func (m *Manager) activeLink(name string) (*Status, error) {
	return m.activeLinkContext(m.sessionContext, name)
}

func (m *Manager) activeLinkContext(ctx context.Context, name string) (*Status, error) {
	if !validName(name) {
		return nil, errInvalidName
	}
	link, err := m.status(ctx, name, nil)
	if err != nil {
		return nil, err
	}
	if link == nil || !link.Owned || m.generation(name).link.index == 0 || !m.owner.Held() {
		return nil, fmt.Errorf("interface %s is not running under this manager", name)
	}
	return link, nil
}

// Address and route requests select a numeric interface index. Keep checking
// the same generation across a batch, including any rollback after a failure.
type linkBatch struct {
	ctx     context.Context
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
	batch := &linkBatch{ctx: m.sessionContext, index: device.link.Index, inspect: func() (*Status, error) { return device.currentLink(m.sessionContext) }}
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
	device := peerDevice{link: *link, daemon: m.generation(name).runtime.daemon}
	return device.control(), nil
}

type peerDevice struct {
	link      Status
	daemon    *supervisor.Process
	ready     atomic.Bool
	published atomic.Bool // Public health also requires a terminal serving decision.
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
	link := &m.generation(name).link
	if link.routes == nil {
		link.routes = make(routeState)
	}
	link.index, link.group, link.inheritedTUN = current.Index, current.group, current.inheritedTUN
}

func (m *Manager) checkNewLink(name, kind string) error {
	if !validName(name) {
		return errInvalidName
	}
	if !vpn.ValidKind(kind) {
		return errors.New("unsupported tunnel kind")
	}
	if m.generation(name).tracked() {
		return fmt.Errorf("stop interface %s before starting another generation", name)
	}
	current, err := lookupContext(m.sessionContext, 0, name)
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
	journal, err := m.owner.OpenHookJournal(m.sessionContext)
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
	group := newLinkGroup()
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
	g := &generation{runtime: tunnelRuntime{daemon: process}}
	if old := m.generation(name); old.restore != nil {
		g.restore, g.base = old.restore, old.base
	}
	m.generations[name] = g
	device := &peerDevice{link: Status{Name: name, Kind: kind}, daemon: process}
	g.link = managedLink{group: group, device: device}
	current, err := m.status(m.sessionContext, name, nil)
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
	inspect := func(ctx context.Context) (*Status, error) {
		if record != nil {
			link, same, err := m.linkForTeardown(ctx, record)
			if err == nil && !same {
				return nil, fmt.Errorf("%s: %w", name, ErrForeignLink)
			}
			return link, err
		}
		link, err := m.status(ctx, name, nil)
		if err == nil && link != nil && !link.Owned {
			return nil, fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
		return link, err
	}
	tunnel := &m.generation(name).runtime
	if tunnel.daemon != nil {
		// PreDown can change the generation. Closing the daemon's TUN
		// descriptor removes the link before the netlink deletion check.
		if _, err := inspect(m.cleanupContext); err != nil {
			return err
		}
	}
	m.peerDevices.Delete(name)
	if tunnel.daemon != nil {
		if err := tunnel.daemon.Stop(m.cleanupContext); err != nil {
			return err
		}
		tunnel.daemon = nil
	}
	if err := removeCheckedLink(m.cleanupContext, name, inspect); err != nil {
		return err
	}
	if err := recoverSockets(name, socketID(owner, name)); err != nil {
		return err
	}
	g := m.generation(name)
	g.link, g.runtime = managedLink{}, tunnelRuntime{}
	return nil
}

// Close finishes pending teardown, stops active links and releases the volume lease.
func (m *Manager) Close() error {
	defer m.peerDevices.Clear()

	if !m.owner.Held() {
		return nil
	}
	parent, previousCleanup := m.sessionContext, m.cleanupContext
	deadline := m.closeDeadline
	m.closeDeadline = time.Time{}
	if deadline.IsZero() {
		deadline = time.Now().Add(shutdownBudget)
	}
	ctx, cancel := context.WithDeadline(parent, deadline)
	defer cancel()
	// Close can also run before the session ends. Preserve its remaining
	// disconnect grace for containment, even if a hook can no longer start.
	cleanup, cancelCleanup := context.WithDeadline(previousCleanup, deadline)
	defer cancelCleanup()
	m.sessionContext, m.cleanupContext = ctx, cleanup
	defer func() { m.sessionContext, m.cleanupContext = parent, previousCleanup }()
	err := m.closeFailure
	m.closeFailure = nil
	for name, g := range m.generations {
		if g.cleanup == nil {
			continue
		}
		err = errors.Join(err, m.stop(name, resumeRecordedTeardown))
	}
	for name, g := range m.generations {
		if !g.tracked() {
			continue
		}
		link := g.link
		err = errors.Join(err, m.saveShutdownHints(name, link), m.teardown(name, shutdownTeardown, name, nil))
	}
	clear(m.generations)
	clear(m.controllers)
	_, probeErr := m.recoverReplyProbe(cleanup)
	return errors.Join(err, probeErr, m.owner.Close())
}
