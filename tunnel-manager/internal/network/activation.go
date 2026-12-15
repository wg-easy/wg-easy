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

type preparedActivation struct {
	ticket      string
	fingerprint string
	withdraw    desiredConfig
}

// The private ticket never leaves the worker. Only the result of a verified
// activation can request publication of the corresponding address plan.
type verifiedActivation struct {
	plan                 *StartedPlan
	publishedFingerprint string
	operation            Operation
	fingerprint          string
	withdraw             desiredConfig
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

func (m *Manager) prepareActivation(p *continuation, s Startup, families []string, id string, warm bool) (any, error) {
	if !validPlan(id, s.AddressPlan, p.publishedFingerprint) {
		return nil, ErrInvalidReconcile
	}
	ticket, err := m.PrepareStart(p.name, p.intent.kind, warm, p.intent.manual, families, s)
	if err != nil {
		if !warm {
			return nil, err
		}
		p.rejection = err
		return m.afterRejection(p)
	}
	if ticket == "" {
		// A warm request found only an interrupted journal. Its cleanup may
		// have run down hooks. Prepare against the proposed clients now.
		if s.ReplacementClients != nil {
			s.Clients, s.ReplacementClients = s.ReplacementClients, nil
		}
		s.ResolveEndpoints = true
		return m.prepareActivation(p, s, families, id, false)
	}
	m.controller(p.name).serving = false
	p.prepared = &preparedActivation{ticket: ticket, fingerprint: id, withdraw: s.desired()}
	return m.requestData(p, requestSnapshot), nil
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

func (m *Manager) resumeActivation(p *continuation, response *dataResponse) (any, error) {
	a := p.prepared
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
		return nil, err
	}
	link, err := m.Activate(p.name, p.intent.kind, a.ticket)
	if err != nil {
		return nil, err
	}
	p.prepared = nil
	return m.verifyStart(p, link, activate, a.fingerprint, a.withdraw)
}

type verifiedLink struct {
	*Status
	Request       dataRequest `json:"request"`
	PendingRoutes string      `json:"pendingRoutes,omitempty"`
}

func (m *Manager) verifyStart(p *continuation, link *Status, op Operation, id string, withdraw desiredConfig) (any, error) {
	o := m.Outcome(p.name)
	if o.Operation != op || o.Generation != Started || !o.Ready || !o.AccessConfirmed ||
		link == nil || !link.Owned || !link.Up || link.Name != p.name || link.Kind != p.intent.kind ||
		link.AddressPlan != "" && link.AddressPlan != id {
		return nil, errors.New("could not verify the newly started tunnel")
	}
	withdraw.Clients = []ClientSettings{}
	p.verified = &verifiedActivation{operation: op, fingerprint: id, withdraw: withdraw}
	kind := requestConfirm
	if link.AddressPlan != "" {
		kind = requestPublish
		p.verified.publishedFingerprint = p.publishedFingerprint
		runtime := &m.generation(p.name).runtime
		p.verified.plan = &StartedPlan{AddressPlan: link.AddressPlan, Managed: true, proof: runtime.record.AddressProof}
		runtime.unpublished = p.verified
	}
	m.requestData(p, kind)
	p.request.AddressPlan = link.AddressPlan
	reply := verifiedLink{Status: link, Request: p.request}
	if link.PendingRoutes != nil {
		reply.PendingRoutes = link.PendingRoutes.Error()
	}
	return reply, nil
}

func (m *Manager) finishActivation(p *continuation, response *dataResponse) (any, error) {
	a := p.verified
	c := m.controller(p.name)
	if response.Failure != "" {
		// A failed commit leaves the journal proof and the serving link intact.
		// Recovery must reverify both before another publication attempt.
		c.last.Ready, c.last.RestartRequired, c.last.Next = false, true, Recover
		return nil, fmt.Errorf("confirm tunnel startup: %s", response.Failure)
	}
	if response.Publication != nil && response.Publication.Status == "committed" {
		if err := m.consumePublication(p); err != nil {
			c.last.Ready, c.last.RestartRequired, c.last.Next = false, true, Recover
			return nil, err
		}
		return true, nil
	}
	if response.Snapshot == a.fingerprint {
		return true, nil
	}
	// The newly started generation no longer matches the saved grants. Retire
	// all its peers before a potentially slow shutdown hook can observe them.
	// A stale start without renumbering needs the same withdrawal on retry.
	m.generation(p.name).runtime.unpublished = a
	recoveryErr := m.Recover(p.name, false)
	c.last.Operation = a.operation
	return nil, errors.Join(ErrStaleSnapshot, recoveryErr)
}
