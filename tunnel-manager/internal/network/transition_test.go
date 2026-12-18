package network

import (
	"errors"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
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
// touching the host. Socket, filter and gateway removal all precede deletion.
func TestRequirementsFollowHookConsumers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		phase    transitionPhase
		commands hooks.Commands
		want     string
	}{
		{"before PreDown", beforeDown, hooks.Commands{PreDown: "repair"}, "guard raise routes(deferred)"},
		{"only PostDown remains", afterPreDown, hooks.Commands{PostDown: "repair"}, "guard delete delete delete raise routes(deferred)"},
		{"before deletion", afterPreDown, hooks.Commands{PostDown: "{{mtu}}"}, "guard delete delete delete create export preUp addresses raise routes postUp"},
		{"PreUp cannot repair creation", beforeDown, hooks.Commands{PreUp: "repair"}, "guard delete delete delete create export preUp raise(deferred) routes(deferred)"},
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
			if err := steps.admit(&a); err != nil {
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

// Exercise the actual plan order and replace only the resource probes and
// effects. Recovery has no proposed start but must check all prerequisites
// before deleting the inherited interface.
func TestPlanRechecksRemainingConsumers(t *testing.T) {
	for _, tc := range []struct {
		name               string
		recovery, shutdown bool
		want               string
	}{
		{"restart", false, false, "preDown probe-delete probe-delete probe-delete delete postDown probe-create"},
		{"inherited generation", true, false, "preDown probe-delete probe-delete probe-delete delete postDown"},
		{"shutdown", true, true, "preDown delete postDown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []string
			x := teardown{
				m: NewManager(t.TempDir()), name: "wg0", replacement: "wg0", sameNamespace: true,
				record: &state.HookRecord{Name: "wg0", Phase: state.HookReady, PreDown: "clean", PostDown: "release"},
				link:   &Status{Up: true}, hadPreDown: true, inherited: vpn.Control{Kind: vpn.WireGuard},
			}
			if !tc.recovery {
				x.proposal = &preparedRestart{}
				x.proposal.running.live.Device = &vpn.DeviceSettings{ListenPort: 51820}
				x.proposal.next.driver = &restartDriver{kind: vpn.WireGuard}
			}
			if tc.shutdown {
				x.mode = shutdownTeardown
			}
			plan := lifecycleSteps()
			for i, step := range plan {
				if step.down != nil {
					plan[i].down = func(x *teardown) error {
						switch step.name {
						case "preDown":
							x.record.PreDown, x.record.Phase = "", state.HookDeleting
						case "postDown":
							x.record.PostDown = ""
						case "delete":
							x.link = nil
						default:
							return nil
						}
						events = append(events, step.name)
						return nil
					}
				}
				for j, req := range step.requires {
					step.requires[j].deferred = nil
					step.requires[j].check = func(a *admission) error {
						switch step.name {
						case "guard":
							t.Fatal("rechecked a completed consumer")
						case "delete":
							if x.link == nil || a.old != x.record || a.phase != afterPreDown || (tc.recovery && a.inherited.Kind != vpn.WireGuard) {
								t.Fatal("removal check lost its serving generation")
							}
							events = append(events, "probe-delete")
						case "create":
							if req.handoff == downHooks {
								if x.link != nil || a.old != nil || a.departed != x.record || a.phase != afterPostDown {
									t.Fatal("creation check used the departing link")
								}
								events = append(events, "probe-create")
							}
						}
						return nil
					}
				}
			}
			if err := plan.teardown(&x); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(events, " "); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPlanStopsOnConsumerFailure(t *testing.T) {
	for _, tc := range []struct{ fail, want string }{
		{"check", "check"},
		{"effect", "check effect"},
		{"verify", "check effect verify"},
		{"", "check effect verify next"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			injected := errors.New("resource changed")
			var events []string
			event := func(name string) func(*startup) error {
				return func(*startup) error {
					events = append(events, name)
					if name == tc.fail {
						return injected
					}
					return nil
				}
			}
			plan := lifecyclePlan{
				{name: "consumer", up: event("effect"), requires: []prerequisite{
					{backend: userspaceDriver, atUse: event("wrong backend"), verify: event("wrong backend")},
					{backend: kernelDriver, atUse: event("check"), verify: event("verify")},
				}},
				{name: "next", up: event("next")},
			}
			x := startup{}
			x.next.driver = &restartDriver{kind: vpn.WireGuard}
			_, err := x.execute(plan)
			if (tc.fail != "" && !errors.Is(err, injected)) || (tc.fail == "" && err != nil) {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := strings.Join(events, " "); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
