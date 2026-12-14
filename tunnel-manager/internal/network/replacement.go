package network

import (
	"errors"
	"fmt"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
)

// A start plan carries the exact peer, driver and route inputs to be used by
// both admission and activation. Only a new start can carry an address plan.
type startPlan struct {
	next        tunnelConfig
	routes      *routePlan
	replacing   bool
	addressPlan string
}

// Restoration and live rebuilds carry only the serving settings.
func servingPlan(s tunnelConfig, routes *routePlan) startPlan {
	return startPlan{next: s, routes: routes, replacing: true}
}

type preparedRestart struct {
	Ticket  string
	running tunnelConfig
	startPlan
}

// A warm proposal is tied to the serving link until journaled teardown
// completes. Only then can its ticket be spent. An interrupted attempt is
// recovered from the journal, never by replaying the in-memory proposal.
type replacementPhase uint8

const (
	idle replacementPhase = iota
	preparing
	awaitingActivation
)

type replacement struct {
	phase    replacementPhase
	proposal *preparedRestart
}

func (r *replacement) clear() { *r = replacement{phase: idle} }

func (r *replacement) prepare(proposal *preparedRestart) {
	*r = replacement{phase: preparing, proposal: proposal}
}

// Only an interrupted preparation may resume. A recovery request explicitly
// abandons any pending activation from a previous SQLite snapshot.
func (r *replacement) resume() *preparedRestart {
	if r.phase == preparing {
		return r.proposal
	}
	r.clear()
	return nil
}

func (r *replacement) stage(proposal *preparedRestart) {
	*r = replacement{phase: awaitingActivation, proposal: proposal}
}

func (r *replacement) activate(kind, ticket string) (startPlan, error) {
	a := r.proposal
	if r.phase != awaitingActivation || ticket == "" || ticket != a.Ticket || kind != a.next.driver.kind {
		return startPlan{}, errors.New("stale tunnel startup ticket")
	}
	r.clear()
	return a.startPlan, nil
}

// PrepareStart runs the checks and any down hooks before the caller
// re-reads SQLite. An empty ticket requests fresh cold preparation.
func (m *Manager) PrepareStart(name, kind string, warm, manual bool, families []string, input Startup) (string, error) {
	if !validName(name) {
		return "", errInvalidName
	}
	g := m.generation(name)
	g.replacement.clear()
	if warm {
		if g.base.kind != "" && g.base.kind != kind {
			return "", errors.New("tunnel protocol changed during restart")
		}
		before := g.link.device
		proposal, err := m.PrepareRestart(name, families, input)
		if err == nil {
			err = m.recover(name, manual, proposal)
		}
		if err != nil {
			return "", m.replacementFailure(name, before, err)
		}
		if proposal == nil {
			return "", nil
		}
	} else if err := m.CheckStart(name, kind, families, input); err != nil {
		return "", err
	}
	attempt := m.generation(name).replacement
	if attempt.phase != awaitingActivation {
		return "", errors.New("tunnel preparation was interrupted")
	}
	return attempt.proposal.Ticket, nil
}

func (m *Manager) Activate(name, kind, ticket string) (*Status, error) {
	plan, err := m.generation(name).replacement.activate(kind, ticket)
	if err != nil {
		return nil, err
	}
	return m.executeStart(name, kind, plan)
}

// A rejected restart can retain the original link or restore the previous
// settings on a different link. Both can have the same name and index.
type ReplacementError struct {
	Outcome string
	cause   error
}

func (e *ReplacementError) Error() string { return e.cause.Error() }
func (e *ReplacementError) Unwrap() error { return e.cause }

func (m *Manager) replacementFailure(name string, before *peerDevice, cause error) error {
	outcome := "recovery"
	if link, err := m.activeLink(name); err == nil && link.Up && m.generation(name).runtime.record != nil {
		outcome = "retained"
		if before != m.generation(name).link.device {
			outcome = "restored"
		}
	}
	return &ReplacementError{Outcome: outcome, cause: cause}
}

// Manual restarts, live rebuilds and interrupted teardowns all recheck the
// serving generation here before starting (or resuming) its down hooks.
func (m *Manager) admitReplacement(r *state.HookRecord, plan *startPlan) error {
	if err := m.checkRestart(r, plan); err != nil {
		return err
	}
	return m.rememberLearned(r, plan.routes.learned)
}

type StartedPlan struct {
	AddressPlan string `json:"addressPlan"`
	Managed     bool   `json:"managed"`
}

func (m *Manager) confirmAddressPlan(j *state.HookJournal, r *state.HookRecord, plan string) error {
	link, err := m.activeLink(r.Name)
	if err != nil {
		return err
	}
	if !link.Up || link.Index != r.Index || !link.hasRecordMarker(r) {
		return fmt.Errorf("replacement %s is not serving", r.Name)
	}
	r.AddressPlan = plan
	return j.Save(r, state.HookReady)
}

// StartedPlan runs before recovery can remove a previous manager's link.
// A journal alone cannot authorize a SQLite write after a lost reply.
func (m *Manager) StartedPlan(name string) (*StartedPlan, error) {
	if !validName(name) {
		return nil, errInvalidName
	}
	if _, err := m.owner.Claim(); err != nil {
		return nil, err
	}
	j, err := m.owner.OpenHookJournal()
	if errors.Is(err, hooks.ErrUnconfirmedGroup) {
		// Recover handles suspension and explicit hook acknowledgement.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer j.Release()
	r, err := j.Read(name)
	if err != nil || r == nil || r.AddressPlan == "" {
		return nil, err
	}
	if r.Phase != state.HookReady || r.PostUpGuard || r.Failed != "" || r.LinkGroup == 0 {
		return nil, nil
	}
	link, _, err := m.linkForTeardown(r)
	if errors.Is(err, ErrForeignLink) {
		return nil, nil
	}
	if err != nil || link == nil || !link.Up {
		return nil, err
	}
	managed := m.generation(name).runtime.record != nil
	if managed && !m.Ready(m.sessionContext, name) {
		return nil, nil
	}
	if !managed {
		// In particular, verify a surviving daemon's private socket against
		// its published alias. Recover handles an unresponsive generation.
		if _, err := m.recoveredStats(m.sessionContext, r); err != nil {
			return nil, nil
		}
	}
	return &StartedPlan{AddressPlan: r.AddressPlan, Managed: managed}, nil
}
