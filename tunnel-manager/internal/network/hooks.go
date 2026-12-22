package network

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/supervisor"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func (s tunnelConfig) hasRestartHooks(r *state.HookRecord) bool {
	return r.HasDownHooks() || s.Hooks.PreUp != "" || s.Hooks.PostUp != ""
}

func (s tunnelConfig) samePreUp(base configuredTunnel, r *state.HookRecord) bool {
	return r.Env.MTU == s.MTU && r.Env.Table == s.RoutingTable &&
		r.Env.DisableIPv6 == s.DisableIPv6 && base.preUpFile == s.preUpFile()
}

func (s tunnelConfig) checkHookCommands(r *state.HookRecord) error {
	for _, command := range []string{s.Hooks.PreUp, s.Hooks.PostUp, s.Hooks.PreDown, s.Hooks.PostDown} {
		if err := hooks.ValidateCommand(command); err != nil {
			return err
		}
	}
	if s.hasRestartHooks(r) {
		if _, err := exec.LookPath("bash"); err != nil {
			return fmt.Errorf("check hook interpreter: %w", err)
		}
	}
	return nil
}

func (a *admission) commands() error {
	return proposalBlocker(a.next.checkHookCommands(a.old))
}

func (m *Manager) runHook(lifetime context.Context, record *state.HookRecord, command, configDir string, journal *state.HookJournal) error {
	ctx := m.cleanupContext
	if record.Phase != state.HookPostDown {
		var cancel context.CancelFunc
		ctx, cancel = m.operationContext(lifetime)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(hooks.ErrNotStarted, err)
	}
	if record.HasDownHooks() && (record.Phase == state.HookPreUp || record.Phase == state.HookPostUp) {
		finish := m.watchHookRoutes(record.Name)
		defer finish()
	}
	return record.Env.Run(ctx, string(record.Phase), command, record.Name, configDir, journal.File)
}

var ErrRestartRejected = errors.New("replacement rejected")

var ErrHookHold = errors.New("VPN hook needs inspection")

var legacyHookHold = fmt.Errorf("the configuration volume has a hook failure marker. Check the hook's effects and explicitly restart the tunnel: %w", ErrHookHold)

type teardownMode int

const (
	automaticTeardown teardownMode = iota
	automaticOtherNameTeardown
	manualTeardown
	manualOtherNameTeardown
	resumeRecordedTeardown
	shutdownTeardown
)

// Retirement can resume through Close or an explicit restart. Keep each
// target until a proof arrives or the generation is gone.
func (g *generation) retire(keys removalTargets) {
	if g.runtime.retired == nil {
		g.runtime.retired = maps.Clone(keys)
		return
	}
	maps.Copy(g.runtime.retired, keys)
}

// recoverJournal also finds the previous generation when the saved interface name changed.
// Only an explicit admin restart may acknowledge an already recorded hook failure.
func (m *Manager) recoverJournal(r reconciliation, manual bool) (err error) {
	name := r.Name
	a := m.begin(r, recoverOperation, nil)
	if r.revoked != nil {
		// A prepared replacement predates this access change. In particular,
		// its restoration path could still include the retired key.
		m.generation(name).replacement.clear()
	}
	defer a.finish(&err)
	return m.recover(name, manual, nil)
}

// An interrupted PreDown can leave an inherited link serving without a
// runtime record. Retry containment against the journaled identity only.
// The supervisor hold still prevents teardown and proof of removal.
func (m *Manager) containInterruptedPreDown(cause error) error {
	if !errors.Is(cause, hooks.ErrUnconfirmedGroup) {
		return cause
	}
	records, err := m.owner.InterruptedPreDown()
	for _, record := range records {
		err = errors.Join(err, m.suspendGeneration(record.Name, record))
	}
	return errors.Join(cause, err)
}

