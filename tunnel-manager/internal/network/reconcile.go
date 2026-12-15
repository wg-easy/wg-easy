package network

import (
	"crypto/rand"
	"errors"
	"fmt"
)

// Restart admission runs on the lifecycle worker. Keep the application's
// intent across observations, including an explicit inspection acknowledgement.
type restartIntent struct {
	kind   string
	manual bool
}

type restartStep uint8

const (
	restartRequested restartStep = iota
	checkProposal
	checkServing
	releaseServing
	restartPrepared
)

type restartFacts struct {
	completed     restartStep
	servingKind   string
	proposal      *preparedRestart
	link          *Status
	sameNamespace bool
	err           error
}

// Admission is not authority to discard the serving record. A failed
// observation must leave it available for a non-disruptive maintenance read.
func (intent restartIntent) next(f restartFacts) (restartStep, error) {
	if f.err != nil {
		return 0, f.err
	}
	switch f.completed {
	case restartRequested:
		if f.servingKind != "" && f.servingKind != intent.kind {
			return 0, errors.New("tunnel protocol changed during restart")
		}
		return checkProposal, nil
	case checkProposal:
		if f.proposal == nil {
			// No managed generation. Resolve any interrupted journal first.
			return releaseServing, nil
		}
		return checkServing, nil
	case checkServing:
		if !f.sameNamespace || f.link == nil || !f.link.Owned || f.link.Kind != intent.kind {
			return 0, ErrForeignLink
		}
		return releaseServing, nil
	case releaseServing:
		return restartPrepared, nil
	default:
		return 0, errors.New("invalid restart transition")
	}
}

// The executor owns host reads and mutations. Keep the actual teardown
// checks too: an earlier observation cannot authorize a later deletion.
func (m *Manager) reconcileRestart(name string, intent restartIntent, families []string, input Startup) (*preparedRestart, error) {
	g := m.generation(name)
	facts := restartFacts{servingKind: g.base.kind}
	for {
		step, err := intent.next(facts)
		if err != nil {
			if facts.completed == checkServing {
				g.replacement.clear()
			}
			return nil, err
		}
		switch step {
		case checkProposal:
			facts.proposal, facts.err = m.PrepareRestart(name, families, input)
		case checkServing:
			facts.link, facts.sameNamespace, facts.err = m.linkForTeardown(g.runtime.record)
			facts.proposal.refreshGrants = true
		case releaseServing:
			facts.err = m.recover(name, intent.manual, facts.proposal)
		case restartPrepared:
			return facts.proposal, nil
		}
		facts.completed = step
	}
}

// ReconcileRequest starts a lifecycle intent or answers a single data request.
// The worker returns to the dispatcher while the application reads SQLite.
type ReconcileRequest struct {
	Name        string        `json:"name"`
	Intent      Intent        `json:"intent"`
	RevokedKeys []string      `json:"revokedKeys"`
	Unchanged   bool          `json:"unchanged"`
	Resume      *dataResponse `json:"resume"`
}

type restartProposal struct {
	coldProposal

	ReplacementClients []ClientSettings `json:"replacementClients"`
}

type grantSettings struct {
	desiredConfig
	Kind         string             `json:"kind"`
	ExportFields map[int]PeerExport `json:"exportFields"`
}

type dataResponse struct {
	Cold        *coldProposal    `json:"cold"`
	Replacement *restartProposal `json:"replacement"`
	Serving     *savedSettings   `json:"serving"`
	Invalid     bool             `json:"invalid"`

	Publication *publicationResult `json:"publication"`
	Operation   Operation          `json:"operation"`
	Snapshot    string             `json:"snapshot"`
	Token       string             `json:"token"`
	Grants      *grantSettings     `json:"grants"`
	Failure     string             `json:"failure"`
}

// These wire tags stay independent of the controller's internal work.
type requestKind string

const (
	requestCold        requestKind = "cold"
	requestReplacement requestKind = "replacement"
	requestServing     requestKind = "serving"
	requestRebuild     requestKind = "rebuild"
	requestHeld        requestKind = "held"
	requestGrants      requestKind = "grants"
	requestSnapshot    requestKind = "snapshot"
	requestConfirm     requestKind = "confirm"
	requestPublish     requestKind = "publish"
)

type dataRequest struct {
	PublishedFingerprint string      `json:"publishedFingerprint,omitempty"`
	AddressPlan          string      `json:"addressPlan,omitempty"`
	Kind                 requestKind `json:"kind"`
	Token                string      `json:"token"`
}

type continuation struct {
	command ReconcileRequest
	step    work

	publishedFingerprint string
	unpublished          bool
	prepared             *preparedActivation
	verified             *verifiedActivation
	request              dataRequest
	name                 string
	intent               restartIntent
	rejection            error
}

var ErrInvalidReconcile = errors.New("invalid or stale tunnel reconciliation request")

func (m *Manager) AwaitingResponse() bool { return m.pending != nil }

func (s desiredConfig) complete() bool {
	return s.Device != nil && s.Network != nil && s.Firewall != nil && s.Firewall.Enabled != nil && s.Clients != nil && s.RoutingTable != ""
}

func (m *Manager) afterRejection(p *continuation) (any, error) {
	o := m.Outcome(p.name)
	if !o.InspectionHold && (o.Generation == Retained && !o.Ready || o.Generation == Absent && o.RestorePending) {
		p.step = rejected
		return m.requestData(p, requestGrants), nil
	}
	return nil, m.restartRejection(p)
}

// A fresh token binds the reply to this attempt and this particular request.
// The pre-hook snapshot cannot prove current grants while the worker waits.
func (m *Manager) requestData(p *continuation, kind requestKind) dataRequest {
	p.request = dataRequest{Kind: kind, Token: rand.Text()}
	m.pending = p
	if p.verified == nil && kind != requestHeld {
		m.controller(p.name).last.AccessConfirmed = false
	}
	return p.request
}

func (m *Manager) refreshGrants(name string, response *dataResponse) error {
	check := m.begin(name, access, nil)
	grants := response.Grants
	var err error
	switch {
	case grants == nil:
		err = fmt.Errorf("%w: %s", ErrAccessPending, response.Failure)
	case check.observe() != Retained:
		// SQLite was released while the hook ran, and the worker released
		// the host while awaiting SQLite. Reverify before the first write.
		err = errors.Join(ErrAccessPending, ErrForeignLink)
	default:
		return m.applyAccess(name, accessUpdate{grantSettings: *grants})
	}
	check.finish(&err)
	return err
}
