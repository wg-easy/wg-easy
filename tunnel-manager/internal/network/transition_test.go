package network

import (
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
)

func TestRequirementsFollowHookConsumers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		old   *state.HookRecord
		preUp string
		want  requirements
	}{
		{"cold", nil, "", requirements{create: true, configure: true}},
		{"before PreDown", &state.HookRecord{PreDown: "prepare"}, "", requirements{}},
		{"before PostDown", &state.HookRecord{PostDown: "repair"}, "", requirements{cleanup: true}},
		{"before delete", &state.HookRecord{}, "", requirements{cleanup: true, create: true, configure: true}},
		{"before delete with PreUp", &state.HookRecord{}, "repair", requirements{cleanup: true, create: true}},
		{"after deletion with PreUp", nil, "repair", requirements{create: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tunnelConfig{desiredConfig: desiredConfig{Hooks: hooks.Commands{PreUp: tc.preUp}}}
			if got := requiredNow(tc.old, s); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestListenPortHandoff(t *testing.T) {
	for _, tc := range []struct {
		phase                transitionPhase
		changed, preUp, want bool
	}{
		{coldStart, true, false, true}, {coldStart, true, true, false},
		{beforeDown, false, false, false}, {beforeDown, true, true, true},
		{afterPreDown, false, false, false}, {afterPreDown, true, true, true},
		{afterPostDown, false, false, true}, {afterPostDown, false, true, false}, {afterPostDown, true, true, true},
	} {
		if tc.phase.needsPortProbe(tc.changed, tc.preUp) != tc.want {
			t.Errorf("unexpected port decision for %+v", tc)
		}
	}
}

func TestReplacementTransitions(t *testing.T) {
	proposal := &preparedRestart{Ticket: "warm", startPlan: startPlan{addressPlan: "pending", next: tunnelConfig{driver: &restartDriver{kind: "wireguard"}}}}
	var r replacement
	requireRejected := func() {
		t.Helper()
		if _, err := r.activate("wireguard", "warm"); err == nil {
			t.Fatal("spent a ticket outside activation")
		}
	}
	requireRejected()
	r.prepare(proposal)
	requireRejected()
	if r.resume() != proposal {
		t.Fatal("lost preparation on resume")
	}
	r.stage(proposal)
	if r.resume() != nil {
		t.Fatal("recovered a ticket instead of its generation")
	}
	requireRejected()
	r.stage(proposal)
	plan, err := r.activate("wireguard", "warm")
	if err != nil || plan.addressPlan != "pending" {
		t.Fatal("lost address plan", err)
	}
	requireRejected()
}