func (m *Manager) recover(name string, manual bool, fresh *preparedRestart) (err error) {
	beforeTeardown := m.generation(name).replacement.resume() != nil
	defer func() {
		if beforeTeardown && err != nil {
			err = errors.Join(ErrRestartRejected, err)
		}
	}()
	if !validName(name) {
		return errInvalidName
	}
	if _, err := m.owner.Claim(); err != nil {
		return err
	}
	j, err := m.owner.OpenRecoveryJournal(m.sessionContext, manual)
	if err != nil {
		return m.containInterruptedPreDown(err)
	}
	defer j.Release()
	// A temporary capability probe is independent of the serving policy.
	// A locked table must not prevent peer withdrawal or hook recovery.
	if _, err := m.recoverReplyProbe(m.sessionContext); err != nil {
		slog.Warn("retry routed reply probe cleanup", "error", err)
	}
	marker, err := j.PendingRollback()
	if err != nil {
		return err
	}
	names, err := j.Names()
	if err != nil {
		return err
	}
	// A saved name change can leave the old grants on a different link.
	if retired := m.generation(name).runtime.retired; len(retired) != 0 {
		for _, old := range names {
			if old != name {
				m.generation(old).retire(retired)
			}
		}
	}
	if marker != nil && !manual {
		ownedMarker := false
		for _, old := range names {
			r, err := j.Read(old)
			if err != nil {
				return err
			}
			if r != nil {
				matches := marker.Matches(r)
				if r.Phase == state.HookHeld {
					// Release saves the hold before removing the private copy.
					// Retry only that cleanup, never acknowledge the hold.
					if matches {
						err = j.ClearDownConfig(r.Name)
						if err == nil {
							m.generation(r.Name).cleanup = nil
						}
					}
					return errors.Join(hookHold(r.Name, r.Failed), err)
				}
				ownedMarker = ownedMarker || matches
			}
		}
		if !ownedMarker {
			// A missing journal can leave both a rollback marker and a foreign
			// interface. The operator needs to address both before restarting.
			link, err := m.Status(name)
			if err != nil {
				return errors.Join(err, legacyHookHold)
			}
			if link != nil && !link.Owned {
				return errors.Join(fmt.Errorf("%s: %w", name, ErrForeignLink), legacyHookHold)
			}
			return legacyHookHold
		}
	}
	currentMode, otherMode := automaticTeardown, automaticOtherNameTeardown
	if manual {
		currentMode, otherMode = manualTeardown, manualOtherNameTeardown
	}
	// A resumed proposal can outlive a peer roam or a host policy change.
	// A proposal admitted in this same request already checked both.
	for _, old := range names {
		g := m.generation(old)
		if old != name {
			// A ticket can only prepare its own name. Re-admitting the
			// old proposal would consolidate and retire the destination
			// snapshot before the two sets of hints have been merged.
			g.replacement.clear()
			continue
		}
		proposal := g.replacement.resume()
		if g.runtime.record == nil || proposal == nil || proposal == fresh {
			continue
		}
		s := &proposal.next
		routes, err := s.routePlan()
		if err != nil {
			return err
		}
		candidate := proposal.startPlan
		candidate.routes = routes
		if err := m.admitReplacement(g.runtime.record, &candidate); err != nil {
			return m.rejectSettings(old, proposal.running, err)
		}
		proposal.startPlan = candidate
	}
	beforeTeardown = false
	var teardownErr error
	var prepared *preparedRestart
	for _, old := range names {
		mode := otherMode
		if old == name {
			mode = currentMode
		}
		proposal := m.generation(old).replacement.resume()
		if proposal != nil && old == name {
			prepared = proposal
		}
		err := m.teardown(old, mode, name, proposal)
		g := m.generation(old)
		// An interrupted fail-closed stop still needs its previous network
		// if a later explicit restart cannot finish the same teardown.
		if g.restore == nil && (err == nil || (g.runtime.record == nil && !errors.Is(err, ErrRestartRejected) && !g.base.rebuild)) {
			g.base = configuredTunnel{}
		}
		teardownErr = errors.Join(teardownErr, err)
	}
	if teardownErr != nil {
		return teardownErr
	}
	// Teardown may run hooks, clear a generation's marker or restore a
	// retired one. A manual restart acknowledges only the original hold.
	if len(names) != 0 {
		current, err := j.PendingRollback()
		if err != nil {
			return err
		}
		if current != nil && (!manual || !current.SameHold(marker)) {
			return legacyHookHold
		}
		marker = current
	}
	// Only recover an unmarked predecessor on the configured name after
	// every recorded generation has been recovered successfully.
	if !slices.Contains(names, name) {
		if err := m.teardown(name, currentMode, name, nil); err != nil {
			return err
		}
	}
	if marker != nil {
		if err := j.ClearLegacyHook(); err != nil {
			return err
		}
	}
	if prepared != nil {
		m.generation(name).replacement.stage(prepared)
	}
	return nil
}

// A kernel link or a daemon left by an interrupted shutdown can survive until
// the next manager acquires the volume. Read its endpoints before teardown.
func (m *Manager) recoveredStats(ctx context.Context, r *state.HookRecord) (*vpn.DeviceStats, error) {
	kind := recordedKind(r)
	if generation, registered := m.peerDevices.Load(r.Name); registered {
		if generation.(*peerDevice).link.Kind != kind {
			return nil, ErrForeignLink
		}
		return m.readDeviceStats(ctx, r.Name)
	}
	stats, _, err := withRecordedDevice(ctx, m, r, func(control vpn.Control) (*vpn.DeviceStats, error) {
		return control.Stats(ctx, r.Name)
	})
	return stats, err
}

func (m *Manager) recordedDevice(ctx context.Context, r *state.HookRecord) (*vpn.Device, *Status, error) {
	return withRecordedDevice(ctx, m, r, func(control vpn.Control) (*vpn.Device, error) {
		live, err := control.Open(ctx, r.Name)
		if err == nil {
			live.Release()
		}
		return live, err
	})
}

