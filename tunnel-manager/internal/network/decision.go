package network

import (
	"errors"
	"fmt"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
)

// Each command either needs one specific SQLite answer or runs immediately.
// Only decide schedules the next command, including after a failed effect.
type work uint8

const (
	beginIntent work = iota
	done
	skipIntent
	routes
	verifyHeld
	exportHeld
	inspectJournal
	publishRecovered
	recoverJournal
	cold
	replace
	activatePrepared
	confirmStart
	discardStart
	update
	withdraw
	restrict
	fallbackGrants
	restore
	refresh
	restoreRejected
	refreshRejected
)

// Only verified activations construct publication requests.
func (step work) input() requestKind {
	switch step {
	case exportHeld:
		return requestHeld
	case restrict, fallbackGrants, refresh, restoreRejected, refreshRejected:
		return requestGrants
	case cold:
		return requestCold
	case replace:
		return requestReplacement
	case update, withdraw:
		return requestServing
	case restore:
		return requestRebuild
	case activatePrepared:
		return requestSnapshot
	}
	return ""
}

// A command can produce a prepared plan, a verified start, or a publication
// receipt. Only the matching stage can advance activation.
type event struct {
	step                          work
	observations                  []observation
	err                           error
	interrupted, cancelled, ready bool
	invalid, readFailed           bool
	transportPending              *bool // Nil until the serving driver checked this proposal.
	discardedProposal             bool  // Journal recovery began with a pending allocation.
	unpublished, preDownCompleted bool
	network                       *servingNetwork
	prepared                      bool
	verified                      *verifiedActivation
	published                     *publishedActivation
}

func (r reconciliation) first(c controller, interrupted bool) work {
	o := c.last
	switch {
	case o.InspectionHold:
		if r.revoked != nil {
			return verifyHeld
		}
		switch r.Intent {
		case restart:
			return inspectJournal
		case maintain:
			return skipIntent
		default:
			return exportHeld
		}
	case !c.serving || (r.Intent == maintain && o.Next == Recover && interrupted):
		// Pending removals invalidate the grants behind a publication proof.
		// Retire that generation before asking SQLite for any new snapshot.
		if r.revoked != nil {
			return recoverJournal
		}
		if c.repair && r.Intent == maintain {
			return skipIntent
		}
		return inspectJournal
	case r.Unchanged && o.Next == Maintain:
		return skipIntent
	case o.Next == Rebuild || o.Next == Recover:
		if r.Intent == save || r.Intent == revoke {
			return restrict
		}
		if o.Next == Rebuild {
			if r.Intent == restart {
				return replace
			}
			return restore
		}
		// A fresh device read can verify an uncertain original without teardown.
		return restrict
	case r.Intent == restart || r.Intent == boot:
		return replace
	case r.Intent == revoke:
		return withdraw
	case r.Intent == maintain && o.Next == Maintain && r.revoked == nil:
		return routes
	default:
		return update
	}
}

// decide is pure. c.last is the latest observation, which can describe a
// successful effect even when this command also returned an error.
func (c controller) decide(r reconciliation, e event) (controller, work) {
	if e.step == beginIntent {
		c.report, c.failure, c.last.Terminal = Report{}, nil, nil
	}
	before := c.last
	for _, f := range e.observations {
		c.last = c.last.observed(f)
	}
	// The link and journal match the proposal. A fresh start also needs
	// physical readiness and exact grants from this command's device read.
	if a := e.verified; a != nil && e.step != inspectJournal && e.err == nil {
		if len(e.observations) == 0 || c.last.Operation != a.operation || c.last.Generation != Started || !c.last.Ready || !c.last.AccessConfirmed {
			e.err = errors.New("could not verify the newly started tunnel")
		}
	}
	c.recordResult(e)
	next := c.next(r, e, before)
	c.report.follow(next)
	switch next {
	case done:
		c.complete(e)
	case skipIntent:
		c.last.Operation = "idle"
	case routes:
		c.last.Operation = "routes"
	case inspectJournal:
		// A failed journal read cannot prove that the old link is gone.
		c.last = Outcome{Operation: recoverOperation, Generation: Unknown, RestartRequired: true, Next: Recover, SyncPending: c.last.SyncPending}
	}
	c.last.Intent = r.Intent
	if kind := next.input(); e.step == beginIntent || (kind != "" && kind != requestHeld) {
		// A new snapshot is required. Previous access evidence cannot
		// authorize the work that follows this request.
		c.last.AccessConfirmed = false
		c.last.AccessProof = nil
	}
	return c, next
}

