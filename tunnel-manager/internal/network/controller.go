package network

import (
	"errors"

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

// A committed withdrawal can reach stdin immediately before EOF. Preserve
// its targets for shutdown without starting an intent or accepting a reply.
func (m *Manager) RememberWithdrawal(r ReconcileRequest) {
	if r.Resume == nil && len(r.RevokedKeys) != 0 && r.valid() {
		m.generation(r.Name).retire(retiredKeys(r.RevokedKeys))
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
		return r.Cold != nil && r.Cold.valid() && protocol(r.Cold.Kind) && r.Cold.validAddresses(nil)
	case requestReplacement:
		v := r.Replacement
		// An empty list reserves publication for changes to inactive clients alone.
		return v != nil && v.valid() && protocol(v.Kind) &&
			(v.PublishedFingerprint != "") == (v.AddressChanges != nil) && v.validAddresses(v.AddressChanges)
	case requestServing, requestHeld, requestRebuild:
		return r.Serving != nil && r.Serving.complete() && protocol(r.Serving.Kind)
	case requestGrants:
		return r.Grants != nil && r.Grants.complete() && protocol(r.Grants.Kind)
	}
	return false
}

func (v coldProposal) valid() bool {
	return v.complete() && validFingerprint(v.Fingerprint) && v.Fingerprint != v.PublishedFingerprint &&
		(v.PublishedFingerprint == "" || validFingerprint(v.PublishedFingerprint))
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
		if err := m.sessionContext.Err(); err != nil {
			m.pending = nil
			return nil, err
		}
		if p == nil || p.Name != r.Name || p.Intent != r.Intent || r.RevokedKeys != nil || r.Unchanged || p.request.Token != answer.Token || !p.accepts(answer) {
			return nil, ErrInvalidReconcile
		}
		m.pending = nil
	} else {
		if p != nil {
			return nil, ErrInvalidReconcile
		}
		p = &continuation{reconciliation: r.operation(), step: beginIntent, kind: m.generation(r.Name).base.kind}
	}

	c := m.controller(p.Name)
	for {
		e := m.execute(p, answer)
		answer = nil
		var next work
		*c, next = c.decide(p.reconciliation, e)
		if next == done {
			g := m.generation(p.Name)
			// A targeted proof releases just this request. A successful
			// full observation also covers re-enabled or reassigned keys.
			if proof := c.last.AccessProof; proof != nil {
				if proof.Kind == "removed" {
					for key := range p.revoked {
						delete(g.runtime.retired, key)
					}
				} else if c.failure == nil {
					g.runtime.retired = nil
				}
			}
			if device := g.link.device; device != nil {
				device.published.Store(c.serving && !c.last.InspectionHold && !e.unpublished)
			}
			if c.failure != nil {
				return nil, c.failure
			}
			return true, nil
		}
		p.step = next
		if next == confirmStart || next == publishRecovered {
			return p.verified.requestPublication(m, p), nil
		}
		if kind := next.input(); kind != "" {
			return m.requestData(p, dataRequest{Kind: kind}), nil
		}
	}
}

// Include the effects of a failed command. The controller needs the actual
// baseline after teardown or restoration, even if the command returned an error.
func (m *Manager) execute(p *continuation, r *dataResponse) event {
	e := event{step: p.step}
	p.current = &e
	e.err = m.run(p, r)
	p.current = nil
	e.cancelled = m.sessionContext.Err() != nil
	e.prepared, e.verified = p.prepared != nil, p.verified
	g := m.generation(p.Name)
	e.preDownCompleted = g.runtime.preDownCompleted
	e.unpublished = g.runtime.unpublished != nil
	if n := g.base.network; n != nil {
		e.network = &servingNetwork{Port: g.base.port, Device: n.Uplink, IPv4CIDR: n.IPv4CIDR, IPv6CIDR: n.IPv6CIDR}
	}
	return e
}

func (m *Manager) run(p *continuation, r *dataResponse) error {
	name, e := p.Name, p.current
	switch p.step {
	case beginIntent:
		g := m.generation(name)
		// An EOF while waiting for the first settings reply can send
		// this generation directly to shutdown hooks.
		if p.revoked != nil {
			g.retire(p.revoked)
		}
		e.interrupted = g.runtime.record == nil && (g.tracked() || g.checkpoint != nil || g.cleanup != nil)
		return nil
	case skipIntent:
		return nil
	case routes:
		err := m.MaintainRoutes(name)
		e.ready = m.Ready(m.sessionContext, name)
		return err
	case verifyHeld:
		// Revocation can check a held generation without authorizing cleanup.
		check := m.begin(p.reconciliation, recoverOperation, nil)
		err := m.containInterruptedPreDown(m.controller(name).heldError())
		check.finish(&err)
		return err
	case exportHeld:
		if r.Failure != "" {
			return errors.New(r.Failure)
		}
		return m.SaveHeldConfig(name, r.Serving.Settings)
	case inspectJournal:
		return m.recoverPublication(p)
	case publishRecovered, confirmStart:
		a := p.verified
		p.verified = nil
		var err error
		e.published, err = m.acknowledge(name, a, r)
		return err
	case discardStart:
		return m.recoverJournal(p.reconciliation, false)
	case recoverJournal:
		e.discardedProposal = p.unpublished
		p.kind = ""
		return m.recoverJournal(p.reconciliation, p.Intent == restart)
	case activatePrepared:
		return m.resumeActivation(p, r)
	case restoreRejected:
		if r.Grants != nil {
			return m.recoverServing(p.reconciliation, *r.Grants)
		}
		fallthrough
	case restrict, fallbackGrants, refresh, refreshRejected:
		return m.reconcileGrants(p, r)
	}

	if r.Failure != "" {
		e.readFailed, e.invalid = true, r.Invalid
		return errors.New(r.Failure)
	}
	switch p.step {
	case update, withdraw:
		return m.applyServing(p.reconciliation, *r.Serving, p.step)
	case restore:
		return m.recoverServing(p.reconciliation, *r.Serving)
	case replace, cold:
		return m.prepareActivation(p, r)
	}
	return ErrInvalidReconcile
}