// Use the same link and socket ownership checks for an inherited device's
// routing observations, activation proof and grant withdrawal.
func withRecordedDevice[T any](ctx context.Context, m *Manager, r *state.HookRecord, use func(vpn.Control) (*T, error)) (*T, *Status, error) {
	kind := recordedKind(r)
	raw, err := lookupContext(ctx, r.Index, "")
	if err != nil {
		return nil, nil, err
	}
	if raw == nil || raw.Name != r.Name || !raw.hasRecordMarker(r) {
		return nil, nil, ErrForeignLink
	}
	device := peerDevice{link: *raw}
	control := device.control()
	var verifySocket func() error
	if raw.Kind == "tuntap" {
		if daemon := m.generation(r.Name).runtime.daemon; daemon != nil {
			if daemon.Kind != kind {
				return nil, nil, ErrForeignLink
			}
			control = daemon.Control()
		} else {
			control, verifySocket, err = supervisor.RecoveryControl(r.Name, kind, socketID(r.Owner, r.Name))
			if err != nil {
				return nil, nil, errors.Join(ErrForeignLink, err)
			}
		}
	} else if raw.Kind != kind {
		return nil, nil, ErrForeignLink
	}
	snapshot, err := use(control)
	if err != nil {
		return nil, nil, err
	}
	if verifySocket != nil {
		if err := verifySocket(); err != nil {
			return nil, nil, errors.Join(ErrForeignLink, err)
		}
	}
	link, _, err := m.linkForTeardown(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	if link == nil {
		return nil, nil, ErrForeignLink
	}
	return snapshot, link, nil
}

// Keep durable hints through every phase of teardown, including a retry that
// starts with the link already gone and a different replacement name.
func (x *teardown) saveRecoveredEndpoints(link *Status, proposal *preparedRestart) error {
	m, j, r := x.m, x.journal, x.record
	replacement, mode := cmp.Or(x.replacement, r.Name), x.mode
	var peers []vpn.PeerStat
	var servingPort int
	if link != nil && (r.Phase == state.HookReady || r.Phase == state.HookDeleting) {
		// A stalled recovery read must leave time to suspend the link.
		var ctx context.Context
		var cancel context.CancelFunc
		if mode == shutdownTeardown {
			ctx, cancel = context.WithTimeout(m.sessionContext, shutdownHintTimeout)
		} else {
			ctx, cancel = shutdown.Share(m.sessionContext, m.cleanupContext, 2)
		}
		defer cancel()
		device, err := m.recoveredStats(ctx, r)
		switch {
		case err == nil:
			peers = device.Peers
			servingPort = device.ListenPort
		case errors.Is(err, ErrForeignLink):
			return err
		case mode == shutdownTeardown && errors.Is(err, context.DeadlineExceeded):
			slog.Warn("could not refresh endpoint hints after PreDown", "interface", r.Name, "error", err)
		case (mode == manualTeardown || mode == manualOtherNameTeardown) && proposal == nil:
			// An explicit recovery can remove a verified but unresponsive
			// device. Startup still checks the last durable hints.
			slog.Warn("using saved peer endpoints for manual recovery", "interface", r.Name, "error", err)
		default:
			return err
		}
	}
	if len(peers) == 0 && r.Name == replacement && proposal == nil {
		return nil
	}
	var hints map[string]netip.AddrPort
	var err error
	if proposal != nil {
		// PreDown can leave a newer snapshot under a former name. Check
		// it while the old link is still available. A pending PostDown
		// can still repair an unreadable snapshot before startup.
		hints, err = j.RestoreLearned(r.Name, r.Namespace)
		if err != nil && r.PostDown == "" {
			return prerequisiteFailure{cause: err, shared: true}
		}
	}
	// If even the serving snapshot is unreadable, preserve it for
	// PostDown to repair. Carry fresh observations through re-admission.
	deferred := false
	if proposal == nil || err != nil {
		hints, err = j.ReadLearned(r.Name, r.Namespace)
		if err != nil {
			if proposal == nil || r.PostDown == "" {
				return err
			}
			deferred = true
		}
	}
	if len(peers) > 0 {
		serving := &m.generation(r.Name).link
		if hints == nil {
			hints = make(map[string]netip.AddrPort)
		}
		for i := range peers {
			peer := &peers[i]
			key := peer.PublicKey.String()
			if peer.Endpoint != nil {
				hints[key] = *peer.Endpoint
			} else if addr, ok := hints[key]; ok {
				// A silent peer can have a newer observation under a former name.
				peer.Endpoint = new(netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port()))
			} else if addr, ok := serving.learned[peer.PublicKey]; ok {
				// The proposal's journal can omit a still-serving passive peer.
				peer.Endpoint = &addr
			}
		}
		// If recovery is interrupted, the original journal must still point
		// to the latest observation even when its link has since disappeared.
		if len(hints) > 0 {
			// A rejected replacement can retain this link after PreDown.
			// Keep its passive hints current for maintenance and shutdown.
			serving.hintsUncertain = true
			serving.retainPassiveHints(peers)
			if !deferred {
				if err := j.SaveLearned(r.Name, state.LearnedEndpoints{Namespace: r.Namespace, Peers: hints}); err != nil {
					return err
				}
			}
		}
	}
	if proposal != nil {
		x.hints, x.servingPort = hints, servingPort
	}
	if r.Name == replacement || len(hints) == 0 {
		return nil
	}
	// Even a failed PreDown or an interrupted deletion can hand this
	// work to Close. Keep the destination until both snapshots are merged.
	m.generation(r.Name).renameTarget = replacement
	return x.saveRenamedEndpoints(hints, r.HasDownHooks() || mode == shutdownTeardown)
}

func (x *teardown) saveRenamedEndpoints(hints map[string]netip.AddrPort, canRepair bool) error {
	j, r := x.journal, x.record
	existing, err := j.ReadLearned(x.replacement, r.Namespace)
	if err != nil {
		// The serving copy survives an interrupted rename. Leave the
		// destination untouched for a down hook and merge before release.
		if canRepair {
			x.pendingRename = hints
			return nil
		}
		return err
	}
	x.pendingRename = nil
	if existing != nil {
		maps.Copy(existing, hints)
		hints = existing
	}
	return j.SaveLearned(x.replacement, state.LearnedEndpoints{Namespace: r.Namespace, Peers: hints})
}

func (m *Manager) Stop(name string) error {
	g := m.generation(name)
	g.replacement.clear()
	if g.restore == nil {
		g.base = configuredTunnel{}
	}
	return m.stop(name, automaticTeardown)
}

// An unreadable journal cannot authorize touching a prior generation. If this
// process already verified the running link, keep it down until repair.
func (m *Manager) journalFailure(name string, cause error) error {
	m.unpublishForTeardown(name)
	if m.generation(name).link.index == 0 {
		return cause
	}
	return errors.Join(cause, m.suspendGeneration(name, nil))
}

