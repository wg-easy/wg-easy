package network

import (
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
)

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

// Observe the probes scheduled by the real admission traversal, without
// touching the host. The two delete probes cover cleanup and withdrawal.
func TestRequirementsFollowHookConsumers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		phase    transitionPhase
		commands hooks.Commands
		want     string
	}{
		{"before PreDown", beforeDown, hooks.Commands{PreDown: "repair"}, "guard raise routes(deferred)"},
		{"only PostDown remains", afterPreDown, hooks.Commands{PostDown: "repair"}, "guard delete delete raise routes(deferred)"},
		{"before deletion", afterPreDown, hooks.Commands{PostDown: "{{mtu}}"}, "guard delete delete create export preUp addresses raise routes postUp"},
		{"PreUp cannot repair creation", beforeDown, hooks.Commands{PreUp: "repair"}, "guard delete delete create export preUp raise(deferred) routes(deferred)"},
		{"after deletion", afterPostDown, hooks.Commands{PreUp: "repair"}, "create export preUp raise(deferred) routes(deferred)"},
		{"PostUp cannot repair addresses or policy", coldStart, hooks.Commands{PostUp: "repair"}, "create export preUp addresses raise routes postUp"},
		{"empty PreUp", coldStart, hooks.Commands{PreUp: "{{mtu}}"}, "create export preUp addresses raise routes postUp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := phaseAdmission(tc.phase, tc.commands)
			var probes []string
			steps := lifecycleSteps()
			for _, step := range steps {
				for i, req := range step.requires {
					if req.deferred != nil {
						step.requires[i].deferred = func(*admission) error {
							probes = append(probes, step.name+"(deferred)")
							return nil
						}
					}
					step.requires[i].check = func(*admission) error {
						if req.handoff != 0 || step.name == "guard" {
							probes = append(probes, step.name)
						}
						return nil
					}
				}
			}
			if err := a.checkSteps(steps); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(probes, " "); got != tc.want {
				t.Fatalf("admission probes %q, want %q", got, tc.want)
			}
		})
	}
}

func phaseAdmission(phase transitionPhase, commands hooks.Commands) admission {
	expanded := (hooks.Variables{}).Expand(commands)
	a := admission{phase: phase, startPlan: &startPlan{}}
	if phase == beforeDown || phase == afterPreDown {
		a.old = &state.HookRecord{PreDown: expanded.PreDown, PostDown: expanded.PostDown}
	}
	a.next.driver = &restartDriver{}
	a.next.Hooks = expanded
	return a
}
