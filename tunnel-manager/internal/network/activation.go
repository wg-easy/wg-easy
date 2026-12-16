package network

import (
	"encoding/hex"
	"errors"
	"fmt"
)

var ErrStaleSnapshot = errors.New("tunnel settings changed during startup. Retry the restart")

// A proposal identifies the source rows and the deterministic allocation.
// A fingerprint is required even if no addresses will change.
type directProposal struct {
	desiredConfig
	Kind        string `json:"kind"`
	Fingerprint string `json:"fingerprint"`
}

type coldProposal struct {
	directProposal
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
	withdraw             desiredConfig
}

func (v coldProposal) snapshot() activationSnapshot {
	withdraw := v.desiredConfig
	withdraw.Clients = []ClientSettings{}
	return activationSnapshot{
		fingerprint: v.Fingerprint, addressPlan: v.AddressPlan,
		publishedFingerprint: v.PublishedFingerprint, withdraw: withdraw,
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
	p.intent.kind = v.Kind
	s := v.startup()
	s.AddressPlan = v.AddressPlan
	warm := r.Replacement != nil
	if warm {
		s.ReplacementClients = r.Replacement.ReplacementClients
	} else if v.AddressPlan == "" && len(v.ReplyFamilies) == 0 {
		link, err := m.StartTunnel(p.name, v.Kind, s)
		if err != nil {
			return err
		}
		return m.verifyStart(p, link, start, v.snapshot())
	} else {
		s.ResolveEndpoints = true
	}

	ticket, err := m.PrepareStart(p.name, v.Kind, warm, p.intent.manual, v.ReplyFamilies, s)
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
		ticket, err = m.PrepareStart(p.name, v.Kind, false, p.intent.manual, v.ReplyFamilies, s)
		if err != nil {
			return err
		}
	}
	p.prepared = &preparedActivation{ticket: ticket, activationSnapshot: v.snapshot()}
	return nil
}

func (p *continuation) acceptsActivation(response *dataResponse) bool {
	op := activate
	if p.verified != nil {
		op = p.verified.operation
	}
	if response.Grants != nil || response.Operation != op {
		return false
	}
	if response.Failure != "" {
		return response.Snapshot == "" && response.Publication == nil
	}
	if p.request.Kind == requestPublish {
		pub := response.Publication
		return pub != nil && response.Snapshot == "" && pub.AddressPlan == p.request.AddressPlan && (pub.Status == "committed" || pub.Status == "stale")
	}
	return response.Publication == nil && validFingerprint(response.Snapshot)
}

func (m *Manager) resumeActivation(p *continuation, response *dataResponse) error {
	a := p.prepared
	p.prepared = nil
	if response.Snapshot != a.fingerprint {
		m.generation(p.name).replacement.clear()
		err := ErrStaleSnapshot
		if response.Failure != "" {
			err = fmt.Errorf("read tunnel settings: %s", response.Failure)
		}
		// Successful teardown left no peers to update. Confirm absence again
		// before reporting that the stale proposal grants no access.
		check := m.begin(p.name, activate, nil)
		check.before = m.controller(p.name).departed
		check.finish(&err)
		return err
	}
	link, err := m.Activate(p.name, p.intent.kind, a.ticket)
	if err != nil {
		return err
	}
	return m.verifyStart(p, link, activate, a.activationSnapshot)
}

type verifiedLink struct {
	*Status
	Request       dataRequest `json:"request"`
	PendingRoutes string      `json:"pendingRoutes,omitempty"`
}

func (m *Manager) verifyStart(p *continuation, link *Status, op Operation, snapshot activationSnapshot) error {
	o := m.Outcome(p.name)
	runtime := &m.generation(p.name).runtime
	// Until acknowledgement, recovery must withdraw unconfirmed grants
	// before running shutdown hooks, even for an unchanged allocation.
	runtime.unpublished = &snapshot
	if o.Operation != op || o.Generation != Started || !o.Ready || !o.AccessConfirmed ||
		link == nil || !link.Owned || !link.Up || link.Name != p.name || link.Kind != p.intent.kind ||
		link.AddressPlan != snapshot.addressPlan {
		return errors.New("could not verify the newly started tunnel")
	}
	a := &verifiedActivation{link: link, operation: op, activationSnapshot: snapshot}
	if link.AddressPlan != "" {
		r := runtime.record
		if r == nil || r.AddressPlan != snapshot.addressPlan || r.AddressProof == "" {
			return errors.New("missing journal proof for the started address plan")
		}
		a.plan = &StartedPlan{AddressPlan: link.AddressPlan, Managed: true, proof: r.AddressProof}
	}
	p.verified = a
	return nil
}

// Only a verified start or a reverified journal entry can ask SQLite to
// publish. A recovery request has no fresh startup status to return.
func (a *verifiedActivation) requestPublication(m *Manager, p *continuation) any {
	request := dataRequest{Kind: requestConfirm}
	if a.plan != nil {
		request.Kind, request.AddressPlan = requestPublish, a.plan.AddressPlan
	}
	if a.operation == recoverOperation {
		request.PublishedFingerprint = a.publishedFingerprint
		return m.requestData(p, request)
	}
	reply := verifiedLink{Status: a.link, Request: m.requestData(p, request)}
	if a.link.PendingRoutes != nil {
		reply.PendingRoutes = a.link.PendingRoutes.Error()
	}
	return reply
}

// Acknowledgement is the only way to promote the verified activation to a
// published network. A stale snapshot leaves recovery responsible for cleanup.
type publishedActivation struct {
	managed bool
}

func (m *Manager) acknowledge(name string, a *verifiedActivation, response *dataResponse) (*publishedActivation, error) {
	if response.Failure != "" {
		// A failed commit leaves the journal proof and the serving link intact.
		return nil, fmt.Errorf("confirm tunnel startup: %s", response.Failure)
	}
	if a.plan != nil {
		if response.Publication.Status == "committed" {
			if err := m.consumePublication(name, a.plan); err != nil {
				return nil, err
			}
			return &publishedActivation{managed: a.plan.Managed}, nil
		}
	} else if response.Snapshot == a.fingerprint {
		m.generation(name).runtime.unpublished = nil
		return &publishedActivation{managed: true}, nil
	}
	if a.operation == recoverOperation {
		return nil, nil
	}
	return nil, errors.Join(ErrStaleSnapshot, m.Recover(name, false))
}