func (m *Manager) stop(name string, mode teardownMode) error {
	return m.teardown(name, mode, "", nil)
}

type teardown struct {
	m                *Manager
	name             string
	mode             teardownMode
	replacement      string
	proposal         *preparedRestart
	owner            string
	journal          *state.HookJournal
	record           *state.HookRecord
	link             *Status
	inherited        vpn.Control
	verifySocket     func() error
	sameNamespace    bool
	alreadyHeld      bool
	hadPreDown       bool
	configDir        string
	hints            map[string]netip.AddrPort
	pendingRename    map[string]netip.AddrPort
	servingPort      int
	noLowerBroadcast bool
}

func (m *Manager) teardown(name string, mode teardownMode, replacement string, proposal *preparedRestart) error {
	if mode == shutdownTeardown || mode == resumeRecordedTeardown {
		replacement = cmp.Or(m.generation(name).renameTarget, replacement)
	}
	x := teardown{m: m, name: name, mode: mode, replacement: replacement, proposal: proposal}
	return x.execute(lifecycleSteps())
}

func (x *teardown) execute(steps lifecyclePlan) (err error) {
	m, name, mode, replacement, proposal := x.m, x.name, x.mode, x.replacement, x.proposal
	if !validStoredName(name) {
		return errInvalidName
	}
	defer func() {
		if err == nil {
			g := m.generation(name)
			g.cleanup = nil
			g.renameTarget = ""
			g.runtime.retired = nil
		}
	}()
	owner, err := m.owner.Claim()
	if err != nil {
		return err
	}
	m.generation(name).replacement.clear()
	// A replacement must verify the old link before relinquishing its
	// serving record. An interrupted lookup then retries full admission.
	// Shutdown and fail-closed stops withdraw readiness immediately.
	if proposal == nil {
		m.unpublishForTeardown(name)
	}
	journal, err := m.owner.OpenHookJournal(m.cleanupContext)
	if err != nil {
		return m.journalFailure(name, err)
	}
	defer journal.Release()
	record, err := journal.Read(name)
	if err != nil {
		return m.journalFailure(name, err)
	}
	if err := m.generation(name).resumeCheckpoint(record, journal.Save, journal.Sync); err != nil {
		return err
	}
	x.owner, x.journal, x.record = owner, journal, record
	if old := m.generation(name).cleanup; old != nil {
		if record == nil && mode == resumeRecordedTeardown && old.Phase == state.HookDeleting &&
			old.Gateway == nil && !old.Filtering && !old.GrantGuard && old.PostDown == "" && old.Failed == "" {
			// Remove unlinked the journal before the directory sync failed.
			return journal.Sync()
		}
		if mode == resumeRecordedTeardown && (record == nil || record.Index != old.Index || record.LinkGroup != old.LinkGroup || record.Namespace != old.Namespace) {
			return fmt.Errorf("teardown journal for %s no longer matches the removed generation", name)
		}
	}
	if record == nil {
		if proposal != nil {
			return m.journalFailure(name, fmt.Errorf("missing teardown journal for %s", name))
		}
		if mode == resumeRecordedTeardown && !m.generation(name).tracked() {
			return nil
		}
		if err := x.stopLink(); err != nil {
			return err
		}
		return journal.ClearDownConfig(name)
	}
	// A collision or cleanup error can prevent us from reaching the held
	// checkpoint. Report the inspection requirement from the journal now,
	// after resolving any outcome known to this manager.
	failure := teardownFailure(record)
	defer func() {
		// A known PreDown failure can be followed by a cleanup failure in
		// this call. A pending checkpoint can also contain a known success.
		if record.Failed != "" {
			failure = record.Failed
		}
		if failure != "" && err != nil && !errors.Is(err, ErrHookHold) {
			err = errors.Join(err, hookHold(name, failure))
		}
	}()
	link, sameNamespace, err := m.linkForTeardown(m.cleanupContext, record)
	if err != nil {
		if record.Phase == state.HookCreating && errors.Is(err, ErrForeignLink) &&
			(mode == automaticOtherNameTeardown || mode == manualOtherNameTeardown) {
			// Creation may have lost a race for the old name. The replacement
			// uses another name, so leave the foreign link there.
			if err := recoverSockets(name, socketID(owner, name)); err != nil {
				return err
			}
			return journal.Remove(name)
		}
		return err
	}
	if proposal != nil {
		m.unpublishForTeardown(name)
	}
	manual := mode == manualTeardown || mode == manualOtherNameTeardown
	if !sameNamespace {
		if !manual {
			if record.Phase == state.HookHeld {
				return hookHold(name, record.Failed)
			}
			return fmt.Errorf("teardown for %s belongs to network namespace %s. Recover there or inspect its resources before choosing Restart Interface", name, record.Namespace)
		}
		if mode == manualTeardown {
			// This is also the requested name for startup. A journal from
			// elsewhere cannot establish ownership of a local collision.
			if local, err := lookupContext(m.cleanupContext, 0, name); err != nil {
				return err
			} else if local != nil {
				return fmt.Errorf("%s: %w", name, ErrForeignLink)
			}
		}
		if err := journal.ArchiveTeardown(record); err != nil {
			return err
		}
	}
	x.link, x.sameNamespace = link, sameNamespace
	if link != nil && link.inheritedTUN {
		// A public listener can belong to a different namespace. Bind
		// teardown to its private alias across guard installation and hooks.
		x.inherited, x.verifySocket, err = supervisor.RecoveryControl(name, link.Kind, socketID(owner, name))
		// Interrupted creation can predate publication of the private alias.
		creating := record.Phase == state.HookCreating || record.Phase == state.HookStarting
		if err != nil && !(creating && errors.Is(err, os.ErrNotExist)) {
			return errors.Join(ErrForeignLink, err)
		}
	}
	// Preserve the final roaming endpoints before withdrawal clears the
	// device. If the journal is unavailable, contain traffic and keep the
	// device readable for retry. A failed suspension still needs withdrawal.
	if sameNamespace && (replacement != "" || hasUnpublishedGrants(record)) {
		snapshotLink := link
		// Preflight and normal shutdown snapshot the serving generation.
		// A discarded generation can already have lost its runtime record.
		if !hasUnpublishedGrants(record) && (proposal != nil || mode == shutdownTeardown) {
			snapshotLink = nil
		}
		if err := x.saveRecoveredEndpoints(snapshotLink, nil); err != nil {
			if link == nil || record.Index == 0 || errors.Is(err, ErrForeignLink) {
				return err
			}
			if stopErr := m.suspendGeneration(name, record); stopErr != nil {
				return errors.Join(err, stopErr, x.withdrawUnpublished())
			}
			return err
		}
	}
	if err := x.withdrawUnpublished(); err != nil {
		return err
	}
	if sameNamespace && record.Phase == state.HookCreating {
		if err := x.stopLink(); err != nil {
			return err
		}
		return journal.Remove(name)
	}
	return steps.teardown(x)
}

