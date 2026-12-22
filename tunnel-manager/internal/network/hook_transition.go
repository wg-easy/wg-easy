package network

import (
	"context"
	"errors"
	"fmt"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
)

// The journal is the state machine. A hook has two durable transitions:
// mark it in flight before launch, then record its known outcome.
func hookSuccess(from, hook state.HookPhase) (state.HookPhase, error) {
	switch hook {
	case state.HookPreUp:
		if from == state.HookStarting {
			return state.HookPreUpDone, nil
		}
	case state.HookPostUp:
		if from == state.HookStarting || from == state.HookPreUpDone {
			return state.HookReady, nil
		}
	case state.HookPreDown:
		if from == state.HookReady {
			return state.HookDeleting, nil
		}
	case state.HookPostDown:
		if from == state.HookDeleting {
			return state.HookDeleting, nil
		}
	}
	return "", fmt.Errorf("cannot run %s from tunnel phase %s", hook, from)
}

func (m *Manager) journalHook(ctx context.Context, j *state.HookJournal, r *state.HookRecord, phase state.HookPhase, command, dir string) error {
	err := m.generation(r.Name).transitionHook(r, phase, j.Save, func() error {
		return m.runHook(ctx, r, command, dir, j)
	})
	if err != nil || phase != state.HookPreUp && phase != state.HookPostUp {
		return err
	}
	// Startup must not publish over a new hold left by a hook. Down hooks
	// are checked together at release, once cleanup has finished.
	marker, err := j.PendingRollback()
	if marker != nil && !marker.Matches(r) {
		return legacyHookHold
	}
	return err
}

type saveHook func(*state.HookRecord, state.HookPhase) error

func (g *generation) transitionHook(r *state.HookRecord, phase state.HookPhase, save saveHook, launch func() error) error {
	if (phase == state.HookPreDown && r.PreDown == "") || (phase == state.HookPostDown && r.PostDown == "") {
		return fmt.Errorf("no pending %s for %s", phase, r.Name)
	}
	before := *r
	next, err := hookSuccess(before.Phase, phase)
	if err != nil {
		return err
	}
	if err := save(r, phase); err != nil {
		// A directory sync can fail after publishing the in-flight marker.
		g.checkpoint = &hookCheckpoint{from: phase, next: before}
		return err
	}
	err = launch()
	if errors.Is(err, hooks.ErrUnconfirmedGroup) {
		// Leave the in-flight marker for inspection across process death.
		return err
	}
	down := phase == state.HookPreDown || phase == state.HookPostDown
	if errors.Is(err, hooks.ErrNotStarted) && !(down && errors.Is(err, hooks.ErrInvalidCommand)) {
		return errors.Join(err, g.checkpointOutcome(r, before.Phase, save))
	}
	if err != nil {
		if !down {
			// A confirmed failure aborts startup without arming either
			// down hook. An in-flight marker alone cannot prove this result.
			r.Failed = string(phase)
			r.PreDown, r.PostDown = "", ""
			return errors.Join(err, g.checkpointOutcome(r, state.HookDeleting, save))
		}
		// Continue cleanup after a failed shutdown command. The failure
		// survives in the journal until an explicit restart clears the hold.
		r.Failed = joinFailure(r.Failed, string(phase))
	}
	switch phase {
	case state.HookPreDown:
		r.PreDown = ""
	case state.HookPostDown:
		r.PostDown = ""
	}
	return g.checkpointOutcome(r, next, save)
}

type hookCheckpoint struct {
	from state.HookPhase
	next state.HookRecord
}

// A disk failure can leave either side of the atomic rename on disk. Keep
// the observed outcome until the same manager can make it durable.
func (g *generation) checkpointOutcome(r *state.HookRecord, phase state.HookPhase, save saveHook) error {
	if err := save(r, phase); err != nil {
		next := *r
		next.Phase = phase
		g.checkpoint = &hookCheckpoint{from: r.Phase, next: next}
		return err
	}
	return nil
}

func sameHookGeneration(r, other *state.HookRecord) bool {
	return r != nil && other != nil && r.Name == other.Name && r.Owner == other.Owner && r.Namespace == other.Namespace &&
		r.Index == other.Index && r.LinkGroup == other.LinkGroup && recordedKind(r) == recordedKind(other)
}

func (g *generation) resumeCheckpoint(r *state.HookRecord, save saveHook, syncDir func() error) error {
	c := g.checkpoint
	if c == nil {
		return nil
	}
	next := c.next
	if sameHookGeneration(r, &next) {
		switch r.Phase {
		case c.from:
			if err := save(&next, next.Phase); err != nil {
				return err
			}
			*r = next
		case next.Phase:
			// A rename can be visible even when the directory sync failed.
			// Finish that write before another command consumes its result.
			if err := syncDir(); err != nil {
				return err
			}
		}
	}
	g.checkpoint = nil
	return nil
}
