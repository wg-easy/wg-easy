package network

import (
	"errors"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
)

// Check the journal before running any hooks or deleting the link that can
// prove activation. No previous session's token can authorize this retry.
func (m *Manager) recoverPublication(p *continuation) error {
	plan, err := m.StartedPlan(p.Name)
	if err != nil {
		return err
	}
	// A new worker can inherit a proof, while a managed generation can
	// still owe withdrawal after its proof has been invalidated.
	a := m.generation(p.Name).runtime.unpublished
	p.unpublished = plan != nil || a != nil
	if plan != nil {
		p.verified = &verifiedActivation{operation: recoverOperation, plan: plan}
		// Only the creator can recognize a commit whose reply was lost.
		if plan.Managed && a != nil && a.fingerprint == plan.AddressPlan {
			p.verified.publishedFingerprint = a.publishedFingerprint
		}
	}
	return nil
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
	if err = m.applyAccess(name, grantSnapshot{desiredConfig: a.withdraw}, nil); err == nil {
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
func (m *Manager) consumePublication(name string, plan *StartedPlan) error {
	j, err := m.owner.OpenHookJournal()
	if err != nil {
		return err
	}
	defer j.Release()
	r, err := j.Read(name)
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
		runtime := &m.generation(name).runtime
		runtime.unpublished = nil
		runtime.record.AddressPlan, runtime.record.AddressProof, runtime.record.Gateways = "", "", nil
	}
	return nil
}