// From here on, only the journal can identify the remaining cleanup.
func (m *Manager) unpublishForTeardown(name string) {
	m.setReady(name, false)
	runtime := &m.generation(name).runtime
	if runtime.record != nil && runtime.record.Filtering {
		runtime.stoppingFilter = runtime.record
	}
	runtime.record = nil
}

// A worker can lose its journal write after the device accepted a removal.
// Recheck the surviving generation before a hook can replay the old file.
func (x *teardown) prepareDownConfig(retired removalTargets) (string, error) {
	r := x.record
	if r.Phase == state.HookReady && !hasUnpublishedGrants(r) {
		peers, err := x.downPeers()
		if err != nil {
			return "", err
		}
		if len(retired) != 0 && slices.ContainsFunc(peers, func(peer wgtypes.Peer) bool { return retired[peer.PublicKey] }) {
			return "", ErrAccessPending
		}
		if err := retainDownPeers(x.journal, r, peers); err != nil {
			return "", err
		}
	} else if len(retired) != 0 && r.PostDown != "" && (r.Phase == state.HookDeleting || r.Phase == state.HookPreDown) {
		// PreDown preceded the edit. The link may already be gone, so
		// filter just the targeted keys from the pinned PostDown input.
		if err := x.journal.RetainDownPeers(r, func(block string) bool {
			key, _, err := downPeerKey(block)
			return err == nil && !retired[key]
		}); err != nil {
			return "", err
		}
	}
	return x.journal.SelectDownConfig(r)
}

func (x *teardown) downPeers() ([]wgtypes.Peer, error) {
	if x.link == nil {
		return nil, nil
	}
	ctx, cancel := shutdown.Share(x.m.sessionContext, x.m.cleanupContext, 2)
	defer cancel()
	if x.mode == shutdownTeardown {
		limited, release := context.WithTimeout(ctx, shutdownHintTimeout)
		defer release()
		ctx = limited
	}
	device, _, err := x.m.recordedDevice(ctx, x.record)
	if err == nil {
		return device.Peers, nil
	}
	// Explicit recovery and shutdown can remove an unresponsive device
	// with the interface settings alone. Never skip an ownership failure.
	manual := x.mode == manualTeardown || x.mode == manualOtherNameTeardown
	if !errors.Is(err, ErrForeignLink) && ((manual && x.proposal == nil) || (x.mode == shutdownTeardown && errors.Is(err, context.DeadlineExceeded))) {
		slog.Warn("cannot verify peers for shutdown hooks", "interface", x.name, "error", err)
		return nil, nil
	}
	return nil, err
}

func (x *teardown) guard() error {
	m, name, record, journal := x.m, x.name, x.record, x.journal
	link, sameNamespace, proposal := x.link, x.sameNamespace, x.proposal
	// A worker may have released the guards on a retained link just
	// before dying. Its peers survive until deletion, even without a filter.
	retired := m.generation(name).runtime.retired
	if link != nil && record.Phase == state.HookReady {
		if record.Filtering || record.GrantGuard && !record.Unpublished {
			if err := m.guardBeforeTeardown(record); err != nil {
				return err
			}
		}
		// SQLite can commit before the previous manager receives the revoke.
		// Withdraw after capturing endpoint hints and guarding overlapping
		// prefixes, before PreDown can read the device or replay CONFIG_FILE.
		if len(retired) != 0 && !hasUnpublishedGrants(record) {
			if err := m.withdrawRecordedPeers(record, retired); err != nil {
				return err
			}
		}
	}
	x.alreadyHeld = record.Phase == state.HookHeld
	x.configDir = m.owner.Dir
	if sameNamespace && record.HasDownHooks() {
		configDir, err := x.prepareDownConfig(retired)
		if err != nil {
			return errors.Join(err, m.suspendGeneration(name, record))
		}
		x.configDir = configDir
	}
	// Protect image-only rollback before either a down hook or link removal
	// can leave partial effects that the previous manager cannot recover.
	startupHookEffects := record.Phase == state.HookPreUp || record.Phase == state.HookPreUpDone || record.Phase == state.HookPostUp
	if !x.alreadyHeld && (!sameNamespace || record.Gateway != nil || record.Filtering || record.GrantGuard || record.HasDownHooks() || record.Failed != "" || startupHookEffects) {
		if err := journal.MarkLegacyHook(record); err != nil {
			if link != nil {
				return errors.Join(err, m.suspendGeneration(name, record))
			}
			return err
		}
	}
	x.hadPreDown = record.PreDown != "" || record.Phase == state.HookDeleting
	if sameNamespace && proposal != nil {
		x.noLowerBroadcast = m.generation(name).link.noLowerBroadcast
		// The replacement can select a different kernel backend or executable.
		// Rollback must recreate the driver that served the previous settings.
		previous := &restartDriver{kind: recordedKind(record)}
		if daemon := m.generation(name).runtime.daemon; daemon != nil {
			executable, err := daemon.RunningExecutable()
			if err != nil {
				previous = nil
			} else {
				previous.executable = executable
			}
		}
		proposal.running.live.driver = previous
	}
	return nil
}

