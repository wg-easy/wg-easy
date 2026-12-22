package network

import (
	"errors"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
)

// Cross the axes independently. A pending setting can coexist with any
// observation, including a failed live sync or an inspection hold.
func TestDecideIntent(t *testing.T) {
	intents := []Intent{boot, save, revoke, restart, maintain}
	for _, test := range []struct {
		action      Action
		interrupted bool
		want        [5]work
	}{
		{Maintain, false, [5]work{replace, update, withdraw, replace, routes}},
		{Sync, false, [5]work{replace, update, withdraw, replace, update}},
		{Rebuild, false, [5]work{restore, restrict, restrict, replace, restore}},
		{Recover, false, [5]work{restrict, restrict, restrict, restrict, restrict}},
		{Recover, true, [5]work{restrict, restrict, restrict, restrict, inspectJournal}},
		{Hold, false, [5]work{exportHeld, exportHeld, verifyHeld, inspectJournal, skipIntent}},
	} {
		for i, intent := range intents {
			for _, staged := range []bool{false, true} {
				c := controller{serving: true, last: Outcome{
					Next: test.action, InspectionHold: test.action == Hold, RestartRequired: staged,
					AccessProof: &AccessProof{}, AccessConfirmed: true,
				}}
				r := reconciliation{Intent: intent}
				if intent == revoke {
					r.revoked = removalTargets{{1}: true}
				}
				after, got := c.decide(r, event{step: beginIntent, interrupted: test.interrupted})
				if got != test.want[i] || after.last.AccessProof != nil || c.last.AccessProof == nil {
					t.Fatalf("%s with %s staged=%t interrupted=%t: work %d, want %d, outcome %+v", intent, test.action, staged, test.interrupted, got, test.want[i], after.last)
				}
			}
		}
	}
}

func TestMaintenanceWithPendingRemoval(t *testing.T) {
	r := reconciliation{Intent: maintain, revoked: removalTargets{{1}: true}}
	for _, test := range []struct {
		action      Action
		interrupted bool
		want        work
	}{
		{Maintain, false, update},
		{Sync, false, update},
		{Rebuild, false, restore},
		{Recover, false, restrict},
		{Recover, true, recoverJournal},
		{Hold, false, verifyHeld},
	} {
		c := controller{serving: true, last: Outcome{Next: test.action, InspectionHold: test.action == Hold}}
		if _, got := c.decide(r, event{step: beginIntent, interrupted: test.interrupted}); got != test.want {
			t.Errorf("%s interrupted=%t: got %d, want %d", test.action, test.interrupted, got, test.want)
		}
	}

	// A cold start can be waiting for corrected settings when the worker
	// learns of a pending removal. Recovery still needs to run and retry.
	c := controller{repair: true, last: Outcome{Next: Recover}}
	for range 2 {
		start, step := c.decide(r, event{step: beginIntent})
		if step != recoverJournal {
			t.Fatalf("repair blocked removal: %d", step)
		}
		err := errors.New("failed lookup")
		c, step = start.decide(r, event{step: step, err: err, observations: []observation{
			{operation: recoverOperation, generation: Unknown, err: err},
		}})
		if step != done || c.last.AccessConfirmed || c.last.AccessProof != nil || c.failure == nil {
			t.Fatalf("failed lookup acknowledged removal: %+v", c.last)
		}
	}
}

// A removal proof must reach the application before another snapshot can
// reassign the retired key. The next intent must still honor any hold.
func TestRemovalProofPrecedesStartupSnapshot(t *testing.T) {
	for _, test := range []struct {
		name        string
		before      controller
		interrupted bool
		check, next work
	}{
		{"cold repair", controller{repair: true, last: Outcome{Next: Recover}}, false, recoverJournal, inspectJournal},
		{"departed", controller{serving: true, last: Outcome{Next: Recover}}, false, restrict, restrict},
		{"interrupted", controller{serving: true, last: Outcome{Next: Recover}}, true, recoverJournal, inspectJournal},
		{"held", controller{last: Outcome{Next: Hold, InspectionHold: true}}, true, verifyHeld, skipIntent},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := reconciliation{Intent: maintain, revoked: removalTargets{{1}: true}}
			c, step := test.before.decide(r, event{step: beginIntent, interrupted: test.interrupted})
			if step != test.check {
				t.Fatalf("expected step %d before removal, got %d", test.check, step)
			}
			proof := &AccessProof{Kind: "removed", Fingerprint: "proof"}
			f := observation{operation: recoverOperation, generation: Absent, confirmed: true, proof: proof}
			if step == restrict {
				f.operation = access
			}
			if step == verifyHeld {
				f.err = ErrHookHold
			}
			c, step = c.decide(r, event{step: step, err: f.err, observations: []observation{f}})
			if step != done || c.failure != nil || c.last.Terminal == nil || c.last.Terminal.Scope != "access" ||
				!c.last.AccessConfirmed || c.last.AccessProof != proof || c.last.InspectionHold != test.before.last.InspectionHold {
				t.Fatalf("lost removal proof or independent hold: step %d, outcome %+v, error %v", step, c.last, c.failure)
			}
			c, step = c.decide(reconciliation{Intent: maintain}, event{step: beginIntent})
			if step != test.next || c.last.AccessProof != nil {
				t.Fatalf("expected step %d after removal without reusing proof, got %d, outcome %+v", test.next, step, c.last)
			}
		})
	}
}

