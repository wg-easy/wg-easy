//go:build !simhost

package network

import (
	"errors"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Inject an error on either side of every startup operation, using the
// actual driver, journal and cleanup. A lost final reply is observed only
// by the caller, after the manager has confirmed the plan.
func TestStartupStepFailures(t *testing.T) {
	const name = "wg-fault"
	injected := errors.New("injected failure")
	for index, step := range lifecycleSteps() {
		if step.up == nil {
			continue
		}
		cases := []string{"before", "after"}
		if step.name == "publish" {
			cases = append(cases, "control")
		}
		for _, when := range cases {
			t.Run(step.name+"/"+when, func(t *testing.T) {
				EnterNetworkNamespace(t)
				m := NewManager(t.TempDir())
				t.Cleanup(func() {
					if err := m.Close(); err != nil {
						t.Error(err)
					}
				})
				input := Startup{
					Network:  &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd08::/64"},
					Device:   &vpn.DeviceSettings{PrivateKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAE=", ListenPort: 51820},
					Firewall: &firewall.Config{Enabled: new(false)}, RoutingTable: "off", Clients: []ClientSettings{},
					AddressPlan: strings.Repeat("a", 64),
				}
				s, err := input.startConfig(name)
				if err != nil {
					t.Fatal(err)
				}
				routes, err := s.routePlan()
				if err != nil {
					t.Fatal(err)
				}
				x := startup{m: m, name: name, kind: vpn.WireGuard, startPlan: startPlan{next: s, routes: routes, addressPlan: input.AddressPlan}}
				steps := lifecycleSteps()
				lostReply := when == "after" && step.name == "publish"
				if !lostReply && when != "control" {
					steps[index].up = func(x *startup) error {
						if when == "after" {
							if err := step.up(x); err != nil {
								return err
							}
						}
						return injected
					}
				}
				if lostReply {
					// Drop the result after the host operation has committed.
					// The next caller has only the journal and a fresh observation.
					_, _ = x.execute(steps)
					recoverLostStart(t, m, name, input)
					return
				}
				_, err = x.execute(steps)
				if when == "control" {
					if err != nil {
						t.Fatal(err)
					}
				} else {
					if !errors.Is(err, injected) {
						t.Fatalf("unexpected error %v", err)
					}
					if link, err := m.Status(name); err != nil || link != nil || m.Ready(t.Context(), name) {
						t.Fatalf("failed startup left a link: %+v (%v)", link, err)
					}
					if plan, err := m.StartedPlan(name); err != nil || plan != nil {
						t.Fatalf("failed startup confirmed plan: %+v (%v)", plan, err)
					}
					if err := m.Recover(name, false); err != nil {
						t.Fatal(err)
					}
					ticket, err := m.PrepareStart(name, vpn.WireGuard, false, false, nil, input)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := m.Activate(name, vpn.WireGuard, ticket); err != nil {
						t.Fatal(err)
					}
				}
				plan, err := m.StartedPlan(name)
				if err != nil || plan == nil || !plan.Managed || plan.AddressPlan != input.AddressPlan || !m.Ready(t.Context(), name) {
					t.Fatalf("missing serving generation: %+v (%v)", plan, err)
				}
			})
		}
	}
}

func recoverLostStart(t *testing.T, m *Manager, name string, input Startup) {
	t.Helper()
	before, err := m.Status(name)
	if err != nil || before == nil || !before.Owned || !before.Up {
		t.Fatalf("published link: %+v (%v)", before, err)
	}
	send := func(response *dataResponse) any {
		t.Helper()
		result, err := m.Reconcile(ReconcileRequest{Name: name, Intent: maintain, Resume: response})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	request, ok := send(nil).(dataRequest)
	if !ok || request.Kind != requestPublish || request.AddressPlan != input.AddressPlan {
		t.Fatalf("publication retry: %+v", request)
	}
	plan, err := m.VerifyPublication(name, request.Token)
	if err != nil || plan != input.AddressPlan {
		t.Fatalf("recovered plan: %s (%v)", plan, err)
	}
	refresh, ok := send(&dataResponse{Token: request.Token, Operation: recoverOperation,
		Publication: &publicationResult{Status: "committed", AddressPlan: plan}}).(dataRequest)
	if !ok || refresh.Kind != requestServing {
		t.Fatalf("expected live refresh: %+v", refresh)
	}
	if send(&dataResponse{Token: refresh.Token, Serving: &savedSettings{desiredConfig: input.desired(), Kind: vpn.WireGuard}}) != true {
		t.Fatal("incomplete refresh")
	}
	after, err := m.Status(name)
	if err != nil || after == nil || after.Index != before.Index || after.group != before.group || !m.Ready(t.Context(), name) {
		t.Fatalf("recovery changed serving generation: %+v -> %+v (%v)", before, after, err)
	}
}