// A down kernel interface retains its peers. Without a persistent
// filtering guard, retire them when PreDown is interrupted.
func retireInterruptedPeers(r *state.HookRecord) bool {
	return r != nil && r.Phase == state.HookPreDown && !r.Filtering
}

func (x *teardown) preDown() error {
	if err := x.m.beforeDelete(x.journal, x.record, x.sameNamespace, x.configDir); err != nil {
		// The command was never launched without its marker. Keep the journal
		// for retry, but suspend the verified link while teardown is incomplete.
		if x.link != nil {
			return errors.Join(err, x.m.suspendGeneration(x.name, x.record))
		}
		return err
	}
	return nil
}

// A peer can roam during PreDown. Merge its final observation before
// removal so startup checks the new address as well as silent peers.
func (x *teardown) snapshot() error {
	if !x.sameNamespace {
		return nil
	}
	// A hook may have removed the link. Verify the survivor before probing
	// its resources, including during recovery without a proposal.
	link, same, err := x.m.linkForTeardown(x.m.cleanupContext, x.record)
	if err != nil {
		// PreDown can rename a still-serving generation. Only its recorded
		// index, marker and backend may authorize suspension.
		if x.link != nil {
			return errors.Join(err, x.m.suspendGeneration(x.name, x.record))
		}
		return err
	}
	if !same || (link != nil && (x.link == nil || link.inheritedTUN != x.link.inheritedTUN)) {
		return ErrForeignLink
	}
	x.link = link
	if link != nil {
		if x.verifySocket != nil {
			if err := x.verifySocket(); err != nil {
				return errors.Join(ErrForeignLink, err)
			}
		}
		x.m.trackLink(x.name, link)
		if x.replacement != "" && x.record.Phase == state.HookDeleting && x.hadPreDown {
			if err := x.saveRecoveredEndpoints(link, x.proposal); err != nil {
				return x.rejected(afterPreDown, err)
			}
		}
	}
	return nil
}

// Inspect the link after the last hook. The configured name is reserved
// for wg-easy, including an unmarked kernel tunnel left by wg-quick.
// A recorded generation must always match, even on an explicit restart.
func (x *teardown) stopLink() error {
	m, name := x.m, x.name
	g := m.generation(name)
	var link *Status
	var err error
	if x.record != nil {
		var same bool
		link, same, err = m.linkForTeardown(m.cleanupContext, x.record)
		if err == nil && !same {
			return ErrForeignLink
		}
	} else {
		link, err = m.status(m.cleanupContext, name, nil)
		if err == nil && link != nil && !link.Owned {
			if x.replacement != name || g.tracked() || link.Name != name || link.group != 0 || !vpn.ValidKind(link.Kind) {
				return fmt.Errorf("%s: %w", name, ErrForeignLink)
			}
		}
	}
	if err != nil {
		return err
	}
	m.peerDevices.Delete(name)
	if g.runtime.daemon != nil {
		// Closing our daemon's last descriptor removes its nonpersistent TUN.
		if err := g.runtime.daemon.Stop(m.cleanupContext); err != nil {
			return err
		}
		g.runtime.daemon = nil
	} else if link != nil {
		if err := deleteLink(m.cleanupContext, link.Index); err != nil {
			return err
		}
	}
	if err := recoverSockets(name, socketID(x.owner, name)); err != nil {
		return err
	}
	g.link, g.runtime = managedLink{}, tunnelRuntime{}
	return nil
}

func (x *teardown) delete() error {
	if !x.sameNamespace {
		return nil
	}
	if err := x.stopLink(); err != nil {
		return err
	}
	x.m.generation(x.name).cleanup = x.record
	return nil
}

func (x *teardown) release() error {
	m, name, journal, record := x.m, x.name, x.journal, x.record
	if x.pendingRename != nil {
		if err := x.saveRenamedEndpoints(x.pendingRename, false); err != nil {
			return err
		}
	}
	manual, alreadyHeld := x.mode == manualTeardown || x.mode == manualOtherNameTeardown, x.alreadyHeld
	if record.Failed == "" || (manual && alreadyHeld) {
		if err := journal.ClearOwnedRollback(record); err != nil {
			return err
		}
		if err := journal.Remove(name); err != nil {
			return err
		}
		m.generation(name).cleanup = nil
		return nil
	}
	if err := journal.MarkLegacyHook(record); err != nil {
		return err
	}
	if !alreadyHeld {
		record.PreDown, record.PostDown = "", ""
		if err := journal.Save(record, state.HookHeld); err != nil {
			return err
		}
	}
	if err := journal.ClearDownConfig(name); err != nil {
		return errors.Join(hookHold(name, record.Failed), err)
	}
	// Close cannot rediscover this completed teardown after disconnect.
	hold := hookHold(name, record.Failed)
	// An interrupted startup reports its own failure. Only commands
	// executed during this teardown contribute to the shutdown result.
	if m.sessionContext.Err() != nil && !alreadyHeld &&
		(strings.Contains(record.Failed, string(state.HookPreDown)) || strings.Contains(record.Failed, string(state.HookPostDown))) {
		m.closeFailure = errors.Join(m.closeFailure, hold)
	}
	m.generation(name).cleanup = nil
	return hold
}

