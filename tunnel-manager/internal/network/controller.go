package network

import (
	"errors"
	"fmt"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

type Intent string

const (
	boot     Intent = "boot"
	save     Intent = "save"
	revoke   Intent = "revoke"
	restart  Intent = "restart"
	maintain Intent = "maintain"
)

type work uint8

const (
	done work = iota
	recoverJournal
	cold
	replace
	update
	restrict
	restore
	refresh
	rejected
	routes
	exportHeld
	verifyHeld
)

// The last verified outcome belongs to the interface across requests.
// A decision has no host side effects and never relies on error text.
func (r ReconcileRequest) first(c controller, interrupted bool) work {
	o := c.last
	switch {
	case o.InspectionHold:
		switch r.Intent {
		case restart:
			return recoverJournal
		case revoke:
			return verifyHeld
		case maintain:
			return done
		default:
			return exportHeld
		}
	case !c.serving:
		if c.repair && r.Intent == maintain {
			return done
		}
		return recoverJournal
	case r.Unchanged && o.Next == Maintain:
		return done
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
			return recoverJournal
		}
		// A fresh device read can verify an uncertain original without teardown.
		return restrict
	case r.Intent == restart || r.Intent == boot:
		return replace
	case r.Intent == maintain && o.Next == Maintain && len(r.RevokedKeys) == 0:
		return routes
	default:
		return update
	}
}

func (r ReconcileRequest) after(step work, o Outcome, unpublished bool) work {
	switch step {
	case recoverJournal:
		if r.Intent == revoke {
			return done
		}
		if o.Next == Sync {
			return update
		}
		// An edit can invalidate a pending allocation. Withdraw its grants and
		// finish cleanup, but only a separate retry may start another network.
		if r.Intent == save && unpublished {
			return done
		}
		return cold
	case restrict:
		if r.Intent == restart || r.Intent == boot || (r.Intent == maintain && o.Generation == Absent) {
			return replace
		}
	case restore:
		if o.Generation == Restored {
			return refresh
		}
	}
	return done
}

func (r ReconcileRequest) valid() bool {
	if !validName(r.Name) {
		return false
	}
	switch r.Intent {
	case save, boot, restart:
		return r.RevokedKeys == nil && (!r.Unchanged || r.Intent == save)
	case revoke:
		return !r.Unchanged && (r.Resume != nil || len(r.RevokedKeys) > 0)
	case maintain:
		return !r.Unchanged
	default:
		return false
	}
}

// Validate every field, including the answer's authority, before consuming
// the token. Only the original intent can authorize an inspection acknowledgement.
func (p *continuation) accepts(r *dataResponse) bool {
	count := 0
	for _, present := range []bool{r.Grants != nil, r.Cold != nil, r.Replacement != nil, r.Serving != nil, r.Failure != "", r.Snapshot != "", r.Publication != nil} {
		if present {
			count++
		}
	}
	if count != 1 || (r.Invalid && r.Failure == "") {
		return false
	}
	if p.verified != nil || p.prepared != nil {
		return !r.Invalid && r.Cold == nil && r.Serving == nil && r.Replacement == nil && p.acceptsActivation(r)
	}
	if r.Operation != "" {
		return false
	}
	kind := p.request.Kind
	if r.Failure != "" {
		return !r.Invalid || kind == requestCold || kind == requestReplacement || kind == requestServing || kind == requestRebuild
	}
	protocol := func(k string) bool { return vpn.ValidKind(k) && (p.intent.kind == "" || p.intent.kind == k) }
	switch kind {
	case requestCold:
		return r.Cold != nil && r.Cold.valid() && protocol(r.Cold.Kind)
	case requestReplacement:
		v := r.Replacement
		return v != nil && v.valid() && protocol(v.Kind) && (v.AddressPlan != "") == (v.ReplacementClients != nil)
	case requestServing, requestHeld, requestRebuild:
		return r.Serving != nil && r.Serving.complete() && protocol(r.Serving.Kind)
	case requestGrants:
		return r.Grants != nil && r.Grants.complete() && protocol(r.Grants.Kind)
	}
	return false
}

func (v coldProposal) valid() bool {
	return v.complete() && validPlan(v.Fingerprint, v.AddressPlan, v.PublishedFingerprint)
}

func (m *Manager) Reconcile(r ReconcileRequest) (any, error) {
	if !r.valid() {
		return nil, ErrInvalidReconcile
	}
	if answer := r.Resume; answer != nil {
		p := m.pending
		if p == nil || p.name != r.Name || p.command.Intent != r.Intent || r.RevokedKeys != nil || r.Unchanged || p.request.Token != answer.Token || !p.accepts(answer) {
			return nil, ErrInvalidReconcile
		}
		m.pending = nil
		result, err := m.answer(p, answer)
		return m.advance(p, result, err)
	}
	if m.pending != nil {
		return nil, ErrInvalidReconcile
	}
	c := m.controller(r.Name)
	g := m.generation(r.Name)
	interrupted := g.runtime.record == nil && (g.tracked() || g.checkpoint != nil || g.cleanup != nil)
	p := &continuation{name: r.Name, command: r, step: r.first(*c, interrupted)}
	p.intent = restartIntent{kind: g.base.kind, manual: r.Intent == restart}
	if p.step == recoverJournal {
		result, err := m.recoverPublication(p)
		return m.advance(p, result, err)
	}
	return m.execute(p)
}

