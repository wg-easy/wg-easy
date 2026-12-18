//go:build !simhost

package network

import (
	"net/netip"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// A rejected proposal can fall back to grants without running any hooks.
// The device loses the peer immediately, but only a full sync can remove
// its generated host routes from a numeric table.
func TestGrantFallbackRemovesHostRoutes(t *testing.T) {
	EnterNetworkNamespace(t)
	const name = "wg-host-routes"
	m := NewManager(t.TempDir())
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	s := Startup{
		Network:      &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd08::/64"},
		Device:       &vpn.DeviceSettings{PrivateKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAE=", ListenPort: 51820},
		Firewall:     &firewall.Config{Enabled: new(false)},
		RoutingTable: "100",
		Clients: []ClientSettings{{Client: firewall.Client{
			ID: 1, PublicKey: "Hh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4=", IPv4Address: "10.8.0.2", IPv6Address: "fd08::2",
		}}},
	}
	StartPublishedForTest(t, m, name, vpn.WireGuard, s)
	index := m.generation(name).link.index
	check := func(want bool) {
		t.Helper()
		for _, addr := range []string{"10.8.0.2/32", "fd08::2/128"} {
			host := netip.MustParsePrefix(addr)
			table := routeTable{id: 100, ipv6: host.Addr().Is6()}
			live, err := table.read(t.Context(), index, false)
			if err != nil || (len(live[host]) != 0) != want {
				t.Fatalf("expected %s present=%t in table 100, got %v (%v)", host, want, live[host], err)
			}
		}
	}
	check(true)
	request := func(intent Intent, resume *dataResponse, kind requestKind) string {
		t.Helper()
		result, err := m.Reconcile(ReconcileRequest{Name: name, Intent: intent, Resume: resume})
		r, ok := result.(dataRequest)
		if err != nil || !ok || r.Kind != kind {
			t.Fatalf("expected %s, got %v (%v)", kind, result, err)
		}
		return r.Token
	}
	token := request(restart, nil, requestReplacement)
	token = request(restart, &dataResponse{Token: token, Invalid: true, Failure: "invalid proposal"}, requestGrants)
	s.Clients = []ClientSettings{}
	current := savedSettings{desiredConfig: s.desired(), Kind: vpn.WireGuard}
	grants := current.grants()
	_, err := m.Reconcile(ReconcileRequest{Name: name, Intent: restart, Resume: &dataResponse{Token: token, Grants: &grants}})
	if o := m.Outcome(name); err == nil || !o.AccessConfirmed || !o.Ready || o.Next != Sync {
		t.Fatalf("missing live retry after fallback: %+v (%v)", o, err)
	}
	token = request(maintain, nil, requestServing)
	if _, err := m.Reconcile(ReconcileRequest{Name: name, Intent: maintain, Resume: &dataResponse{Token: token, Serving: &current}}); err != nil {
		t.Fatal(err)
	}
	if o := m.Outcome(name); !o.Ready || o.Next != Maintain || m.generation(name).link.index != index {
		t.Fatalf("maintenance did not converge on the original link: %+v", o)
	}
	check(false)
}

// Complete the boot intent so subsequent requests see the original hook hold.
func BootHeldForTest(t *testing.T, m *Manager, name, kind string, s Startup) error {
	t.Helper()
	r := ReconcileRequest{Name: name, Intent: boot}
	result, err := m.Reconcile(r)
	request, ok := result.(dataRequest)
	if err != nil || !ok || request.Kind != requestHeld {
		t.Fatalf("expected a held export request: %v (%v)", result, err)
	}
	r.Resume = &dataResponse{Token: request.Token, Serving: &savedSettings{desiredConfig: s.desired(), Kind: kind}}
	_, err = m.Reconcile(r)
	return err
}
