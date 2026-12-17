//go:build !simhost

package network_test

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func TestMappedPeerBatches(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-mapped"
	s := testStartup(t)
	s.MTU = 1400
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	if control.Userspace {
		t.Skip("requires kernel peer attributes")
	}

	for i := range 140 {
		key := testKey(t)
		client := testClients(key)[0]
		client.ID = i + 1
		client.IPv4Address = fmt.Sprintf("10.8.0.%d", i+2)
		client.IPv6Address = fmt.Sprintf("::ffff:10.8.0.%d", i+2)
		s.Clients = append(s.Clients, client)
	}
	for i := range 300 {
		s.Clients[0].ServerAllowedIPs = append(s.Clients[0].ServerAllowedIPs, fmt.Sprintf("::ffff:192.0.%d.%d/128", i/256, i%256))
	}
	s.Clients[0].ServerEndpoint = new("[fe80::2%lo]:9000")
	bad := &s.Clients[1]
	bad.ServerEndpoint = new("[fe80::3%no-interface]:9000")
	if err := m.ApplySettings(name, s); !errors.Is(err, vpn.ErrPartialPeerUpdate) || !strings.Contains(err.Error(), bad.PublicKey) {
		t.Fatalf("expected failed peer identity: %v", err)
	}
	check := func(excludedKey string) {
		t.Helper()
		if link, err := netlink.LinkByIndex(control.Index); err != nil || len(link.Attrs().AltNames) != 0 {
			t.Fatalf("configuration left a temporary link name: %v, %v", link, err)
		}
		device, err := control.Open(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		defer closeTestResource(t, device)
		prefixes := make(map[string][]string)
		for _, c := range s.Clients {
			if c.PublicKey == excludedKey {
				continue
			}
			want := append([]string{c.IPv4Address + "/32", c.IPv6Address + "/128"}, c.ServerAllowedIPs...)
			slices.Sort(want)
			prefixes[c.PublicKey] = want
		}
		for _, peer := range device.Peers {
			var got []string
			for _, ip := range peer.AllowedIPs {
				addr, ok := netip.AddrFromSlice(ip.IP)
				if !ok {
					t.Fatalf("invalid IP: %v", ip)
				}
				bits, _ := ip.Mask.Size()
				got = append(got, netip.PrefixFrom(addr, bits).String())
			}
			slices.Sort(got)
			key := peer.PublicKey.String()
			if want, ok := prefixes[key]; !ok || !slices.Equal(got, want) {
				t.Fatalf("wrong prefixes on peer %s: %v", peer.PublicKey, got)
			}
			delete(prefixes, key)
		}
		if len(prefixes) != 0 {
			t.Fatalf("missing peers: %v", prefixes)
		}
	}
	check(bad.PublicKey)
	bad.ServerEndpoint = nil
	for i := range s.Clients {
		s.Clients[i].ServerAllowedIPs = append(s.Clients[i].ServerAllowedIPs, fmt.Sprintf("::ffff:198.51.100.%d/128", i+1))
	}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	check("")
	// Replace the large prefix list again and verify later chunks only append.
	s.Clients[0].ServerAllowedIPs = s.Clients[0].ServerAllowedIPs[:280]
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	check("")
	peers, err := m.PeerStats(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	for _, peer := range peers {
		if peer.PublicKey.String() == s.Clients[0].PublicKey {
			if peer.Endpoint == nil || peer.Endpoint.String() != "[fe80::2%lo]:9000" {
				t.Fatalf("lost scoped endpoint: %v", peer.Endpoint)
			}
			return
		}
	}
	t.Fatal("peer statistics omitted the scoped peer")
}