func (m *Manager) execute(p *continuation) (any, error) {
	c := m.controller(p.name)
	switch p.step {
	case done:
		c.last.Operation = "idle"
		return true, nil
	case routes:
		c.last.Operation = "routes"
		return true, m.MaintainRoutes(p.name)
	case verifyHeld:
		// Do not attempt cleanup or acknowledge a held command for a revocation.
		check := m.begin(p.name, recoverOperation, nil)
		check.revoked = retiredKeys(p.command.RevokedKeys)
		err := c.hold
		if err == nil {
			err = ErrHookHold
		}
		check.finish(&err)
		p.rejection = err
		p.step = exportHeld
		fallthrough
	case exportHeld:
		if p.rejection == nil {
			p.rejection = c.hold
		}
		if p.rejection == nil {
			p.rejection = ErrHookHold
		}
		return m.requestData(p, requestHeld), nil
	case restrict, refresh:
		return m.requestData(p, requestGrants), nil
	case cold:
		c.repair = false
		return m.requestData(p, requestCold), nil
	case replace:
		return m.requestData(p, requestReplacement), nil
	case update:
		return m.requestData(p, requestServing), nil
	case restore:
		return m.requestData(p, requestRebuild), nil
	}
	return nil, ErrInvalidReconcile
}

// Yield after each effect that needs fresh application data. Never retain a
// SQLite transaction or block the serialized worker awaiting the next reply.
func (m *Manager) advance(p *continuation, result any, err error) (any, error) {
	if m.pending != nil || errors.Is(err, ErrInvalidReconcile) {
		return result, err
	}
	c := m.controller(p.name)
	if err != nil {
		if c.last.InspectionHold && p.step != exportHeld {
			c.serving = false
			c.hold = err
			if m.sessionContext.Err() != nil {
				return nil, err
			}
			p.step, p.rejection = exportHeld, err
			p.verified, p.prepared = nil, nil
			return m.execute(p)
		}
		return nil, err
	}
	if p.step == cold || p.step == replace {
		c.serving = true
	}
	if p.step == recoverJournal {
		c.serving = c.last.Next == Sync
		c.hold = nil
		p.verified = nil
		p.intent.kind = ""
	}
	next := p.command.after(p.step, c.last, p.unpublished)
	if next == done {
		return result, nil
	}
	p.step = next
	return m.execute(p)
}

func (m *Manager) answer(p *continuation, r *dataResponse) (any, error) {
	name := p.name
	c := m.controller(name)
	switch {
	case p.step == recoverJournal:
		return m.finishRecovery(p, r)
	case p.verified != nil:
		return m.finishActivation(p, r)
	case p.prepared != nil:
		return m.resumeActivation(p, r)
	case p.step == exportHeld:
		if r.Serving != nil {
			if err := m.SaveHeldConfig(name, r.Serving.startup()); err != nil {
				return nil, fmt.Errorf("%w\nexport held settings: %v", p.rejection, err)
			}
		}
		return nil, p.rejection
	case p.request.Kind == requestGrants:
		return m.grantsAnswer(p, r)
	case r.Failure != "":
		err := errors.New(r.Failure)
		if p.step == cold {
			c.repair = r.Invalid
		} else if r.Invalid {
			// Invalid saved settings cannot prevent an independent restriction.
			p.rejection = err
			return m.requestData(p, requestGrants), nil
		}
		return nil, err
	}
	switch p.step {
	case update:
		s := r.Serving
		return UpdateResult(m.applyServing(name, servingUpdate{savedSettings: *s, RevokedKeys: p.command.RevokedKeys}))
	case restore:
		err := m.RecoverServing(name, r.Serving.startup())
		// A route failure does not undo successful restoration hooks. Read
		// their current grants before returning the original diagnostic.
		if c.last.Generation == Restored && !c.last.InspectionHold && m.sessionContext.Err() == nil {
			p.rejection = err
			return true, nil
		}
		return UpdateResult(err)
	case cold, replace:
		v := r.Cold
		if r.Replacement != nil {
			v = &r.Replacement.coldProposal
		}
		p.intent.kind = v.Kind
		p.publishedFingerprint = v.PublishedFingerprint
		s := v.startup()
		s.AddressPlan = v.AddressPlan
		if r.Replacement != nil {
			s.ReplacementClients = r.Replacement.ReplacementClients
		} else if v.AddressPlan == "" && len(v.ReplyFamilies) == 0 {
			link, err := m.StartTunnel(name, v.Kind, s)
			if err != nil {
				return nil, err
			}
			return m.verifyStart(p, link, start, v.Fingerprint, v.desiredConfig)
		} else {
			s.ResolveEndpoints = true
		}
		return m.prepareActivation(p, s, v.ReplyFamilies, v.Fingerprint, p.step == replace)
	}
	return nil, ErrInvalidReconcile
}

func (m *Manager) grantsAnswer(p *continuation, r *dataResponse) (any, error) {
	name := p.name
	c := m.controller(name)
	if p.step == rejected {
		return m.resumeGrants(name, p, r)
	}
	if p.step == refresh {
		cause := c.last.RestartCause
		err := m.refreshGrants(name, r)
		c.last.Operation, c.last.RestartCause = rebuild, cause
		if c.last.Generation == Retained {
			c.last.Generation = Restored
		}
		if err != nil {
			return nil, errors.Join(p.rejection, err)
		}
		return UpdateResult(p.rejection)
	}
	var err error
	if r.Grants == nil {
		err = fmt.Errorf("%w: %s", ErrAccessPending, r.Failure)
		check := m.begin(name, access, nil)
		check.finish(&err)
	} else {
		err = m.applyAccess(name, accessUpdate{grantSettings: *r.Grants, RevokedKeys: p.command.RevokedKeys})
	}
	if p.rejection != nil {
		if p.step == update {
			c.last.SyncPending, c.syncPending = true, true
			if c.last.Next == Maintain {
				c.last.Next = Sync
			}
		}
		return nil, errors.Join(p.rejection, err)
	}
	return true, err
}
