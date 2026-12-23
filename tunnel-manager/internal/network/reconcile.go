package network

import (
	"crypto/rand"
	"errors"
	"fmt"
)

// ReconcileRequest starts a lifecycle intent or answers a single data request.
// The worker returns to the dispatcher while the application reads SQLite.
type ReconcileRequest struct {
	Name        string        `json:"name"`
	Intent      Intent        `json:"intent"`
	RevokedKeys []string      `json:"revokedKeys"`
	Unchanged   bool          `json:"unchanged"`
	Resume      *dataResponse `json:"resume"`
}

// A reconciliation owns the original intent through all SQLite reads. The
// scheduler and every host attempt share the same canonical removal targets.
// A new snapshot can change grants, never which keys must stay absent.
type reconciliation struct {
	Name      string
	Intent    Intent
	Unchanged bool
	revoked   removalTargets
	current   *event // Receives host observations only while this command runs.
}

func (r ReconcileRequest) operation() reconciliation {
	return reconciliation{Name: r.Name, Intent: r.Intent, Unchanged: r.Unchanged, revoked: retiredKeys(r.RevokedKeys)}
}

// A live save and a grant read share the same peer fields. Only a startup
// proposal can authorize renumbering.
type savedSettings struct {
	Settings
	Kind string `json:"kind"`
}

type restartProposal struct {
	coldProposal

	AddressChanges []AddressChange `json:"addressChanges"`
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
	Grants      *savedSettings     `json:"grants"`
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
	reconciliation
	step work

	unpublished bool
	prepared    *preparedActivation
	verified    *verifiedActivation
	request     dataRequest
	kind        string
}

var ErrInvalidReconcile = errors.New("invalid or stale tunnel reconciliation request")

func (m *Manager) AwaitingResponse() bool { return m.pending != nil }

func (s Settings) complete() bool {
	return s.Device != nil && s.Network != nil && s.Firewall != nil && s.Firewall.Enabled != nil && s.Clients != nil && s.RoutingTable != ""
}

// A fresh token binds the reply to this attempt and this particular request.
// The pre-hook snapshot cannot prove current grants while the worker waits.
func (m *Manager) requestData(p *continuation, request dataRequest) dataRequest {
	request.Token = rand.Text()
	p.request = request
	m.pending = p
	return request
}

func (m *Manager) reconcileGrants(p *continuation, response *dataResponse) error {
	grants := response.Grants
	check := m.begin(p.reconciliation, access, nil)
	var err error
	switch {
	case grants == nil:
		err = fmt.Errorf("%w: %s", ErrAccessPending, response.Failure)
	case p.step != restrict && p.step != fallbackGrants && check.observe() != Retained:
		// SQLite was released while the hook ran, and the worker released
		// the host while awaiting SQLite. Reverify before the first write.
		err = errors.Join(ErrAccessPending, ErrForeignLink)
	default:
		return m.applyAccess(p.reconciliation, *grants)
	}
	check.finish(&err)
	return err
}