// Mutates only the local copy held by decide.
func (c *controller) next(r reconciliation, e event, before Outcome) work {
	o := &c.last
	// A grant-only read can omit a reassigned key until the application
	// receives the removal proof, even with no routes left to update.
	if r.revoked != nil && e.step.input() == requestGrants && o.Generation.survived() {
		o.requestSync()
	}
	// A prepared plan can still leave restoration pending. Keep the
	// previous baseline until a replacement has actually started.
	if e.prepared || e.step == activatePrepared {
		c.serving = o.RestorePending
	}
	switch e.step {
	case beginIntent:
		return r.first(*c, e.interrupted)
	case routes:
		o.Ready = e.ready
	case verifyHeld:
		// Maintenance can retire a pending removal without exporting settings
		// or acknowledging the independent hook failure.
		if r.Intent == maintain {
			if o.AccessConfirmed {
				c.failure = nil
			}
			return done
		}
	case update:
		if e.transportPending != nil {
			c.transportPending = *e.transportPending
		}
	case restore:
		// A successful rebuild reapplies the previous transport. Only a
		// compatible live write or a published start can resolve a reset.
		if c.transportPending {
			o.RestartRequired, o.StagedOnly = true, false
			if o.RestartCause == "" {
				o.RestartCause = Transport
			}
			if e.err == nil || OnlyPendingRestart(e.err) {
				c.failure = withTransportReset(e.err)
			}
		}
	case withdraw:
		if c.transportPending && (e.err == nil || OnlyPendingRestart(e.err)) {
			c.failure = withTransportReset(e.err)
			o.RestartRequired, o.StagedOnly = true, false
			o.RestartCause = RestartCauseFor(c.failure)
		}
		// Removing access can change routes, but cannot resolve an earlier
		// live failure or complete a pending restart.
		if before.SyncPending {
			o.requestSync()
		}
		// The new grant set recomputes which defaults are still needed.
		// Revoking the last proposed gateway withdraws that proposal.
		if before.RestartRequired && !before.StagedOnly && before.RestartCause != Routing {
			o.RestartRequired, o.StagedOnly = true, false
			if o.RestartCause == "" {
				o.RestartCause = before.RestartCause
			}
		}
	case restoreRejected, refreshRejected, refresh:
		// A grant refresh observes the restored link relative to itself.
		// Report the generation and diagnostic relative to the whole intent.
		o.Operation, o.RestartCause = before.Operation, before.RestartCause
		if before.Generation == Restored && o.Generation == Retained {
			o.Generation = Restored
		}
	case inspectJournal:
		if e.published == nil {
			break
		}
		o.Generation = Retained
		fallthrough
	case confirmStart, publishRecovered:
		if e.err == nil && e.published != nil && e.published.managed && r.Intent != revoke {
			c.serving, c.hold = true, nil
			c.transportPending, c.defaultsPending = false, false
			c.report.State = "published"
			if routes := e.published.pendingRoutes; routes != nil {
				c.report.PendingRoutes = routes.Error()
			}
			if e.step != confirmStart {
				// Managed acknowledgement rechecked the live generation.
				// The next settings read can fail independently of readiness.
				o.Ready, o.RestartRequired, o.SyncPending, o.Next = true, false, true, Sync
				return update
			}
			return done
		}
		o.Ready, o.RestartRequired, o.Next = false, true, Recover
		if e.err == nil {
			if e.step == publishRecovered {
				return recoverJournal
			}
			// A stale reply differs from a failed transaction. The grants
			// must be withdrawn before cleanup of the discarded start.
			c.failure = ErrStaleSnapshot
			return discardStart
		}
	case discardStart:
		o.Operation = before.Operation
	case cold:
		c.repair = e.invalid
	}

	if e.err != nil && o.InspectionHold && e.step != exportHeld {
		c.serving = false
		if e.step != verifyHeld {
			c.hold = c.failure
		}
		if !e.cancelled {
			return exportHeld
		}
		return done
	}
	if e.err != nil && (e.step == activatePrepared || e.step == cold) && o.Generation == Started {
		// Creation succeeded but verification failed. Treat the generation
		// as unpublished until the next journal inspection.
		o.Ready, o.RestartRequired, o.Next = false, true, Recover
		return done
	}
	if e.readFailed && e.step != cold {
		if e.step == update || e.step == withdraw {
			o.requestSync()
		}
		// A temporary read error is just as dangerous as invalid settings
		// when a key is being retired. Obtain independent access evidence.
		if e.invalid || r.revoked != nil {
			return fallbackGrants
		}
	}
	// A rebuild can resume the same shutdown hooks as an explicit restart.
	// A retry of an existing restoration cannot reject a new proposal.
	rebuilding := e.step == restore && !before.RestorePending
	if (e.step == replace || rebuilding) && e.err != nil && !e.readFailed {
		switch {
		case o.Generation == Retained && (!o.Ready || errors.Is(e.err, ErrStaleSnapshot)):
			return refreshRejected
		case o.Generation == Absent && o.RestorePending:
			return restoreRejected
		}
	}
	// A route failure does not undo successful restoration hooks. Their
	// effects may have changed SQLite, even on an already rejected restart.
	if o.Generation == Restored && !o.InspectionHold && !e.cancelled && !e.readFailed {
		switch e.step {
		case restore:
			return refresh
		case restoreRejected:
			return refreshRejected
		}
	}
	if e.err != nil {
		return done
	}

	switch e.step {
	case inspectJournal:
		if e.verified != nil && e.verified.plan != nil {
			if e.verified.plan.Managed {
				o.Generation = Retained
			}
			return publishRecovered
		}
		return recoverJournal
	case recoverJournal:
		c.serving, c.hold = false, nil
		// Only a terminal proof can release retired keys for a new client.
		// A cold snapshot in this intent would still reject their transfer.
		if r.revoked != nil {
			if o.AccessConfirmed {
				c.repair = false
			}
			return done
		}
		// A save can invalidate a pending allocation. Finish cleanup and
		// leave a new start to a separate retry.
		if !(r.Intent == save && e.discardedProposal) {
			c.repair = false
			return cold
		}
	case restrict:
		// A departed serving link can prove removal just like journal
		// recovery. Return that proof before requesting a replacement.
		if r.revoked != nil {
			return done
		}
		if r.Intent == save && o.Generation == Retained && o.Next != Rebuild {
			return update
		}
		if r.Intent == restart || r.Intent == boot || (r.Intent == maintain && o.Generation == Absent) {
			return replace
		}
	case cold, replace, activatePrepared:
		if e.prepared {
			return activatePrepared
		}
		if e.verified != nil {
			return confirmStart
		}
	}
	return done
}

