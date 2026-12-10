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
	"slices"
	"strings"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/supervisor"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func (m *Manager) runHook(lifetime context.Context, record *state.HookRecord, command, configDir string, journal *state.HookJournal) error {
	ctx, cancel := m.operationContext(lifetime)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return errors.Join(hooks.ErrNotStarted, err)
	}
	if record.HasDownHooks() && (record.Phase == state.HookPreUp || record.Phase == state.HookPostUp) {
		finish := m.watchHookRoutes(record.Name)
		defer finish()
	}
	return record.Env.Run(ctx, string(record.Phase), command, record.Name, configDir, journal.File)
}

func networkNamespace() (string, error) {
	ns, err := os.Readlink("/proc/thread-self/ns/net")
	if err != nil {
		return "", err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(boot)) + "/" + ns, err
}

var ErrRestartRejected = errors.New("replacement rejected while retaining the serving network")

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

// Recover also finds the previous generation when the saved interface name changed.
// Only an explicit admin restart may acknowledge an already recorded hook failure.
func (m *Manager) Recover(name string, manual bool) (err error) {
	m.checkedStart = checkedStart{}
	beforeTeardown := m.tunnels[name].prepared != nil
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
	j, err := m.owner.OpenRecoveryJournal(manual)
	if errors.Is(err, hooks.ErrUnconfirmedGroup) {
		// A supervisor can die with its kernel tunnel still serving. Reading
		// its identity permits suspension while the hook journal stays held.
		records, readErr := m.owner.InterruptedPreDown()
		for _, record := range records {
			readErr = errors.Join(readErr, m.suspendGeneration(record.Name, record))
		}
		return errors.Join(err, readErr)
	}
	if err != nil {
		return err
	}
	defer j.Release()
	legacy, err := j.LegacyHookPending()
	if err != nil {
		return err
	}
	names, err := j.Names()
	if err != nil {
		return err
	}
	if legacy && !manual {
		ownedMarker := false
		for _, old := range names {
			r, err := j.Read(old)
			if err != nil {
				return err
			}
			if r != nil {
				if r.Phase == state.HookHeld {
					return hookHold(r)
				}
				matches, err := j.OwnsLegacyHook(r)
				if err != nil {
					return err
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
	// The RPC boundary allows a peer to roam or host policy to change after
	// preflight. Recheck the cached proposal before touching the serving link.
	for _, old := range names {
		tunnel := m.tunnels[old]
		if tunnel.record == nil || tunnel.prepared == nil {
			continue
		}
		s := &tunnel.prepared.next
		routes, err := s.routePlan()
		if err != nil {
			return err
		}
		if err := m.checkRestart(tunnel.record, s, routes); err != nil {
			return m.rejectSettings(old, tunnel.prepared.running, err)
		}
		// Persist the exact passive endpoints that passed this preflight.
		if err := m.rememberLearned(tunnel.record, routes.learned); err != nil {
			return err
		}
	}
	beforeTeardown = false
	var teardownErr error
	var driver *restartDriver
	for _, old := range names {
		mode := otherMode
		if old == name {
			mode = currentMode
		}
		proposal := m.tunnels[old].prepared
		if proposal != nil {
			driver = proposal.next.driver
		}
		err := m.teardown(old, mode, name, proposal != nil, proposal)
		if !errors.Is(err, ErrRestartRejected) {
			delete(m.configured, old)
		}
		teardownErr = errors.Join(teardownErr, err)
	}
	if teardownErr != nil {
		return teardownErr
	}
	// Legacy recovery can adopt an unmarked kernel link by name. Only do
	// that once every recorded generation has been recovered successfully.
	if !slices.Contains(names, name) {
		if err := m.teardown(name, currentMode, name, false, nil); err != nil {
			return err
		}
	}
	if legacy {
		if err := j.ClearLegacyHook(); err != nil {
			return err
		}
	}
	if driver != nil {
		driver.name = name
		m.checkedStart.driver = driver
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
	raw, err := lookupIndex(r.Index)
	if err != nil {
		return nil, err
	}
	if raw == nil || raw.Name != r.Name || !raw.hasRecordMarker(r) {
		return nil, ErrForeignLink
	}
	device := peerDevice{link: *raw}
	control := device.control()
	var verifySocket func() error
	if raw.Kind == "tuntap" {
		if daemon := m.tunnels[r.Name].daemon; daemon != nil {
			if daemon.Kind != kind {
				return nil, ErrForeignLink
			}
			control = daemon.Control()
		} else {
			control, verifySocket, err = supervisor.RecoveryControl(r.Name, kind, socketID(r.Owner, r.Name))
			if err != nil {
				return nil, err
			}
			if err := verifySocket(); err != nil {
				return nil, errors.Join(ErrForeignLink, err)
			}
		}
	} else if raw.Kind != kind {
		return nil, ErrForeignLink
	}
	stats, err := control.Stats(ctx, r.Name)
	if err != nil {
		return nil, err
	}
	if verifySocket != nil {
		if err := verifySocket(); err != nil {
			return nil, errors.Join(ErrForeignLink, err)
		}
	}
	link, _, err := m.linkForTeardown(r)
	if err != nil {
		return nil, err
	}
	if link == nil {
		return nil, ErrForeignLink
	}
	return stats, nil
}

// Keep durable hints through every phase of teardown, including a retry that
// starts with the link already gone and a different replacement name.
func (m *Manager) saveRecoveredEndpoints(j *state.HookJournal, r *state.HookRecord, link *Status, replacement string, mode teardownMode, proposal *preparedRestart) error {
	var peers []vpn.PeerStat
	var servingPort int
	if link != nil && (r.Phase == state.HookReady || r.Phase == state.HookDeleting) {
		// Recovery must finish its journaled teardown after an IPC disconnect.
		ctx := m.cleanupContext
		if mode == shutdownTeardown {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(m.sessionContext, shutdownHintTimeout)
			defer cancel()
		}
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
	if proposal != nil && r.PostDown == "" {
		// PreDown has finished. Startup will also read eligible snapshots
		// under former interface names.
		hints, err = j.RestoreLearned(r.Name, r.Namespace)
		if err != nil {
			return errors.Join(ErrRestartRejected, err)
		}
	} else {
		hints, err = j.ReadLearned(r.Name, r.Namespace)
	}
	if err != nil {
		return err
	}
	if len(peers) > 0 {
		if hints == nil {
			hints = make(map[string]netip.AddrPort)
		}
		for _, peer := range peers {
			if peer.Endpoint != nil {
				hints[peer.PublicKey.String()] = *peer.Endpoint
			}
		}
		// If recovery is interrupted, the original journal must still point
		// to the latest observation even when its link has since disappeared.
		if len(hints) > 0 {
			if err := j.SaveLearned(r.Name, state.LearnedEndpoints{Namespace: r.Namespace, Peers: hints}); err != nil {
				return err
			}
		}
	}
	if proposal != nil {
		if err := m.checkSocketCleanup(r.Name, r.Owner); err != nil {
			return errors.Join(ErrRestartRejected, err)
		}
		hints = proposal.startupHints(hints)
		s := proposal.next
		if r.PostDown == "" {
			if err := s.checkNewLinkIPv6(); err != nil {
				return errors.Join(ErrRestartRejected, err)
			}
			if err := m.owner.CheckConfigTarget(replacement); err != nil {
				return errors.Join(ErrRestartRejected, err)
			}
			if err := m.checkSocketPublication(r, s.driver, true); err != nil {
				return errors.Join(ErrRestartRejected, err)
			}
		}
		plan, err := s.routePlan()
		if err != nil {
			return err
		}
		// Check the same merged hints that replacement startup will consume.
		peers = nil
		for public, addr := range hints {
			key, err := wgtypes.ParseKey(public)
			if err != nil {
				return err
			}
			peers = append(peers, vpn.PeerStat{PublicKey: key, Endpoint: &addr})
		}
		ctx, cancel := m.operationContext(m.lifetime(r.Name))
		defer cancel()
		if err := s.checkAfterDown(ctx, r.Name, r); err != nil {
			return errors.Join(ErrRestartRejected, err)
		}
		if err := m.recheckReplyFamilies(ctx, &s, r.PostDown != ""); err != nil {
			return errors.Join(ErrRestartRejected, err)
		}
		if err := s.checkFilterRules(ctx, r.Name, r); err != nil {
			return errors.Join(ErrRestartRejected, err)
		}
		paths, err := m.restartPaths(ctx, r, s, plan, r.PostDown == "" && s.Hooks.PreUp == "")
		if err != nil {
			return errors.Join(ErrRestartRejected, err)
		}
		if err := plan.checkLearnedRoutes(r, s, paths, peers, m.active[r.Name].hookRoutes); err != nil {
			return err
		}
		paths.endpoints = s.checkedPoolEndpoints(nil)
		if err := s.checkReplacementPools(r, paths, m.active[r.Name].hookRoutes); err != nil {
			return err
		}
		if err := m.checkRestartMTU(r, s, paths); err != nil {
			return errors.Join(ErrRestartRejected, err)
		}
		if err := checkReplacementPort(r.Name, s.Device.ListenPort, servingPort); err != nil {
			return errors.Join(ErrRestartRejected, err)
		}
	}
	if r.Name == replacement || len(hints) == 0 {
		return nil
	}
	existing, err := j.ReadLearned(replacement, r.Namespace)
	if err != nil {
		return err
	}
	if existing != nil {
		maps.Copy(existing, hints)
		hints = existing
	}
	return j.SaveLearned(replacement, state.LearnedEndpoints{Namespace: r.Namespace, Peers: hints})
}

// The serving device supplies passive hints. Configured peers use the exact
// address that passed preflight, including when DNS changes during a hook.
func (s tunnelConfig) checkedPoolEndpoints(hints map[string]netip.AddrPort) []netip.AddrPort {
	var endpoints []netip.AddrPort
	for _, peer := range s.peers {
		if checked, ok := peer.CheckedEndpoint(); ok {
			endpoints = append(endpoints, checked.Address)
		} else if peer.Endpoint == nil && len(hints) != 0 {
			key, _ := wgtypes.ParseKey(peer.PublicKey)
			if addr, ok := hints[key.String()]; ok {
				endpoints = append(endpoints, addr)
			}
		}
	}
	return endpoints
}

func (m *Manager) Stop(name string) error {
	delete(m.configured, name)
	return m.stop(name, automaticTeardown)
}

// An unreadable journal cannot authorize touching a prior generation. If this
// process already verified the running link, keep it down until repair.
func (m *Manager) journalFailure(name string, cause error) error {
	if m.active[name].index == 0 {
		return cause
	}
	return errors.Join(cause, m.suspendGeneration(name, nil))
}

func (m *Manager) stop(name string, mode teardownMode) error {
	return m.teardown(name, mode, "", false, nil)
}

func (m *Manager) teardown(name string, mode teardownMode, replacement string, endpointsChecked bool, proposal *preparedRestart) (err error) {
	if !validStoredName(name) {
		return errInvalidName
	}
	defer func() {
		if err == nil {
			delete(m.pendingCleanup, name)
		}
	}()
	owner, err := m.owner.Claim()
	if err != nil {
		return err
	}
	// Once teardown starts, retries recover from the journal. The live stats
	// and saved settings used for preflight may already have been removed.
	m.setReady(name, false)
	if runtime := m.tunnels[name]; runtime.record != nil {
		if runtime.record.Filtering {
			runtime.stoppingFilter = runtime.record
		}
		runtime.record = nil
		runtime.prepared = nil
		m.tunnels[name] = runtime
	}
	journal, err := m.owner.OpenHookJournal()
	if err != nil {
		return m.journalFailure(name, err)
	}
	defer journal.Release()
	record, err := journal.Read(name)
	if err != nil {
		return m.journalFailure(name, err)
	}
	if checkpoint, ok := m.hookOutcomes[name]; ok {
		next := checkpoint.next
		if record != nil && record.Index == next.Index && record.Namespace == next.Namespace &&
			record.LinkGroup == next.LinkGroup && record.Phase == checkpoint.from {
			if err := journal.Save(&next, next.Phase); err != nil {
				return err
			}
			record = &next
		}
		delete(m.hookOutcomes, name)
	}
	if old := m.pendingCleanup[name]; old != nil {
		if record == nil && mode == resumeRecordedTeardown && old.Phase == state.HookDeleting &&
			old.Gateway == nil && !old.Filtering && old.PostDown == "" && old.Failed == "" {
			// Remove unlinked the journal before the directory sync failed.
			return journal.Sync()
		}
		if mode == resumeRecordedTeardown && (record == nil || record.Index != old.Index || record.LinkGroup != old.LinkGroup || record.Namespace != old.Namespace) {
			return fmt.Errorf("teardown journal for %s no longer matches the removed generation", name)
		}
	}
	if record == nil {
		if _, tracked := m.active[name]; mode == resumeRecordedTeardown && !tracked {
			return nil
		}
		if err := m.stopLink(name, owner, nil); err != nil {
			return err
		}
		if err := recoverLegacyStagedLink(owner, name); err != nil {
			return err
		}
		return journal.ClearDownConfig(name)
	}
	link, sameNamespace, err := m.linkForTeardown(record)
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
	manual := mode == manualTeardown || mode == manualOtherNameTeardown
	if !sameNamespace {
		if !manual {
			if record.Phase == state.HookHeld {
				return hookHold(record)
			}
			return fmt.Errorf("teardown for %s belongs to network namespace %s. Recover there or inspect its resources before choosing Restart Interface", name, record.Namespace)
		}
		if mode == manualTeardown {
			// This is also the requested name for startup. A journal from
			// elsewhere cannot establish ownership of a local collision.
			if local, err := lookup(name); err != nil {
				return err
			} else if local != nil {
				return fmt.Errorf("%s: %w", name, ErrForeignLink)
			}
		}
		if err := journal.ArchiveTeardown(record); err != nil {
			return err
		}
	}
	if sameNamespace && replacement != "" {
		snapshotLink := link
		if endpointsChecked {
			snapshotLink = nil
		}
		if err := m.saveRecoveredEndpoints(journal, record, snapshotLink, replacement, mode, nil); err != nil {
			if link != nil && record.Index > 0 {
				return errors.Join(err, m.suspendGeneration(name, record))
			}
			return err
		}
	}
	if sameNamespace && record.Phase == state.HookCreating {
		if err := m.stopLink(name, owner, record); err != nil {
			return err
		}
		return journal.Remove(name)
	}
	if link != nil && record.Filtering && record.Phase == state.HookReady {
		if err := m.guardBeforeTeardown(record); err != nil {
			return err
		}
	}
	alreadyHeld := record.Phase == state.HookHeld
	configDir := m.owner.Dir
	if sameNamespace && record.HasDownHooks() {
		configDir, err = journal.DownConfigDir(name)
		if err != nil {
			return errors.Join(err, m.suspendGeneration(name, record))
		}
	}
	// Protect image-only rollback before either a down hook or link removal
	// can leave partial effects that the previous manager cannot recover.
	startupHookEffects := record.Phase == state.HookPreUp || record.Phase == state.HookPreUpDone || record.Phase == state.HookPostUp
	if !alreadyHeld && (!sameNamespace || record.Gateway != nil || record.Filtering || record.HasDownHooks() || record.Failed != "" || startupHookEffects) {
		if err := journal.MarkLegacyHook(record); err != nil {
			if link != nil {
				return errors.Join(err, m.suspendGeneration(name, record))
			}
			return err
		}
	}
	checkPostDown := sameNamespace && proposal != nil && record.PostDown != ""
	postDownPaths := routeEndpoints{noLowerBroadcast: m.active[name].noLowerBroadcast}
	if checkPostDown {
		postDownPaths.userspace = proposal.next.driver.executable != nil
		// The replacement can select a different kernel backend or executable.
		// Rollback must recreate the driver that served the previous settings.
		previous := &restartDriver{kind: recordedKind(record)}
		if daemon := m.tunnels[name].daemon; daemon != nil {
			previous.executable, err = daemon.RunningExecutable()
			if err != nil {
				previous = nil
			}
		}
		proposal.running.driver = previous
	}
	hadPreDown := record.PreDown != "" || record.Phase == state.HookDeleting
	if err := m.beforeDelete(journal, record, sameNamespace, configDir); err != nil {
		// The command was never launched without its marker. Keep the journal
		// for retry, but suspend the verified link while teardown is incomplete.
		if link != nil {
			return errors.Join(err, m.suspendGeneration(name, record))
		}
		return err
	}
	if sameNamespace {
		// A peer can roam during PreDown. Merge its final observation before
		// removal so startup checks the new address as well as silent peers.
		if replacement != "" && link != nil && record.Phase == state.HookDeleting && hadPreDown {
			if err := m.saveRecoveredEndpoints(journal, record, link, replacement, mode, proposal); err != nil {
				if proposal != nil && record.Failed == "" && (errors.Is(err, ErrRouteConflict) || errors.Is(err, ErrRestartRejected)) {
					// PreDown completed. Keep its effects and never run it twice.
					// Restore management of this link so a corrected save can retry.
					if saveErr := journal.Save(record, state.HookReady); saveErr != nil {
						return errors.Join(err, saveErr, m.suspendGeneration(name, record))
					}
					tunnel := m.tunnels[name]
					tunnel.record, tunnel.stoppingFilter = record, nil
					tunnel.preDownCompleted = true
					m.tunnels[name] = tunnel
					return m.rejectSettings(name, proposal.running, errors.Join(err, ErrRestartRejected))
				}
				return errors.Join(err, m.suspendGeneration(name, record))
			}
		}
		if link != nil {
			m.trackLink(name, link)
		}
		if err := m.stopLink(name, owner, record); err != nil {
			return err
		}
		m.pendingCleanup[name] = record
		if err := m.afterDelete(journal, record, configDir); err != nil {
			return err
		}
	}
	if record.Failed == "" || (manual && alreadyHeld) {
		if ours, err := journal.OwnsLegacyHook(record); err != nil {
			return err
		} else if ours {
			if err := journal.ClearLegacyHook(); err != nil {
				return err
			}
		}
		if err := journal.Remove(name); err != nil {
			return err
		}
		delete(m.pendingCleanup, name)
		if checkPostDown {
			return m.checkAfterPostDown(journal, record, proposal, postDownPaths)
		}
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
		return errors.Join(hookHold(record), err)
	}
	// All automatic cleanup is complete. Only an explicit restart can clear the hold.
	delete(m.pendingCleanup, name)
	return hookHold(record)
}

// PostDown runs after link removal. Recheck the new interface's prerequisites
// before client renumbering and restore the old settings when they can serve.
func (m *Manager) checkAfterPostDown(j *state.HookJournal, r *state.HookRecord, proposal *preparedRestart, paths routeEndpoints) error {
	s := proposal.next
	if err := m.checkNewLink(r.Name, s.driver.kind); err != nil {
		return err
	}
	if err := m.checkSocketPublication(r, s.driver, false); err != nil {
		return err
	}
	// The old and new generations both need to publish this file before PreUp.
	if err := m.owner.CheckConfigTarget(r.Name); err != nil {
		return err
	}
	if err := s.checkAfterDown(m.sessionContext, r.Name, nil); err != nil {
		return m.restoreAfterPostDown(r, proposal, err)
	}
	if err := m.recheckReplyFamilies(m.sessionContext, &s, false); err != nil {
		return m.restoreAfterPostDown(r, proposal, err)
	}
	if err := s.checkFilterRules(m.sessionContext, r.Name, nil); err != nil {
		return m.restoreAfterPostDown(r, proposal, err)
	}
	if err := proposal.next.checkNewLinkIPv6(); err != nil {
		// Both configurations need a new interface with the same IPv6 setting.
		return err
	}
	hints, err := j.RestoreLearned(r.Name, r.Namespace)
	if err != nil {
		return err
	}
	if s.Hooks.PreUp == "" {
		plan, err := s.routePlan()
		if err != nil {
			return err
		}
		mark, err := plan.checkGateway(m.sessionContext, r.Name, s, 0, nil)
		if err != nil {
			return m.restoreAfterPostDown(r, proposal, err)
		}
		paths.replacementRoutes = plan
		paths.listenPort = int(s.Device.ListenPort)
		paths.firewallMark = int(mark)
		paths.endpoints = s.checkedPoolEndpoints(nil)
		if err := s.checkColdMTU(r.Name, paths, plan); err != nil {
			if errors.Is(err, ErrAutomaticMTU) {
				return m.restoreAfterPostDown(r, proposal, err)
			}
			return err
		}
	}
	upHooks := s.Hooks.PreUp != "" || s.Hooks.PostUp != ""
	paths.endpoints = s.checkedPoolEndpoints(proposal.startupHints(hints))
	if upHooks {
		// An up hook can change policy before the final pool check.
		paths.replacementRoutes = nil
		paths.listenPort, paths.firewallMark = 0, 0
	}
	// The old index can already have been reused. No link is departing now.
	err = checkPoolRoutes(0, s.addresses, paths, upHooks, hookRouteChanges{})
	if err != nil && !errors.Is(err, ErrRouteConflict) {
		return err
	}
	if err == nil {
		// The old socket has been released, including on an unchanged port.
		// A replacement PreUp can complete a deliberate handoff on that port.
		samePort := proposal.next.Device.ListenPort == proposal.running.Device.ListenPort
		if samePort && proposal.next.Hooks.PreUp != "" {
			return nil
		}
		err = CheckListenPort(r.Name, proposal.next.Device.ListenPort)
		if err == nil {
			return nil
		}
		if samePort {
			return err
		}
	}
	return m.restoreAfterPostDown(r, proposal, err)
}

// Both the explicit RPC handoff and an automatic replacement retain the
// prepared passive endpoints. A newer journal or live observation takes priority.
func (p *preparedRestart) startupHints(hints map[string]netip.AddrPort) map[string]netip.AddrPort {
	if hints == nil {
		hints = make(map[string]netip.AddrPort, len(p.learned))
	}
	for key, addr := range p.learned {
		if _, ok := hints[key.String()]; !ok {
			hints[key.String()] = addr
		}
	}
	return hints
}

func (m *Manager) restoreAfterPostDown(r *state.HookRecord, proposal *preparedRestart, cause error) error {
	s := proposal.running
	base := m.configured[r.Name]
	routes, planErr := s.desiredRoutes(base.table, &base.defaults, nil)
	if planErr != nil {
		return errors.Join(cause, planErr)
	}
	// A live save can move sites or change MTU after the old hooks were
	// armed. Restore the actual network with the latest authorized peers.
	table := base.table.spelling(s.RoutingTable, r.Env.Table)
	if table != s.RoutingTable || s.MTU != base.mtu {
		s.RoutingTable, s.MTU, s.Hooks = table, base.mtu, s.hookTemplates
		s.hookConfig, s.downConfig = "", ""
		env := hooks.Environment{Table: table, MTU: base.mtu}
		var err error
		s, err = s.forGeneration(r.Name, base, &env)
		if err != nil {
			return errors.Join(cause, err)
		}
		s.hookConfig = cmp.Or(s.downConfig, s.hookConfig, s.config)
		s.config = proposal.running.config
	} else if s.downConfig != "" && s.RoutingTable == r.Env.Table && s.MTU == r.Env.MTU {
		s.hookConfig = s.downConfig
	}
	// Check the hooks expanded for the serving settings before an unavailable
	// interpreter can leave a newly journaled startup hook incomplete.
	if err := s.checkHookCommands(nil); err != nil {
		return errors.Join(cause, fmt.Errorf("restore serving tunnel: %w", err))
	}
	if s.driver == nil {
		return errors.Join(cause, errors.New("cannot verify the executable of the previous serving tunnel"))
	}
	link, startErr := m.startTunnel(r.Name, base.kind, s, routes, true)
	if startErr != nil {
		return errors.Join(cause, fmt.Errorf("restore serving tunnel: %w", startErr))
	}
	return errors.Join(cause, ErrRestartRejected, link.PendingRoutes)
}

func hookHold(record *state.HookRecord) error {
	return fmt.Errorf("%s for %s. Check the hook's effects and explicitly restart the tunnel: %w", hookFailureMessage(record.Failed), record.Name, ErrHookHold)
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
	if !validName(name) || len(m.active) != 0 || len(m.tunnels) != 0 || len(m.pendingCleanup) != 0 {
		return false
	}
	j, err := m.owner.OpenHookJournal()
	if err != nil {
		return false
	}
	defer j.Release()
	r := j.SoleHeldGeneration()
	if r == nil || !validStoredName(r.Name) {
		return false
	}
	namespace, err := networkNamespace()
	if err != nil || namespace != r.Namespace {
		return false
	}
	if link, err := lookup(name); err != nil || link != nil {
		return false
	}
	if r.Name != name {
		if link, err := lookup(r.Name); err != nil || link != nil {
			return false
		}
	}
	// A rename can leave both the saved and recorded names free.
	link, err := lookupIndex(r.Index)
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
func (m *Manager) linkForTeardown(record *state.HookRecord) (*Status, bool, error) {
	namespace, err := networkNamespace()
	if err != nil || namespace != record.Namespace {
		return nil, false, err
	}
	name := record.Name
	link, err := m.status(name, record)
	if err != nil {
		return nil, false, err
	}
	if link != nil {
		if !link.Owned || link.Kind != recordedKind(record) || !link.hasRecordMarker(record) ||
			(record.Phase != state.HookCreating && link.Index != record.Index) {
			return nil, false, fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
	} else if record.Phase != state.HookCreating {
		byIndex, err := lookupIndex(record.Index)
		if err != nil {
			return nil, false, err
		}
		if byIndex != nil && (record.LinkGroup == 0 || byIndex.hasRecordMarker(record)) {
			return nil, false, fmt.Errorf("recorded interface %s is still present as %s: %w", name, byIndex.Name, ErrForeignLink)
		}
	}
	return link, true, nil
}

func (m *Manager) guardBeforeTeardown(record *state.HookRecord) error {
	if !validName(record.Name) {
		// An iptables guard on a legacy wildcard would affect other links.
		return m.suspendGeneration(record.Name, record)
	}
	ctx, cancel := m.operationContext(m.lifetime(record.Name))
	defer cancel()
	if err := firewall.Guard(ctx, record.Name, !record.Env.DisableIPv6); err != nil {
		return errors.Join(err, m.suspendGeneration(record.Name, record))
	}
	return nil
}

type hookCheckpoint struct {
	from state.HookPhase
	next state.HookRecord
}

// A disk failure can leave either side of the atomic rename on disk. Keep
// the observed outcome until the same manager can make its checkpoint durable.
func (m *Manager) saveHookOutcome(j *state.HookJournal, r *state.HookRecord, phase state.HookPhase) error {
	if err := j.Save(r, phase); err != nil {
		next := *r
		next.Phase = phase
		m.hookOutcomes[r.Name] = hookCheckpoint{from: r.Phase, next: next}
		return err
	}
	return nil
}

// A failed directory sync can publish the in-flight marker before the hook launches.
func (m *Manager) markHook(j *state.HookJournal, r *state.HookRecord, phase state.HookPhase) error {
	if err := j.Save(r, phase); err != nil {
		m.hookOutcomes[r.Name] = hookCheckpoint{from: phase, next: *r}
		return err
	}
	return nil
}

// Only a successful PostUp arms the down hooks. Never replay a command that
// was already in flight when its manager disappeared.
func (m *Manager) beforeDelete(journal *state.HookJournal, record *state.HookRecord, sameNamespace bool, configDir string) error {
	switch record.Phase {
	case state.HookCreating, state.HookHeld, state.HookDeleting:
		return nil
	case state.HookStarting:
		record.PostDown = ""
	case state.HookPreUpDone:
		// PreUp effects may outlive the link, and the down hooks only run after PostUp.
		record.Failed, record.PostDown = "startup after PreUp", ""
	case state.HookPreUp, state.HookPostUp:
		record.Failed, record.PostDown = string(record.Phase), ""
	case state.HookPreDown:
		record.Failed = "PreDown outcome unknown"
	case state.HookPostDown:
		record.Failed, record.PostDown = joinFailure(record.Failed, "PostDown outcome unknown"), ""
	case state.HookReady:
		// A dead userspace daemon removes its TUN in the same namespace.
		// Its recorded firewall rules still need to be withdrawn.
		if sameNamespace && record.PreDown != "" {
			if err := m.markHook(journal, record, state.HookPreDown); err != nil {
				return err
			}
			ctx := m.lifetime(record.Name)
			if ctx.Err() != nil {
				ctx = context.Background()
			}
			if err := m.runHook(ctx, record, record.PreDown, configDir, journal); err != nil {
				if errors.Is(err, hooks.ErrUnconfirmedGroup) {
					return err
				}
				if errors.Is(err, hooks.ErrNotStarted) && !errors.Is(err, hooks.ErrInvalidCommand) {
					return errors.Join(err, m.saveHookOutcome(journal, record, state.HookReady))
				}
				record.Failed = string(record.Phase)
			}
			record.PreDown = ""
			return m.saveHookOutcome(journal, record, state.HookDeleting)
		}
	}
	record.PreDown = ""
	return journal.Save(record, state.HookDeleting)
}

func (m *Manager) afterDelete(journal *state.HookJournal, record *state.HookRecord, configDir string) error {
	name := record.Name
	if record.Gateway != nil {
		if err := record.Gateway.Remove(m.sessionContext, name, func() error { return journal.Save(record, record.Phase) }); err != nil {
			return err
		}
		record.Gateway = nil
		if err := journal.Save(record, record.Phase); err != nil {
			return err
		}
	}
	if record.Filtering {
		if err := m.checkLinkGone(name, "firewall cleanup"); err != nil {
			return err
		}
		if err := releasePostUpGuard(m.sessionContext, journal, record); err != nil {
			return err
		}
		if err := firewall.Remove(m.sessionContext, name, !record.Env.DisableIPv6, record.FilterID); err != nil {
			return err
		}
		record.Filtering = false
		if err := journal.Save(record, record.Phase); err != nil {
			return err
		}
	}
	if record.PostDown == "" {
		return nil
	}
	if err := m.checkLinkGone(name, "PostDown"); err != nil {
		return err
	}
	if err := m.markHook(journal, record, state.HookPostDown); err != nil {
		return err
	}
	if err := m.runHook(context.Background(), record, record.PostDown, configDir, journal); err != nil {
		if errors.Is(err, hooks.ErrUnconfirmedGroup) {
			return err
		}
		if errors.Is(err, hooks.ErrNotStarted) && !errors.Is(err, hooks.ErrInvalidCommand) {
			// A fresh session can safely retry this command after link removal.
			return errors.Join(err, m.saveHookOutcome(journal, record, state.HookDeleting))
		}
		record.Failed = joinFailure(record.Failed, string(record.Phase))
	}
	record.PostDown = ""
	return m.saveHookOutcome(journal, record, state.HookDeleting)
}

func releasePostUpGuard(ctx context.Context, journal *state.HookJournal, record *state.HookRecord) error {
	if !record.PostUpGuard {
		return nil
	}
	if err := firewall.RemovePostUpGuard(ctx, record.Name, !record.Env.DisableIPv6, record.FilterID); err != nil {
		return err
	}
	record.PostUpGuard = false
	return journal.Save(record, record.Phase)
}

// Another process can reuse the interface name between teardown steps.
func (m *Manager) checkLinkGone(name, step string) error {
	link, err := m.status(name, nil)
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
	j, err := m.owner.OpenHookJournal()
	if err != nil {
		return err
	}
	defer j.Release()
	r, err := j.Read(name)
	if err != nil {
		return err
	}
	if r == nil || r.Phase != state.HookHeld {
		legacy, err := j.LegacyHookPending()
		if err != nil {
			return err
		}
		if !legacy {
			return errors.New("interface is not held for hook repair")
		}
	}
	s, err := input.startConfig(name)
	if err != nil {
		return err
	}
	return m.owner.WriteConfig(name, s.config)
}
