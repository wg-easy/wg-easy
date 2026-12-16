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
	kind := p.request.Kind
	var operation Operation
	switch kind {
	case requestSnapshot:
		operation = activate
	case requestConfirm, requestPublish:
		operation = p.verified.operation
	}
	if r.Operation != operation {
		return false
	}
	if r.Failure != "" {
		return !r.Invalid || kind == requestCold || kind == requestReplacement || kind == requestServing || kind == requestRebuild
	}
	protocol := func(k string) bool { return vpn.ValidKind(k) && (p.kind == "" || p.kind == k) }
	switch kind {
	case requestSnapshot, requestConfirm:
		return validFingerprint(r.Snapshot)
	case requestPublish:
		pub := r.Publication
		return pub != nil && pub.AddressPlan == p.request.AddressPlan && (pub.Status == "committed" || pub.Status == "stale")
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

// Reconcile runs immediate commands until one needs fresh application data.
// The single-use token pins that command and intent across the SQLite read.
func (m *Manager) Reconcile(r ReconcileRequest) (any, error) {
	if !r.valid() {
		return nil, ErrInvalidReconcile
	}
	p := m.pending
	answer := r.Resume
	if answer != nil {
		if p == nil || p.Name != r.Name || p.Intent != r.Intent || r.RevokedKeys != nil || r.Unchanged || p.request.Token != answer.Token || !p.accepts(answer) {
			return nil, ErrInvalidReconcile
		}
		m.pending = nil
	} else {
		if p != nil {
			return nil, ErrInvalidReconcile
		}
		p = &continuation{ReconcileRequest: r, step: beginIntent, kind: m.generation(r.Name).base.kind}
	}

	c := m.controller(p.Name)
	for {
		e := event{step: p.step, before: c.last}
		e.err = m.execute(p, answer, &e)
		e.cancelled = m.sessionContext.Err() != nil
		e.prepared, e.verified = p.prepared, p.verified
		answer = nil
		var next work
		*c, next = c.decide(p.ReconcileRequest, e)
		if next == done {
			return m.result(p, e)
		}
		p.step = next
		if e.err != nil {
			p.rejection = e.err
		}
		if next == confirmStart || next == publishRecovered {
			return p.verified.requestPublication(m, p), nil
		}
		if kind := next.input(); kind != "" {
			return m.requestData(p, dataRequest{Kind: kind}), nil
		}
	}
}

func (m *Manager) execute(p *continuation, r *dataResponse, e *event) error {
	name := p.Name
	switch p.step {
	case beginIntent:
		g := m.generation(name)
		e.interrupted = g.runtime.record == nil && (g.tracked() || g.checkpoint != nil || g.cleanup != nil)
		return nil
	case skipIntent:
		return nil
	case routes:
		return m.MaintainRoutes(name)
	case verifyHeld:
		// Revocation can check a held generation without authorizing cleanup.
		check := m.begin(name, recoverOperation, nil)
		check.revoked = retiredKeys(p.RevokedKeys)
		err := m.heldError(name)
		check.finish(&err)
		return err
	case exportHeld:
		if p.rejection == nil {
			p.rejection = m.heldError(name)
		}
		if r.Serving != nil {
			if err := m.SaveHeldConfig(name, r.Serving.startup()); err != nil {
				return fmt.Errorf("%w\nexport held settings: %v", p.rejection, err)
			}
		}
		return p.rejection
	case inspectJournal:
		return m.recoverPublication(p)
	case publishRecovered, confirmStart:
		a := p.verified
		p.verified = nil
		var err error
		e.published, err = m.acknowledge(name, a, r)
		return err
	case recoverJournal:
		e.unpublished = p.unpublished
		p.kind = ""
		return m.Recover(name, p.Intent == restart, p.RevokedKeys...)
	case activatePrepared:
		return m.resumeActivation(p, r)
	case restrict, restrictInvalid, refresh:
		return m.reconcileGrants(p, r)
	case restoreRejected, refreshRejected:
		return m.reconcileRejected(p, r)
	}

	if r.Failure != "" {
		e.readFailed, e.invalid = true, r.Invalid
		return errors.New(r.Failure)
	}
	switch p.step {
	case update:
		return m.applyServing(name, *r.Serving, p.RevokedKeys)
	case restore:
		return m.RecoverServing(name, r.Serving.startup())
	case cold, replace:
		return m.prepareActivation(p, r)
	}
	return ErrInvalidReconcile
}

func (m *Manager) heldError(name string) error {
	if err := m.controller(name).hold; err != nil {
		return err
	}
	return ErrHookHold
}

// Report the original operation after any required follow-up observation.
func (m *Manager) result(p *continuation, e event) (any, error) {
	switch e.step {
	case update, restore:
		return updateResult(e.err)
	case restrictInvalid:
		return nil, errors.Join(p.rejection, e.err)
	case refresh:
		if e.err != nil {
			return nil, errors.Join(p.rejection, e.err)
		}
		return updateResult(p.rejection)
	case replace:
		if e.err != nil && !e.readFailed {
			p.rejection = e.err
			return nil, m.restartRejection(p)
		}
	case restoreRejected, refreshRejected:
		if e.err == nil {
			return nil, m.restartRejection(p)
		}
	}
	if e.err != nil {
		return nil, e.err
	}
	return true, nil
}

// Only the restart notice is a successful live save. A joined failure also
// reports independent live work to retry on the same generation.
func updateResult(err error) (any, error) {
	if OnlyPendingRestart(err) {
		return struct {
			RestartReason string `json:"restartReason"`
		}{err.Error()}, nil
	}
	return true, err
}
