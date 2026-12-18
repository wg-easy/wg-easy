package network

import (
	"errors"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Check the journal before running any hooks or deleting the link that can
// prove activation. No previous session's token can authorize this retry.
func (m *Manager) recoverPublication(p *continuation) error {
	r, err := m.publicationRecord(p.Name)
	if err != nil {
		return err
	}
	// A new worker can inherit a proof, while a managed generation can
	// still owe withdrawal after its proof has been invalidated.
	a := m.generation(p.Name).runtime.unpublished
	p.unpublished = a != nil || (r != nil && (r.Unpublished || r.AddressPlan != ""))
	if r == nil || r.AddressPlan == "" {
		return nil
	}
	plan, err := m.livePlan(r)
	if err != nil {
		return err
	}
	if plan != nil {
		p.verified = &verifiedActivation{operation: recoverOperation, plan: plan}
		// Only the creator can recognize a commit whose reply was lost.
		if plan.Managed && a != nil && a.fingerprint == plan.AddressPlan {
			p.verified.publishedFingerprint = a.publishedFingerprint
		}
	}
	return nil
}

func hasUnpublishedGrants(r *state.HookRecord) bool {
	return r.AddressPlan != "" || (r.Unpublished && r.Phase == state.HookReady)
}

// Before a discarded generation's shutdown hooks, require an empty peer
// observation on that exact device. Suspension contains a failed withdrawal
// but does not prove removal, even when the link is already down.
func (x *teardown) withdrawUnpublished() error {
	r, m := x.record, x.m
	if !x.sameNamespace || !hasUnpublishedGrants(r) {
		return nil
	}
	if x.link != nil {
		if err := m.withdrawRecordedPeers(r); err != nil {
			return err
		}
	}
	if r.HasDownHooks() {
		return x.journal.WithdrawDownPeers(r.Name)
	}
	return nil
}

func (m *Manager) withdrawRecordedPeers(r *state.HookRecord) error {
	// A previous worker may have died before publishing its runtime record.
	// Pin the control to the journaled generation on both sides of the write.
	// Reserve time to suspend the link if the device does not respond.
	ctx, cancel := shutdown.Share(m.sessionContext, m.cleanupContext, 2)
	defer cancel()
	stats, _, err := withRecordedDevice(ctx, m, r, func(control vpn.Control) (*vpn.DeviceStats, error) {
		device, err := control.Open(ctx, r.Name)
		if err != nil {
			return nil, err
		}
		defer device.Release()
		if err := device.ApplyPeerAccess([]vpn.Peer{}, nil, true); err != nil {
			return nil, err
		}
		return control.Stats(ctx, r.Name)
	})
	if err == nil && len(stats.Peers) == 0 {
		return nil
	}
	return errors.Join(ErrAccessPending, err, m.suspendPeerAccess(r.Name, r))
}

// VerifyPublication is a read on the serialized lifecycle worker. SQLite
// calls it inside the write transaction, after checking the final rows.
func (m *Manager) VerifyPublication(name, token string) (string, error) {
	p := m.pending
	if p == nil || p.Name != name || p.request.Kind != requestPublish || p.request.Token != token {
		return "", ErrInvalidReconcile
	}
	plan, err := m.StartedPlan(name)
	if err != nil {
		return "", err
	}
	if plan == nil || *plan != *p.verified.plan {
		return "", ErrStaleSnapshot
	}
	return plan.AddressPlan, nil
}

// Consume the proof durably before acknowledging publication. A later edit
// can recreate the original source snapshot without authorizing a replay.
func (m *Manager) consumePublication(name string, plan *StartedPlan) error {
	j, err := m.owner.OpenHookJournal(m.sessionContext)
	if err != nil {
		return err
	}
	defer j.Release()
	r, err := j.Read(name)
	if err != nil {
		return err
	}
	if r == nil {
		return ErrStaleSnapshot
	}
	live, err := m.livePlan(r)
	if err != nil {
		return err
	}
	if live == nil || *live != *plan {
		return ErrStaleSnapshot
	}
	r.AddressPlan, r.AddressProof, r.Gateways, r.Unpublished = "", "", nil, false
	if err := j.Save(r, state.HookReady); err != nil {
		return err
	}
	if plan.Managed {
		runtime := &m.generation(name).runtime
		runtime.unpublished = nil
		*runtime.record = *r
	}
	return nil
}