// A blocked proposal can retain the original link before deletion, or
// restore the serving settings after release. Reobserve ownership first:
// a completed hook can also have changed the link itself.
func (x *teardown) rejected(phase transitionPhase, cause error) error {
	m, name, record := x.m, x.name, x.record
	failure, blocked := errors.AsType[prerequisiteFailure](cause)
	if phase == afterPostDown {
		if !blocked || failure.shared {
			return cause
		}
		link, same, err := m.linkForTeardown(m.cleanupContext, record)
		if err != nil || !same || link != nil {
			return errors.Join(cause, err, ErrForeignLink)
		}
		restore := &restoration{driver: x.proposal.running.live.driver, env: record.Env, learned: x.proposal.routes.learned}
		if x.proposal.refreshGrants {
			m.generation(name).restore = restore
			return cause
		}
		link, err = m.restoreAfterPostDown(name, restore, x.proposal.running.live, false)
		if err != nil {
			return errors.Join(cause, err)
		}
		return errors.Join(cause, ErrRestartRejected, link.PendingRoutes)
	}
	if x.proposal == nil || record.Failed != "" || !(blocked || errors.Is(cause, ErrRouteConflict)) {
		return errors.Join(cause, m.suspendGeneration(name, record))
	}
	link, same, err := m.linkForTeardown(m.cleanupContext, record)
	if err != nil || !same || link == nil || !link.Up {
		return errors.Join(cause, err, m.suspendGeneration(name, record))
	}
	// PreDown completed. Keep its effects and never run it twice.
	// Both filtered and unfiltered links must keep their guards through
	// the next grant check, even if that check disables filtering.
	if x.proposal.refreshGrants {
		record.GrantGuard = true
	}
	if err := x.journal.Save(record, state.HookReady); err != nil {
		return errors.Join(cause, err, m.suspendGeneration(name, record))
	}
	tunnel := &m.generation(name).runtime
	tunnel.record, tunnel.stoppingFilter = record, nil
	tunnel.preDownCompleted = true
	cause = errors.Join(cause, ErrRestartRejected)
	if x.proposal.refreshGrants {
		// PreDown may have removed the guard along with other filter rules.
		return errors.Join(cause, m.guardBeforeTeardown(record))
	}
	return m.rejectSettings(name, x.proposal.running, cause)
}

func (m *Manager) restoreAfterPostDown(name string, restore *restoration, current tunnelConfig, refresh bool) (*Status, error) {
	base := m.generation(name).base
	s, routes, err := current.forServingStart(name, base, restore.env)
	if err != nil {
		return nil, err
	}
	s.replyFamilies = s.activeReplyFamilies()
	s.driver = restore.driver
	if s.driver == nil {
		return nil, errors.New("cannot verify the executable of the previous serving tunnel")
	}
	// PostDown can remove the snapshot along with the uplink. Keep the
	// last observation for restoration and the next retry. A fresher
	// journal, if present, still takes precedence during startup.
	for key, addr := range restore.learned {
		routes.rememberEndpoint(key, addr)
	}
	plan := servingPlan(s, routes)
	plan.awaitRefresh = refresh
	if err := m.admitColdStart(name, base.kind, &plan, true); err != nil {
		return nil, fmt.Errorf("restore serving tunnel: %w", err)
	}
	link, startErr := m.executeStart(name, base.kind, plan)
	if startErr != nil {
		return nil, fmt.Errorf("restore serving tunnel: %w", startErr)
	}
	return link, nil
}

func hookHold(name, failed string) error {
	return fmt.Errorf("%s for %s. Check the hook's effects and explicitly restart the tunnel: %w", hookFailureMessage(failed), name, ErrHookHold)
}

func hookFailureMessage(failed string) string {
	if !strings.Contains(failed, " outcome unknown") {
		return failed + " failed"
	}
	hooks := strings.Split(failed, " and ")
	for i, hook := range hooks {
		if !strings.HasSuffix(hook, " outcome unknown") {
			hooks[i] = hook + " failed"
		}
	}
	return strings.Join(hooks, " and ")
}

// HeldTunnelGone confirms access removal without acknowledging a hook hold.
func (m *Manager) HeldTunnelGone(name string) bool {
	return m.untrackedTunnelGone(name, true)
}

// A free requested name alone cannot rule out a generation under the
// installation's former name. Verify any journal left by a prior manager.
func (m *Manager) untrackedTunnelGone(name string, requireHold bool) bool {
	for _, g := range m.generations {
		if g.tracked() || g.cleanup != nil || g.runtime.record != nil {
			return false
		}
	}
	if !validName(name) {
		return false
	}
	j, err := m.owner.OpenHookJournal(m.sessionContext)
	if err != nil {
		return false
	}
	defer j.Release()
	r, complete := j.CompletedTeardown()
	if !complete {
		return false
	}
	if link, err := lookupContext(m.sessionContext, 0, name); err != nil || link != nil {
		return false
	}
	if r == nil {
		return !requireHold
	}
	namespace, err := networkNamespace()
	if err != nil || namespace != r.Namespace || !validName(r.Name) {
		return false
	}
	if r.Name != name {
		if link, err := lookupContext(m.sessionContext, 0, r.Name); err != nil || link != nil {
			return false
		}
	}
	// A rename can leave both the saved and recorded names free.
	link, err := lookupContext(m.sessionContext, r.Index, "")
	return err == nil && link == nil
}

