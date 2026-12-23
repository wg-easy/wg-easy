package network

import (
	"net/netip"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func TestNumericMainTableDefaults(t *testing.T) {
	s := tunnelConfig{peers: []vpn.Peer{{AllowedIPs: []netip.Prefix{defaultIPv4}}}}
	var running defaultRoutes
	for _, setting := range []string{"254", "0", "0376"} {
		s.RoutingTable = setting
		plan, err := s.routePlan()
		if err != nil {
			t.Fatal(err)
		}
		if !plan.entries[routeTable{254, false}][defaultIPv4] {
			t.Fatalf("table %q did not install its IPv4 default in the main table", setting)
		}
		if setting == "254" {
			running = plan.defaults
		} else if plan.defaults != running {
			t.Fatalf("table %q would restart a tunnel already using table 254", setting)
		}
	}
}

func TestAutomaticRoutePlanCanUseAnotherGatewayTable(t *testing.T) {
	s := tunnelConfig{RoutingTable: "auto", peers: []vpn.Peer{
		{AllowedIPs: []netip.Prefix{defaultIPv4}},
		{AllowedIPs: []netip.Prefix{defaultIPv6}},
	}}
	plan, err := s.routePlan()
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []uint32{51820, 51821} {
		routes, err := plan.routesFor(&policy.Gateway{Table: table, Families: policy.Families{IPv4: true, IPv6: true}})
		if err != nil {
			t.Fatal(err)
		}
		if len(routes) != 2 || !routes[routeTable{table, false}][defaultIPv4] || !routes[routeTable{table, true}][defaultIPv6] {
			t.Fatalf("routes for gateway table %d = %v", table, routes)
		}
		if len(plan.entries) != 0 {
			t.Fatalf("gateway defaults leaked into saved routes: %v", plan.entries)
		}
	}
}