func TestWithdrawalPreservesIndependentWork(t *testing.T) {
	r := reconciliation{Intent: revoke, revoked: removalTargets{{1}: true}}
	// Stage a real driver reset alongside a live failure. A later
	// withdrawal checks the defaults, but never probes the transport.
	c := controller{serving: true, last: Outcome{Next: Maintain}}
	c, step := c.decide(reconciliation{Intent: save}, event{step: beginIntent})
	err := errors.Join(ErrPendingTransport, errors.New("live failure"))
	c, step = c.decide(reconciliation{Intent: save}, event{
		step: step, transportPending: new(true), err: err,
		observations: []observation{{operation: apply, generation: Retained, ready: true, err: err}},
	})
	if step != done || c.last.Next != Sync || c.last.Terminal.RestartReason != ErrPendingTransport.Error() {
		t.Fatalf("lost transport reset during failed save: %+v", c.last)
	}
	c, step = c.decide(r, event{step: beginIntent})
	if step != withdraw || step.input() != requestServing {
		t.Fatal("revocation needs the current snapshot without permission to apply the transport")
	}
	c, step = c.decide(r, event{step: step, observations: []observation{
		{operation: apply, generation: Retained, ready: true, confirmed: true},
	}})
	if step != done || !c.last.AccessConfirmed || c.last.Next != Sync || !c.last.SyncPending || !c.last.RestartRequired || c.last.RestartCause != Transport {
		t.Fatalf("withdrawal lost pending work: %+v", c.last)
	}
	if _, step := c.decide(reconciliation{Intent: maintain}, event{step: beginIntent}); step != update {
		t.Fatal("maintenance did not retry the independent live update")
	}
}

// A successful host operation, publication and journal recovery are three
// different observations. Only a managed acknowledgement permits reuse.
func TestDecidePublication(t *testing.T) {
	r := reconciliation{Intent: restart}
	c := controller{serving: true}
	c, next := c.decide(r, event{step: replace, prepared: true})
	if next != activatePrepared || c.serving {
		t.Fatal("prepared plan bypassed snapshot confirmation")
	}
	c, next = c.decide(r, event{
		step: activatePrepared, verified: &verifiedActivation{operation: activate},
		observations: []observation{{operation: activate, generation: Started, ready: true, confirmed: true}},
	})
	if next != confirmStart || c.serving || !c.last.AccessConfirmed {
		t.Fatal("verified activation bypassed publication")
	}
	failed, next := c.decide(r, event{step: confirmStart, err: errors.New("commit failed")})
	if next != done || failed.serving || failed.last.Ready || failed.last.Next != Recover {
		t.Fatalf("failed publication: %+v", failed)
	}
	published, next := c.decide(r, event{step: confirmStart, published: &publishedActivation{managed: true}})
	if next != done || !published.serving || !published.last.Ready {
		t.Fatalf("published activation: %+v", published)
	}

	for _, intent := range []Intent{maintain, revoke} {
		r := reconciliation{Intent: intent, revoked: removalTargets{{1}: true}}
		if _, next := failed.decide(r, event{step: beginIntent}); next != recoverJournal {
			t.Fatalf("%s attempted publication before withdrawing retired grants", intent)
		}
	}
	for _, intent := range []Intent{boot, save, restart, maintain} {
		r := reconciliation{Intent: intent}
		for _, managed := range []bool{false, true} {
			for _, committed := range []bool{false, true} {
				c, next := failed.decide(r, event{step: beginIntent})
				if next != inspectJournal {
					t.Fatalf("%s skipped journal inspection", intent)
				}
				a := &verifiedActivation{operation: recoverOperation, plan: &StartedPlan{Managed: managed}}
				c, next = c.decide(r, event{step: inspectJournal, verified: a})
				if next != publishRecovered || c.serving || c.last.Ready {
					t.Fatal("journal inspection bypassed publication")
				}
				e := event{step: publishRecovered}
				if committed {
					e.published = &publishedActivation{managed: managed}
				}
				c, next = c.decide(r, e)
				reuse := committed && managed && intent != revoke
				if reuse != c.serving || reuse && next != update || !reuse && next != recoverJournal {
					t.Fatalf("%s managed=%t committed=%t: %+v, next %d", intent, managed, committed, c, next)
				}
				if reuse {
					failedRead, end := c.decide(r, event{step: update, readFailed: true, err: errors.New("unavailable")})
					o := failedRead.last
					if end != done || !o.Ready || !o.SyncPending || o.RestartRequired || o.Terminal.State != "published" || o.Terminal.Scope != "live" {
						t.Fatalf("lost recovered readiness on failed sync: %+v", o)
					}
				} else {
					_, next = c.decide(r, event{step: recoverJournal, discardedProposal: true})
					if (next == cold) != (intent != revoke && intent != save) {
						t.Fatalf("%s after discarded publication: next %d", intent, next)
					}
				}
			}
		}
	}
}