func (o *Outcome) requestSync() {
	o.SyncPending = true
	if o.Next == Maintain {
		o.Next = Sync
	}
}

func (c controller) heldError() error {
	if c.hold != nil {
		return c.hold
	}
	return ErrHookHold
}

// A follow-up can add a diagnostic without replacing the original failure.
// Keep the original error classification when restoration or a grant read fails.
func (c *controller) recordResult(e event) {
	switch e.step {
	case exportHeld:
		if c.failure == nil {
			c.failure = c.heldError()
		}
		if e.err != nil {
			c.failure = fmt.Errorf("%w\nexport held settings: %v", c.failure, e.err)
		}
	case refreshRejected, restoreRejected:
		if e.preDownCompleted && c.last.Generation == Retained {
			c.failure = fmt.Errorf("%w\nPreDown completed. The retained tunnel is unready. Correct the problem and restart the interface.", c.failure)
		}
		if e.err != nil {
			c.failure = fmt.Errorf("%w\n%v", c.failure, e.err)
		}
	case discardStart, fallbackGrants, refresh:
		if e.err != nil {
			c.failure = errors.Join(c.failure, e.err)
		}
	default:
		c.failure = e.err
	}
}

// Carry pending work across observations. A failed operation can leave a
// verified generation or grant change, including during recovery.
func (o Outcome) observed(f observation) Outcome {
	o.Operation, o.Generation, o.Ready = f.operation, f.generation, f.ready
	o.AccessConfirmed, o.AccessProof, o.RestorePending = f.confirmed, f.proof, f.restorePending
	o.RestartCause = RestartCauseFor(f.err)
	switch {
	case o.Operation == start || o.Operation == activate:
		o.StagedOnly = false
		o.RestartRequired = o.Generation != Started
		if o.Generation == Started && f.err == nil {
			o.SyncPending = f.pendingRoutes
		}
	case o.Operation == prepare || o.Operation == recoverOperation || f.restoring:
		o.StagedOnly = f.staged && (o.Generation.survived() || o.RestorePending) && !f.preDownCompleted && (!o.RestartRequired || o.StagedOnly)
		o.RestartRequired = true
		_, failedLive := errors.AsType[liveUpdateFailure](f.err)
		o.SyncPending = o.SyncPending || failedLive || o.Generation == Restored && f.pendingRoutes
	case o.Operation == apply || o.Operation == rebuild:
		pending := o.RestartCause != ""
		o.RestartRequired = f.staged || pending || f.preDownCompleted
		o.StagedOnly = f.staged && !pending && !f.preDownCompleted
		o.SyncPending = f.retryLive || !o.Generation.survived() || (f.err != nil && !OnlyPendingRestart(f.err))
	case o.Operation == access:
		if f.staged && !o.RestartRequired {
			o.RestartRequired, o.StagedOnly = true, true
		}
		o.SyncPending = o.SyncPending || f.retryLive || f.err != nil
	}
	o.SyncPending = o.SyncPending || errors.Is(f.err, ErrAccessPending) || errors.Is(f.err, ErrRebuildRequired)
	if f.err == nil && (o.Operation == recoverOperation || o.Operation == prepare) {
		o.InspectionHold = false
	}
	o.InspectionHold = o.InspectionHold || errors.Is(f.err, ErrHookHold) || errors.Is(f.err, hooks.ErrUnconfirmedGroup)
	switch {
	case o.InspectionHold:
		o.Next = Hold
	case o.RestorePending || f.rebuild:
		o.Next = Rebuild
	case !o.Generation.survived():
		o.Next = Recover
	case o.SyncPending:
		o.Next = Sync
	default:
		o.Next = Maintain
	}
	return o
}
