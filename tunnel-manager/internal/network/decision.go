package network

import "errors"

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
	update
	withdraw
	restrict
	restrictInvalid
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
	case restrict, restrictInvalid, refresh, restoreRejected, refreshRejected:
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

// A command can produce a prepared ticket, a verified start, or a publication
// receipt. Only the matching stage can advance activation.
type event struct {
	step                   work
	before                 Outcome
	err                    error
	interrupted, cancelled bool
	invalid, readFailed    bool
	unpublished            bool
	prepared               *preparedActivation
	verified               *verifiedActivation
	published              *publishedActivation
}

func (r ReconcileRequest) first(c controller, interrupted bool) work {
	o := c.last
	switch {
	case o.InspectionHold:
		switch r.Intent {
		case restart:
			return inspectJournal
		case revoke:
			return verifyHeld
		case maintain:
			return skipIntent
		default:
			return exportHeld
		}
	case !c.serving:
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
		// Once teardown has unpublished the serving record, only journal
		// recovery can resume a known checkpoint and verify the link.
		if r.Intent == maintain && interrupted {
			return inspectJournal
		}
		// A fresh device read can verify an uncertain original without teardown.
		return restrict
	case r.Intent == restart || r.Intent == boot:
		return replace
	case r.Intent == revoke:
		return withdraw
	case r.Intent == maintain && o.Next == Maintain && len(r.RevokedKeys) == 0:
		return routes
	default:
		return update
	}
}

// decide is pure. c.last is the latest observation, which can describe a
// successful effect even when this command also returned an error.
func (c controller) decide(r ReconcileRequest, e event) (controller, work) {
	next := c.next(r, e)
	switch next {
	case skipIntent:
		c.last.Operation = "idle"
	case routes:
		c.last.Operation = "routes"
	case inspectJournal:
		// A failed journal read cannot prove that the old link is gone.
		c.last = Outcome{Operation: recoverOperation, Generation: Unknown, RestartRequired: true, Next: Recover, SyncPending: c.last.SyncPending}
	}
	if kind := next.input(); e.step == beginIntent || (kind != "" && kind != requestHeld) {
		// A new snapshot is required. Previous access evidence cannot
		// authorize the work that follows this request.
		c.last.AccessConfirmed = false
		c.last.AccessProof = nil
	}
	return c, next
}

// Mutates only the local copy held by decide.
func (c *controller) next(r ReconcileRequest, e event) work {
	o := &c.last
	switch e.step {
	case beginIntent:
		return r.first(*c, e.interrupted)
	case withdraw:
		// Removing access can change routes, but cannot resolve an earlier
		// live failure or complete a pending restart.
		if e.before.SyncPending {
			o.SyncPending = true
			if o.Next == Maintain {
				o.Next = Sync
			}
		}
		// The new grant set recomputes which defaults are still needed.
		// Revoking the last proposed gateway withdraws that proposal.
		if e.before.RestartRequired && !e.before.StagedOnly && e.before.RestartCause != Routing {
			o.RestartRequired, o.StagedOnly = true, false
			if o.RestartCause == "" {
				o.RestartCause = e.before.RestartCause
			}
		}
	case restoreRejected, refreshRejected, refresh:
		// A grant refresh observes the restored link relative to itself.
		// Report the generation and diagnostic relative to the whole intent.
		o.Operation, o.RestartCause = e.before.Operation, e.before.RestartCause
		if e.before.Generation == Restored && o.Generation == Retained {
			o.Generation = Restored
		}
	case confirmStart:
		if e.published != nil && e.published.managed && e.err == nil {
			c.serving = true
		} else if errors.Is(e.err, ErrStaleSnapshot) && o.Operation == recoverOperation {
			o.Operation = e.before.Operation
		} else {
			o.Ready, o.RestartRequired, o.Next = false, true, Recover
		}
	case cold:
		c.repair = e.invalid
	}

	if e.err != nil && o.InspectionHold && e.step != exportHeld {
		c.serving = false
		if e.step != verifyHeld {
			c.hold = e.err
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
	if e.invalid && e.step != cold {
		// Invalid saved settings cannot prevent an independent restriction.
		if e.step == update || e.step == withdraw {
			o.SyncPending = true
			if o.Next == Maintain {
				o.Next = Sync
			}
		}
		return restrictInvalid
	}
	if e.step == replace && e.err != nil && !e.readFailed {
		switch {
		case o.Generation == Retained && !o.Ready:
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
	case publishRecovered:
		if e.published != nil && e.published.managed && r.Intent != revoke {
			c.serving, c.hold = true, nil
			o.RestartRequired, o.SyncPending, o.Next = false, true, Sync
			return update
		}
		return recoverJournal
	case recoverJournal:
		c.serving, c.hold = false, nil
		// A save can invalidate a pending allocation. Finish cleanup and
		// leave a new start to a separate retry.
		if r.Intent != revoke && !(r.Intent == save && e.unpublished) {
			c.repair = false
			return cold
		}
	case restrict:
		if r.Intent == restart || r.Intent == boot || (r.Intent == maintain && o.Generation == Absent) {
			return replace
		}
	case cold, replace, activatePrepared:
		c.serving = false
		if e.prepared != nil {
			return activatePrepared
		}
		if e.verified != nil {
			return confirmStart
		}
	}
	return done
}
