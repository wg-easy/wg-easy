package network

import (
	"encoding/hex"
	"errors"
	"fmt"
)

var ErrStaleSnapshot = errors.New("tunnel settings changed during startup. Retry the restart")

// A proposal identifies the source rows and the deterministic allocation.
// A fingerprint is required even if no addresses will change.
type coldProposal struct {
	savedSettings
	Fingerprint          string   `json:"fingerprint"`
	ReplyFamilies        []string `json:"replyFamilies"`
	AddressPlan          string   `json:"addressPlan"`
	PublishedFingerprint string   `json:"publishedFingerprint"`
}

// Keep the source, allocation and expected post-commit fingerprint together
// across both snapshot reads. Withdrawal never reuses a saved peer grant.
type activationSnapshot struct {
	fingerprint          string
	addressPlan          string
	publishedFingerprint string
}

func (v coldProposal) snapshot() activationSnapshot {
	return activationSnapshot{
		fingerprint: v.Fingerprint, addressPlan: v.AddressPlan,
		publishedFingerprint: v.PublishedFingerprint,
	}
}

type preparedActivation struct {
	activationSnapshot
	ticket string
}

// The private ticket never leaves the worker. Only the result of a verified
// activation can request publication of the corresponding address plan.
type verifiedActivation struct {
	activationSnapshot
	link      *Status
	plan      *StartedPlan
	operation Operation
}

type publicationResult struct {
	AddressPlan string `json:"addressPlan"`
	Status      string `json:"status"`
}

func validFingerprint(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validPlan(id, addressPlan, published string) bool {
	return validFingerprint(id) && (addressPlan == "" || addressPlan == id) &&
		(published == "" || addressPlan != "" && validFingerprint(published))
}

// A cold start without an allocation or routed reply checks needs no
// preparation. Every other start must spend a ticket against a fresh snapshot.
func (m *Manager) prepareActivation(p *continuation, r *dataResponse) error {
	v := r.Cold
	if r.Replacement != nil {
		v = &r.Replacement.coldProposal
	}
	p.kind = v.Kind
	s := v.startup()
	s.AddressPlan = v.AddressPlan
	warm := r.Replacement != nil
	if warm {
		s.ReplacementClients = r.Replacement.ReplacementClients
	} else if v.AddressPlan == "" && len(v.ReplyFamilies) == 0 {
		link, err := m.startTunnel(p.reconciliation, v.Kind, s)
		if err != nil {
			return err
		}
		return m.verifyStart(p, link, start, v.snapshot())
	} else {
		s.ResolveEndpoints = true
	}

	ticket, err := m.prepareStart(p.reconciliation, v.Kind, warm, v.ReplyFamilies, s)
	if err != nil {
		return err
	}
	if warm && ticket == "" {
		// Only an interrupted journal remained. Its cleanup may have run down
		// hooks. Prepare against the proposed clients on the resulting host.
		if s.ReplacementClients != nil {
			s.Clients, s.ReplacementClients = s.ReplacementClients, nil
		}
		s.ResolveEndpoints = true
		ticket, err = m.prepareStart(p.reconciliation, v.Kind, false, v.ReplyFamilies, s)
		if err != nil {
			return err
		}
	}
	p.prepared = &preparedActivation{ticket: ticket, activationSnapshot: v.snapshot()}
	return nil
}

func (m *Manager) resumeActivation(p *continuation, response *dataResponse) error {
	a := p.prepared
	p.prepared = nil
	if response.Snapshot != a.fingerprint {
		m.generation(p.Name).replacement.clear()
		err := ErrStaleSnapshot
		if response.Failure != "" {
			err = fmt.Errorf("read tunnel settings: %s", response.Failure)
		}
		// Successful teardown left no peers to update. Confirm absence again
		// before reporting that the stale proposal grants no access.
		check := m.begin(p.reconciliation, activate, nil)
		check.before = m.controller(p.Name).departed
		check.finish(&err)
		return err
	}
	link, err := m.activate(p.reconciliation, p.kind, a.ticket)
	if err != nil {
		return err
	}
	return m.verifyStart(p, link, activate, a.activationSnapshot)
}

type verifiedLink struct {
	*Status
	Request dataRequest `json:"request"`
}

func (m *Manager) verifyStart(p *continuation, link *Status, op Operation, snapshot activationSnapshot) error {
	runtime := &m.generation(p.Name).runtime
	// Until acknowledgement, recovery must withdraw unconfirmed grants
	// before running shutdown hooks, even for an unchanged allocation.
	runtime.unpublished = &snapshot
	if link == nil || !link.Owned || !link.Up || link.Name != p.Name || link.Kind != p.kind ||
		link.AddressPlan != snapshot.addressPlan {
		return errors.New("could not verify the newly started tunnel")
	}
	a := &verifiedActivation{link: link, operation: op, activationSnapshot: snapshot}
	r := runtime.record
	if r == nil || r.AddressPlan != snapshot.addressPlan || r.AddressProof == "" {
		return errors.New("missing journal proof for the started tunnel")
	}
	a.plan = &StartedPlan{AddressPlan: link.AddressPlan, Managed: true, proof: r.AddressProof, grantsExpireAt: r.GrantsExpireAt}
	p.verified = a
	return nil
}

// Only a verified start or a reverified journal entry can ask SQLite to
// publish. A recovery request has no fresh startup status to return.
func (a *verifiedActivation) requestPublication(m *Manager, p *continuation) any {
	request := dataRequest{Kind: requestConfirm}
	if a.plan.AddressPlan != "" {
		request.Kind, request.AddressPlan = requestPublish, a.plan.AddressPlan
	}
	if a.operation == recoverOperation {
		request.PublishedFingerprint = a.publishedFingerprint
		return m.requestData(p, request)
	}
	return verifiedLink{Status: a.link, Request: m.requestData(p, request)}
}

// Acknowledgement is the only way to promote the verified activation to a
// published network. A stale snapshot leaves recovery responsible for cleanup.
type publishedActivation struct {
	managed       bool
	pendingRoutes error
}

func (m *Manager) acknowledge(name string, a *verifiedActivation, response *dataResponse) (*publishedActivation, error) {
	if response.Failure != "" {
		err := fmt.Errorf("confirm tunnel startup: %s", response.Failure)
		// A renumber has a guarded, recoverable proof. A failed ordinary
		// confirmation cannot be replayed and hooks may have revoked access.
		if a.plan.AddressPlan == "" && a.plan.Managed {
			m.setReady(name, false)
			return nil, errors.Join(err, m.suspendPeerAccess(name, m.generation(name).runtime.record))
		}
		return nil, err
	}
	if a.plan.AddressPlan != "" {
		if response.Publication.Status != "committed" {
			return nil, nil
		}
	} else if response.Snapshot != a.fingerprint {
		return nil, nil
	}
	if grantsExpired(a.plan.grantsExpireAt) {
		return nil, nil
	}
	err := m.consumePublication(name, a)
	if grantsExpired(a.plan.grantsExpireAt) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	receipt := &publishedActivation{managed: a.plan.Managed}
	if a.link != nil {
		receipt.pendingRoutes = a.link.PendingRoutes
	}
	return receipt, nil
}
