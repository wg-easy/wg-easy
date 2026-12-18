package firewall

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestRestoreTunnelConnmark(t *testing.T) {
	g := &GatewayFilter{Port: 51820, Mark: 600, Tag: "gateway"}
	spec := func(kind string) string {
		args, err := (GatewayRule{Kind: kind}).args("wg0", g, "-D")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(args, " ")
	}
	if got := spec(RestoreMark); !strings.Contains(got, "! -i wg0 -p udp --dport 51820 -m addrtype --dst-type LOCAL -m connmark --mark 600 -m mark --mark 0") {
		t.Fatal("restore rule missing socket selectors:", got)
	}
	if got := spec("restore-mark"); got != "-t mangle -D PREROUTING -p udp -m comment --comment gateway -j CONNMARK --restore-mark" {
		t.Fatal("legacy journal no longer identifies its rule:", got)
	}
}

func TestDestinations(t *testing.T) {
	for _, tc := range []struct {
		entry, prefix, port string
		protocols           []string
	}{
		{"10.0.0.1", "10.0.0.1/32", "", []string{""}},
		{"10.0.0.1/24:443/TCP", "10.0.0.0/24", "443", []string{"tcp"}},
		{"10.0.0.1:53", "10.0.0.1/32", "53", []string{"tcp", "udp"}},
		{"2001:db8::443", "2001:db8::443/128", "", []string{""}},
		{"[::1]", "::1/128", "", []string{""}},
		{"[2001:db8::1/64]:53/UDP", "2001:db8::/64", "53", []string{"udp"}},
		{"[::ffff:192.0.2.1]:443", "::ffff:192.0.2.1/128", "443", []string{"tcp", "udp"}},
	} {
		p, port, protocols, err := destination(tc.entry)
		if err != nil || p.String() != tc.prefix || port != tc.port || !slices.Equal(protocols, tc.protocols) {
			t.Errorf("%s = %v %q %v (%v)", tc.entry, p, port, protocols, err)
		}
	}
	for _, entry := range []string{"", "::1/tcp", "[::1]:0", "2001:db8::1:443/tcp", "1.2.3.4:65536", "10.0.0.1/33", "10.0.0.1 -j ACCEPT", "fe80::1%wg0"} {
		if _, _, _, err := destination(entry); err == nil {
			t.Errorf("accepted invalid entry %q", entry)
		}
	}
}

func TestClientRules(t *testing.T) {
	longName := strings.Repeat("x", 300)
	cfg := Config{IPv4CIDR: "10.8.0.1/24", DefaultAllowedIPs: []string{"203.0.113.1"}, Clients: []Client{
		{ID: 1, Name: "a!b" + longName, IPv4Address: "10.8.0.2", AllowedIPs: []string{"10.0.0.1"}, FirewallIPs: []string{"192.0.2.1:80/tcp", "[fd00::1]:80"}},
		{ID: 2, IPv4Address: "10.8.0.3", FirewallIPs: []string{}, AllowedIPs: []string{"10.0.0.1"}, SitePrefixes: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("10.8.0.3/32")}},
		{ID: 3, IPv4Address: "10.8.0.4"},
		{ID: 4, IPv4Address: "10.8.0.5", AllowedIPs: []string{}},
		{ID: 5, SitePrefixes: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}},
	}}
	rules, err := cfg.rules("wg0", false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rules {
		got = append(got, strings.Join(r, " "))
	}
	want := []string{
		"-s 10.8.0.2/32 -d 192.0.2.1/32 -p tcp -m tcp --dport 80 -m comment --comment " + ("client 1: ab" + longName)[:255] + " -j ACCEPT",
		"-s 10.8.0.3/32 -d 10.0.0.1/32 -m comment --comment client 2:  -j ACCEPT",
		"-s 192.0.2.0/24 -d 10.8.0.0/24 -o wg0 -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT",
		"-s 10.8.0.4/32 -d 203.0.113.1/32 -m comment --comment client 3:  -j ACCEPT",
		"-s 198.51.100.0/24 -d 10.8.0.0/24 -o wg0 -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT",
		"-j DROP",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("rules = %q, want %q", got, want)
	}
}