func TestActivationRequiresThePreparedAllocation(t *testing.T) {
	for _, test := range []struct {
		name, live, recorded, proof string
	}{
		{"missing allocation", "", "expected", "proof"},
		{"different allocation", "different", "different", "proof"},
		{"different journal", "expected", "different", "proof"},
		{"missing proof", "expected", "expected", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			p := &continuation{reconciliation: reconciliation{Name: "wg0"}, kind: "wireguard"}
			c := m.controller(p.Name)
			c.last = Outcome{Operation: activate, Generation: Started, Ready: true, AccessConfirmed: true}
			m.generation(p.Name).runtime.record = &state.HookRecord{AddressPlan: test.recorded, AddressProof: test.proof}
			link := &Status{Name: p.Name, Kind: p.kind, Index: 2, Up: true, Owned: true, AddressPlan: test.live}
			err := m.verifyStart(p, link, activate, activationSnapshot{Fingerprint: "expected", PublishedFingerprint: "published"})
			after, next := c.decide(reconciliation{Intent: restart}, event{step: activatePrepared, err: err, verified: p.verified})
			if err == nil || p.verified != nil || next != done || after.last.Ready || after.last.Next != Recover {
				t.Fatalf("mismatched allocation advanced startup: %+v (%v)", after.last, err)
			}
		})
	}
}

func TestDecideRejectedRestart(t *testing.T) {
	r := reconciliation{Intent: restart}
	for _, test := range []struct {
		generation     Generation
		ready, restore bool
		want           work
	}{
		{Retained, true, false, done},
		{Retained, false, false, refreshRejected},
		{Unknown, false, false, done},
		{Absent, false, false, done},
		{Absent, false, true, restoreRejected},
	} {
		for _, pending := range []bool{false, true} {
			c := controller{serving: true, last: Outcome{
				Operation: prepare, Generation: test.generation, Ready: test.ready, RestorePending: test.restore,
				RestartCause: Routing, RestartRequired: true, SyncPending: pending,
			}}
			c, next := c.decide(r, event{step: replace, err: ErrRouteConflict})
			if next != test.want {
				t.Fatalf("%+v: next %d", test, next)
			}
			if next == restoreRejected {
				c, next = c.decide(r, event{step: restoreRejected, err: ErrRouteConflict, observations: []observation{
					{operation: rebuild, generation: Restored, restoring: true, err: ErrRouteConflict},
				}})
				if next != refreshRejected {
					t.Fatal("restoration hooks did not require a second grant read")
				}
			}
			if next == refreshRejected {
				before := c.last
				c, next = c.decide(r, event{step: refreshRejected, observations: []observation{
					{operation: access, generation: Retained},
				}})
				if c.last.Generation != before.Generation {
					t.Fatalf("refresh lost generation: %+v", c.last)
				}
			}
			wantSync := pending || test.generation == Retained || test.restore
			if next != done || c.last.Operation != prepare || c.last.RestartCause != Routing || c.last.SyncPending != wantSync {
				t.Fatalf("%+v lost original rejection or live work: %+v", test, c.last)
			}
		}
	}
}

func TestObservationPriorities(t *testing.T) {
	for _, generation := range []Generation{Started, Retained, Restored, Unknown, Absent} {
		for mask := range 16 {
			held, restore, rebuild, pending := mask&1 != 0, mask&2 != 0, mask&4 != 0, mask&8 != 0
			o := Outcome{InspectionHold: held, SyncPending: pending}
			o = o.observed(observation{
				operation: prepare, generation: generation, restorePending: restore,
				err: ErrRouteConflict, rebuild: rebuild,
			})
			want := Maintain
			if pending {
				want = Sync
			}
			if generation == Unknown || generation == Absent {
				want = Recover
			}
			if restore || rebuild {
				want = Rebuild
			}
			if held {
				want = Hold
			}
			if o.Next != want || !o.RestartRequired || o.SyncPending != pending {
				t.Fatalf("generation=%s mask=%04b: %+v, want %s", generation, mask, o, want)
			}
		}
	}
}
