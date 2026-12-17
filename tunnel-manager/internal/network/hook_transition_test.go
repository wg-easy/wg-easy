package network

import (
	"errors"
	"reflect"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
)

// A journal save can fail on either side of rename. Exercise the same
// transitions as Linux startup and teardown, with a durable record separate
// from the in-memory copy held by the running manager.
func TestHookTransitionFaults(t *testing.T) {
	failure := errors.New("interrupted journal write")
	exitFailure := errors.New("exit status 1")
	for _, step := range []struct {
		from, hook, done state.HookPhase
	}{
		{state.HookStarting, state.HookPreUp, state.HookPreUpDone},
		{state.HookStarting, state.HookPostUp, state.HookReady},
		{state.HookPreUpDone, state.HookPostUp, state.HookReady},
		{state.HookReady, state.HookPreDown, state.HookDeleting},
		{state.HookDeleting, state.HookPostDown, state.HookDeleting},
	} {
		for _, fault := range []struct {
			name      string
			failAt    int
			renamed   bool
			launchErr error
		}{
			{"before marker", 1, false, nil},
			{"after marker", 1, true, nil},
			{"not launched", 0, false, hooks.ErrNotStarted},
			{"failed rollback", 2, false, hooks.ErrNotStarted},
			{"unknown", 0, false, hooks.ErrUnconfirmedGroup},
			{"failure before outcome", 2, false, exitFailure},
			{"failure after outcome", 2, true, exitFailure},
			{"before outcome", 2, false, nil},
			{"after outcome", 2, true, nil},
			{"ok", 0, false, nil},
		} {
			t.Run(string(step.from)+"/"+string(step.hook)+"/"+fault.name, func(t *testing.T) {
				var g generation
				initial := state.HookRecord{Name: "wg0", Index: 1, LinkGroup: 3, Namespace: "test", Phase: step.from, PreDown: "pre", PostDown: "post"}
				if step.from == state.HookDeleting {
					initial.PreDown = ""
				}
				disk, r := initial, initial
				saves, ran := 0, 0
				save := func(r *state.HookRecord, p state.HookPhase) error {
					saves++
					if fault.failAt == saves && !fault.renamed {
						return failure
					}
					disk = *r
					disk.Phase = p
					if fault.failAt == saves {
						return failure
					}
					*r = disk
					return nil
				}
				launch := func() error {
					if disk.Phase != step.hook {
						t.Fatal("launched without durable marker")
					}
					if !errors.Is(fault.launchErr, hooks.ErrNotStarted) {
						ran++
					}
					return fault.launchErr
				}
				err := g.transitionHook(&r, step.hook, save, launch)
				// A failed down hook continues teardown and reports the hold at release.
				down := step.done == state.HookDeleting
				wantLaunchErr := fault.launchErr != nil && !(down && fault.launchErr == exitFailure)
				if (fault.failAt != 0) != errors.Is(err, failure) || (wantLaunchErr && !errors.Is(err, fault.launchErr)) || (err != nil && fault.name == "ok") {
					t.Fatalf("unexpected result: %v", err)
				}
				// Seeing the rename does not establish durability. If the
				// directory still cannot sync, recovery must remain pending.
				if fault.renamed {
					err := g.resumeCheckpoint(&disk, func(*state.HookRecord, state.HookPhase) error { return failure }, func() error { return failure })
					if !errors.Is(err, failure) || g.checkpoint == nil {
						t.Fatalf("advanced after failed directory sync: %v", err)
					}
				}
				synced := false
				if err := g.resumeCheckpoint(&disk, save, func() error {
					synced = true
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if (fault.renamed && fault.failAt == 2 && !synced) || g.checkpoint != nil {
					t.Fatalf("checkpoint retry: directory synced=%t, checkpoint pending=%t", synced, g.checkpoint != nil)
				}
				if fault.launchErr == hooks.ErrUnconfirmedGroup {
					if disk.Phase != step.hook || ran != 1 {
						t.Fatal("lost unknown outcome")
					}
					return
				}
				if fault.launchErr == exitFailure {
					pendingPost := step.hook == state.HookPreDown
					if ran != 1 || disk.Phase != state.HookDeleting || disk.Failed != string(step.hook) ||
						disk.PreDown != "" || (disk.PostDown != "") != pendingPost {
						t.Fatalf("lost known failure or armed the wrong cleanup: %+v", disk)
					}
					return
				}
				if fault.failAt == 1 || fault.launchErr == hooks.ErrNotStarted {
					if !reflect.DeepEqual(disk, initial) || ran != 0 {
						t.Fatal("unlaunched command was consumed")
					}
					r = disk
					fault.launchErr = nil
					if err := g.transitionHook(&r, step.hook, save, launch); err != nil {
						t.Fatal(err)
					}
				}
				if ran != 1 || disk.Phase != step.done {
					t.Fatalf("runs=%d phase=%v", ran, disk.Phase)
				}
				if (step.hook == state.HookPreDown && disk.PreDown != "") || (step.hook == state.HookPostDown && disk.PostDown != "") {
					t.Fatal("completed down hook can replay")
				}
				if step.done == state.HookDeleting && g.transitionHook(&disk, step.hook, nil, nil) == nil {
					t.Fatal("accepted replay after durable completion")
				}
			})
		}
	}
}

func TestHookTransitionRefusesReplay(t *testing.T) {
	for _, phase := range []state.HookPhase{state.HookPreUp, state.HookPostUp, state.HookPreDown, state.HookPostDown, state.HookHeld} {
		for _, hook := range []state.HookPhase{state.HookPreUp, state.HookPostUp, state.HookPreDown, state.HookPostDown} {
			var g generation
			if err := g.transitionHook(&state.HookRecord{Phase: phase, PreDown: "pre", PostDown: "post"}, hook, nil, nil); err == nil {
				t.Errorf("permitted %s from %s", hook, phase)
			}
		}
	}
}

// A checkpoint records the effect of one command on one generation. A
// replacement may have the same name and even the same kernel index.
func TestCheckpointBelongsToGeneration(t *testing.T) {
	initial := state.HookRecord{Name: "wg0", Index: 3, Namespace: "net", LinkGroup: 7, Phase: state.HookPreDown, PreDown: "cleanup"}
	next := initial
	next.Phase, next.PreDown = state.HookDeleting, ""
	for _, tc := range []struct {
		name   string
		change func(*state.HookRecord)
	}{
		{"name", func(r *state.HookRecord) { r.Name = "wg1" }},
		{"index", func(r *state.HookRecord) { r.Index++ }},
		{"namespace", func(r *state.HookRecord) { r.Namespace = "other" }},
		{"group", func(r *state.HookRecord) { r.LinkGroup++ }},
		{"owner", func(r *state.HookRecord) { r.Owner = "other" }},
		{"protocol", func(r *state.HookRecord) { r.Env.Amnezia = true }},
		{"phase", func(r *state.HookRecord) { r.Phase = state.HookHeld }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := generation{checkpoint: &hookCheckpoint{from: initial.Phase, next: next}}
			disk := initial
			tc.change(&disk)
			want := disk
			save := func(*state.HookRecord, state.HookPhase) error {
				t.Fatal("checkpoint overwrote a different generation or phase")
				return nil
			}
			if err := g.resumeCheckpoint(&disk, save, nil); err != nil || g.checkpoint != nil || !reflect.DeepEqual(disk, want) {
				t.Fatalf("stale checkpoint was not discarded: %+v (%v)", disk, err)
			}
		})
	}
	g := generation{checkpoint: &hookCheckpoint{from: initial.Phase, next: next}}
	disk := initial
	failure := errors.New("still unable to save")
	err := g.resumeCheckpoint(&disk, func(*state.HookRecord, state.HookPhase) error { return failure }, nil)
	if !errors.Is(err, failure) || g.checkpoint == nil || !reflect.DeepEqual(disk, initial) {
		t.Fatal("failed retry lost its checkpoint or changed the record")
	}
	err = g.resumeCheckpoint(&disk, func(*state.HookRecord, state.HookPhase) error { return nil }, nil)
	if err != nil || g.checkpoint != nil || !reflect.DeepEqual(disk, next) {
		t.Fatal("retry did not complete the original transition")
	}
}
