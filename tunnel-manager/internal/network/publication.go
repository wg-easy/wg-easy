package network

import (
	"errors"
	"reflect"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Check the journal before running any hooks or deleting the link that can
// prove activation. No previous session's token can authorize this retry.
func (m *Manager) recoverPublication(p *continuation) error {
	j, err := m.publicationJournal(p.Name)
	if err != nil || j == nil {
		p.unpublished = m.generation(p.Name).runtime.unpublished != nil
		return err
	}
	defer j.Release()
	r, err := j.Read(p.Name)
	if err != nil {
		return err
	}
	// A new worker can inherit a proof, while a managed generation can
	// still owe withdrawal after its proof has been invalidated.
	runtime := &m.generation(p.Name).runtime
	a := runtime.unpublished
	// A rename can consume the proof before sync fails. Only the original
	// worker knows both the verified generation and the exact committed write.
	if expected := runtime.consuming; expected != nil && runtime.record != nil && reflect.DeepEqual(r, expected) {
		plan, err := m.livePlan(runtime.record)
		if err != nil {
			return err
		}
		if plan != nil && plan.Managed {
			if err := j.Sync(); err != nil {
				return err
			}
			if grantsExpired(plan.grantsExpireAt) {
				p.unpublished = true
				return nil
			}
			runtime.published(r)
			p.current.published = &publishedActivation{managed: true}
			return nil
		}
	}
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
func (m *Manager) consumePublication(name string, a *verifiedActivation) error {
	plan := a.plan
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
	runtime := &m.generation(name).runtime
	// Recovery immediately syncs the latest settings. Never replay a
	// candidate export from the earlier session over a subsequent edit.
	if a.operation != recoverOperation && runtime.pendingExport != "" {
		if err := m.owner.WriteConfig(name, runtime.pendingExport); err != nil {
			return err
		}
	}
	if r.AddressPlan != "" && !r.HasDownHooks() {
		if err := j.ClearDownConfig(name); err != nil {
			return err
		}
	}
	// SQLite has committed. An inherited link is about to be retired. Keep
	// its guards for teardown instead of opening a traffic window.
	if r.GrantGuard && plan.Managed {
		ctx, cancel := grantContext(m.sessionContext, r.GrantsExpireAt)
		defer cancel()
		if err := firewall.ReleaseGuards(ctx, name, !r.Env.DisableIPv6); err != nil {
			return err
		}
		r.GrantGuard = false
	}
	if grantsExpired(r.GrantsExpireAt) {
		return ErrStaleSnapshot
	}
	return runtime.persistPublication(r, plan.Managed, j.Save)
}

func (runtime *tunnelRuntime) persistPublication(r *state.HookRecord, managed bool, save saveHook) error {
	r.AddressPlan, r.AddressProof, r.Gateways, r.Unpublished = "", "", nil, false
	r.GrantsExpireAt = 0
	if !managed {
		return save(r, state.HookReady)
	}
	if err := save(r, state.HookReady); err != nil {
		runtime.consuming = r
		return err
	}
	runtime.published(r)
	return nil
}

func (runtime *tunnelRuntime) published(r *state.HookRecord) {
	runtime.unpublished, runtime.consuming, runtime.pendingExport = nil, nil, ""
	*runtime.record = *r
}