// Go journals have always omitted the amnezia flag for WireGuard.
func recordedKind(record *state.HookRecord) string {
	if record.Env.Amnezia {
		return vpn.AmneziaWG
	}
	return vpn.WireGuard
}

// Down hooks and host rules belong to the network namespace in the journal.
func (m *Manager) linkForTeardown(ctx context.Context, record *state.HookRecord) (*Status, bool, error) {
	namespace, err := networkNamespace()
	if err != nil || namespace != record.Namespace {
		return nil, false, err
	}
	name := record.Name
	link, err := m.status(ctx, name, record)
	if err != nil {
		return nil, false, err
	}
	if link != nil {
		if !link.Owned || link.Kind != recordedKind(record) || !link.hasRecordMarker(record) ||
			(record.Phase != state.HookCreating && link.Index != record.Index) {
			return nil, false, fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
	} else if record.Phase != state.HookCreating {
		byIndex, err := lookupContext(ctx, record.Index, "")
		if err != nil {
			return nil, false, err
		}
		if byIndex != nil && byIndex.hasRecordMarker(record) {
			return nil, false, fmt.Errorf("recorded interface %s is still present as %s: %w", name, byIndex.Name, ErrForeignLink)
		}
	}
	return link, true, nil
}

func (m *Manager) guardBeforeTeardown(record *state.HookRecord) error {
	ctx, cancel := m.operationContext(m.lifetime(record.Name))
	defer cancel()
	if err := m.guardRecordedLink(ctx, record); err != nil {
		// A grant refresh cannot bring a suspended link back up. Only a
		// serving generation has a baseline for automatic rebuild.
		g := m.generation(record.Name)
		if g.runtime.record == record && g.runtime.unpublished == nil && g.base.kind != "" {
			g.base.rebuild = true
		}
		return errors.Join(err, m.suspendGeneration(record.Name, record))
	}
	return nil
}

func teardownFailure(record *state.HookRecord) string {
	switch record.Phase {
	case state.HookPreUpDone:
		return "startup after PreUp"
	case state.HookPreUp, state.HookPostUp, state.HookPreDown, state.HookPostDown:
		return joinFailure(record.Failed, string(record.Phase)+" outcome unknown")
	}
	return record.Failed
}

// Only a successful PostUp arms the down hooks. Never replay a command that
// was already in flight when its manager disappeared.
func (m *Manager) beforeDelete(journal *state.HookJournal, record *state.HookRecord, sameNamespace bool, configDir string) error {
	switch record.Phase {
	case state.HookCreating, state.HookHeld, state.HookDeleting:
		return nil
	case state.HookStarting, state.HookPreUpDone, state.HookPreUp, state.HookPostUp, state.HookPostDown:
		record.PostDown = ""
	case state.HookReady:
		// A dead userspace daemon removes its TUN in the same namespace.
		// Its recorded firewall rules still need to be withdrawn.
		if sameNamespace && record.PreDown != "" {
			ctx := m.lifetime(record.Name)
			if ctx.Err() != nil {
				ctx = context.Background()
			}
			return m.journalHook(ctx, journal, record, state.HookPreDown, record.PreDown, configDir)
		}
	}
	record.Failed = teardownFailure(record)
	record.PreDown = ""
	return journal.Save(record, state.HookDeleting)
}

func (x *teardown) withdraw() error {
	if !x.sameNamespace {
		return nil
	}
	if err := x.removeGateway(); err != nil {
		return err
	}
	return x.removeFilter()
}

func (x *teardown) postDown() error {
	if !x.sameNamespace || x.record.PostDown == "" {
		return nil
	}
	if err := x.m.checkLinkGone(x.name, "PostDown"); err != nil {
		return err
	}
	return x.m.journalHook(context.Background(), x.journal, x.record, state.HookPostDown, x.record.PostDown, x.configDir)
}

// Another process can reuse the interface name between teardown steps.
func (m *Manager) checkLinkGone(name, step string) error {
	link, err := m.status(m.cleanupContext, name, nil)
	if err != nil {
		return err
	}
	if link != nil {
		return fmt.Errorf("interface %s reappeared before %s", name, step)
	}
	return nil
}

func joinFailure(previous, hook string) string {
	if previous != "" {
		return previous + " and " + hook
	}
	return hook
}

// SaveHeldConfig updates the exported file during hook repair without executing
// hooks or replacing a surviving interface.
func (m *Manager) SaveHeldConfig(name string, input Startup) error {
	if !validName(name) {
		return errors.New("invalid held configuration")
	}
	j, err := m.owner.OpenHookJournal(m.sessionContext)
	if err != nil {
		return err
	}
	defer j.Release()
	r, err := j.Read(name)
	if err != nil {
		return err
	}
	if r == nil || r.Phase != state.HookHeld {
		marker, err := j.PendingRollback()
		if err != nil {
			return err
		}
		if marker == nil {
			return errors.New("interface is not held for hook repair")
		}
	}
	s, err := input.startConfig(name)
	if err != nil {
		return err
	}
	// A failed PreDown can leave PostDown waiting for firewall cleanup.
	// Keep its generation's configuration before advancing the public file.
	if r.HasDownHooks() {
		if err := j.PreserveDownConfig(r); err != nil {
			return err
		}
	}
	return m.owner.WriteConfig(name, s.config)
}
