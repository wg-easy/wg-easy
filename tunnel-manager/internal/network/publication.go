package network

import (
	"errors"
	"fmt"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
)

// Check the journal before running any hooks or deleting the link that can
// prove activation. No previous session's token can authorize this retry.
func (m *Manager) recoverPublication(p *continuation) (any, error) {
	m.controller(p.name).last = Outcome{Operation: recoverOperation, Generation: Unknown, RestartRequired: true, Next: Recover}
	plan, err := m.StartedPlan(p.name)
	if err != nil {
		return nil, err
	}
	// A new worker can inherit a proof, while a managed generation can
	// still owe withdrawal after its proof has been invalidated.
	p.unpublished = plan != nil || m.generation(p.name).runtime.unpublished != nil
	if plan == nil {
		return m.recoverAfterPublication(p)
	}
	if plan.Managed {
		m.controller(p.name).last.Generation = Retained
	}
	p.verified = &verifiedActivation{operation: recoverOperation, plan: plan}
	m.requestData(p, requestPublish)
	p.request.AddressPlan = plan.AddressPlan
	// A commit can reach SQLite while the acknowledgement never reaches us.
	// Only the creator can resume that generation without tearing it down.
	if a := m.generation(p.name).runtime.unpublished; plan.Managed && a != nil && a.fingerprint == plan.AddressPlan {
		p.request.PublishedFingerprint = a.publishedFingerprint
	}
	return p.request, nil
}

func (m *Manager) finishRecovery(p *continuation, response *dataResponse) (any, error) {
	if response.Failure != "" {
		return nil, fmt.Errorf("confirm tunnel startup: %s", response.Failure)
	}
	if response.Publication.Status == "stale" {
		return m.recoverAfterPublication(p)
	}
	if err := m.consumePublication(p); err != nil {
		return nil, err
	}
	if p.verified.plan.Managed && p.command.Intent != revoke {
		c := m.controller(p.name)
		c.last.RestartRequired, c.last.SyncPending, c.last.Next = false, true, Sync
		return "sync", nil
	}
	return m.recoverAfterPublication(p)
}

func (m *Manager) recoverAfterPublication(p *continuation) (any, error) {
	return true, m.Recover(p.name, p.intent.manual, p.command.RevokedKeys...)
}

// Before a discarded generation's shutdown hooks, require an empty peer
// observation on that exact device. Suspension contains a failed withdrawal
// but does not prove removal, even when the link is already down.
func (m *Manager) withdrawUnpublished(name string) error {
	runtime := &m.generation(name).runtime
	a, r := runtime.unpublished, runtime.record
	if a == nil || r == nil {
		return nil
	}
	link, same, err := m.linkForTeardown(r)
	if err != nil {
		return err
	}
	if !same {
		return ErrForeignLink
	}
	if link == nil {
		return nil
	}
	if err = m.withdrawAccess(name, a.withdraw); err == nil {
		stats, readErr := m.deviceStats(name)
		if readErr == nil && len(stats.Peers) == 0 {
			return nil
		}
		err = readErr
	}
	m.setReady(name, false)
	return errors.Join(ErrAccessPending, err, m.suspendPeerAccess(name, r))
}

// Consume the proof durably before acknowledging publication. A later edit
// can recreate the original source snapshot without authorizing a replay.
func (m *Manager) consumePublication(p *continuation) error {
	plan := p.verified.plan
	j, err := m.owner.OpenHookJournal()
	if err != nil {
		return err
	}
	defer j.Release()
	r, err := j.Read(p.name)
	if err != nil {
		return err
	}
	if r == nil || r.Phase != state.HookReady || r.AddressPlan != plan.AddressPlan || r.AddressProof != plan.proof {
		return ErrStaleSnapshot
	}
	r.AddressPlan, r.AddressProof, r.Gateways = "", "", nil
	if err := j.Save(r, state.HookReady); err != nil {
		return err
	}
	if plan.Managed {
		runtime := &m.generation(p.name).runtime
		runtime.unpublished = nil
		runtime.record.AddressPlan, runtime.record.AddressProof, runtime.record.Gateways = "", "", nil
	}
	return nil
}
