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
		for _, when := range []string{"before", "after"} {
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
				lostReply := when == "after" && index == len(steps)-1
				if !lostReply {
					steps[index].up = func(x *startup) error {
						if when == "after" {
							if err := step.up(x); err != nil {
								return err
							}
						}
						return injected
					}
				}
				_, err = x.execute(steps)
				if lostReply {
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
					t.Fatalf("missing serving generation after retry or lost reply: %+v (%v)", plan, err)
				}
			})
		}
	}
}
