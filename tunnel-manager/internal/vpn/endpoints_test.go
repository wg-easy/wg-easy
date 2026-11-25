package vpn

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

func TestResolveEndpointUsesResolverOrder(t *testing.T) {
	v4 := netip.MustParseAddr("192.0.2.1")
	v6 := netip.MustParseAddr("2001:db8::1")
	for _, answers := range [][]netip.Addr{{v6, v4}, {v4, v6}} {
		addr, err := resolveEndpoint(t.Context(), "vpn.example:51820", func(_ context.Context, network, host string) ([]netip.Addr, error) {
			if network != "ip" || host != "vpn.example" {
				t.Fatalf("unexpected lookup %s %s", network, host)
			}
			return answers, nil
		})
		if err != nil || addr != netip.AddrPortFrom(answers[0], 51820) {
			t.Fatalf("resolve %v: got %v, %v", answers, addr, err)
		}
	}
}

func TestResolveEndpointHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := resolveEndpoint(ctx, "vpn.example:51820", func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
		return nil, ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lookup after tunnel cancellation: %v", err)
	}
}

func TestScopedEndpointChanges(t *testing.T) {
	ifaces, err := net.Interfaces()
	if err != nil || len(ifaces) == 0 {
		t.Fatalf("read interfaces: %v", err)
	}
	index := strconv.Itoa(ifaces[0].Index)
	live := wgtypes.Peer{PublicKey: wgtypes.Key{1}, Endpoint: &net.UDPAddr{
		IP: net.ParseIP("fe80::1"), Port: 51820, Zone: ifaces[0].Name,
	}}
	for _, tc := range []struct {
		endpoint string
		changed  bool
	}{
		{"[fe80::1%" + index + "]:51820", false},
		{"[fe80::1%" + ifaces[0].Name + "]:51820", false},
		{"[fe80::1]:51820", true},
		{"[fe80::1%" + index + "]:51821", true},
	} {
		want := desiredPeer{key: live.PublicKey, endpoint: &Peer{Endpoint: &tc.endpoint}, live: &live}
		update, changed, err := want.changes(t.Context())
		if err != nil || changed != tc.changed || (update.Endpoint != nil) != tc.changed {
			t.Errorf("endpoint %q: changed %t, update %v, error %v", tc.endpoint, changed, update.Endpoint, err)
		}
	}
}

func TestMappedEndpointUsesIPv4ForPreflightAndApply(t *testing.T) {
	peers := []Peer{{Endpoint: new("[::ffff:192.0.2.1%1]:51820")}}
	want := netip.MustParseAddrPort("192.0.2.1:51820")
	paths, err := ProposedEndpoints(t.Context(), peers, nil, nil)
	if err != nil || len(paths) != 1 || paths[0] != want {
		t.Fatalf("preflight endpoints = %v, error %v", paths, err)
	}
	peer := desiredPeer{key: wgtypes.Key{1}, endpoint: &peers[0]}
	update, _, err := peer.changes(t.Context())
	if err != nil || update.Endpoint == nil || update.Endpoint.AddrPort() != want || needsExplicitAttributes(update) {
		t.Fatalf("peer update endpoint = %v, error %v", update.Endpoint, err)
	}
	peer.live = &wgtypes.Peer{PublicKey: peer.key, Endpoint: &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 51820}}
	if _, changed, err := peer.changes(t.Context()); err != nil || changed {
		t.Fatalf("matching live IPv4 endpoint requested an update: changed %t, error %v", changed, err)
	}
}

func TestInvalidEndpointRejectedByValidationAndPreflight(t *testing.T) {
	for _, endpoint := range []string{"", ":51820", "192.0.2.1:0", "[::1]:65536"} {
		peers := []Peer{{PublicKey: (wgtypes.Key{1}).String(), AllowedIPs: []netip.Prefix{}, Endpoint: &endpoint}}
		if _, ok := errors.AsType[PeerConfigError](ValidatePeers(peers)); !ok {
			t.Errorf("expected peer validation error for %q", endpoint)
		}
		if paths, err := ProposedEndpoints(t.Context(), peers, nil, nil); err == nil || len(paths) != 0 {
			t.Errorf("preflight for %q returned %v, error %v", endpoint, paths, err)
		}
	}
}

func TestProposedEndpointPathFailure(t *testing.T) {
	key := wgtypes.Key{1}
	learned := netip.MustParseAddrPort("192.0.2.1:51820")
	peers := []Peer{{PublicKey: key.String(), Endpoint: new("192.0.2.2:51820")}}
	live := []PeerStat{{PublicKey: key, Endpoint: &learned}}
	blocked := errors.New("endpoint would be routed through the tunnel")
	paths, err := ProposedEndpoints(t.Context(), peers, live, func(netip.AddrPort) error { return blocked })
	if len(paths) != 1 || paths[0] != learned || !errors.Is(err, blocked) || strings.Contains(err.Error(), "resolve endpoint") {
		t.Fatalf("preflight returned %v, %v", paths, err)
	}
	p := desiredPeer{key: key, endpoint: &peers[0], live: &wgtypes.Peer{PublicKey: key}}
	update, _, err := p.changes(t.Context())
	if update.Endpoint != nil || !errors.Is(err, blocked) || strings.Contains(err.Error(), "resolve endpoint") {
		t.Fatalf("peer update returned %v, %v", update.Endpoint, err)
	}
}

func TestPeerUpdatesAfterEndpointFailure(t *testing.T) {
	retained, missing, ready := wgtypes.Key{1}, wgtypes.Key{2}, wgtypes.Key{3}
	host := netip.MustParsePrefix("192.0.2.10/32")
	lookupErr := errors.New("lookup failed")
	endpoint := new("vpn.example:51820")
	failed := &endpointResolution{err: lookupErr}
	peers := []Peer{
		{PublicKey: retained.String(), AllowedIPs: []netip.Prefix{host}, Endpoint: endpoint, resolved: failed},
		{PublicKey: missing.String(), AllowedIPs: []netip.Prefix{}, Endpoint: endpoint, resolved: failed},
		{PublicKey: ready.String(), AllowedIPs: []netip.Prefix{}, Endpoint: new("192.0.2.20:51820")},
	}
	device := &Device{Device: &wgtypes.Device{Peers: []wgtypes.Peer{{PublicKey: retained}}}}
	desired, err := device.preparePeers(peers, fullPeerConfig, nil)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := desired.peerUpdates(t.Context())
	if !errors.Is(err, lookupErr) || !strings.Contains(err.Error(), retained.String()) || !strings.Contains(err.Error(), missing.String()) {
		t.Fatalf("expected endpoint errors for both peers, got %v", err)
	}
	if len(batch) != 2 || batch[0].PublicKey != retained || batch[1].PublicKey != ready {
		t.Fatalf("expected updates for the retained and ready peers, got %+v", batch)
	}
	if batch[0].Endpoint != nil || !batch[0].ReplaceAllowedIPs || len(batch[0].AllowedIPs) != 1 || batch[0].AllowedIPs[0].String() != host.String() {
		t.Errorf("retained peer update = %+v", batch[0])
	}
	if batch[1].Endpoint == nil || batch[1].Endpoint.String() != *peers[2].Endpoint {
		t.Errorf("ready peer endpoint = %v", batch[1].Endpoint)
	}
}

func TestProposedEndpointsUseApplyDNSResult(t *testing.T) {
	resolver := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("no DNS server")
	}}
	t.Cleanup(func() { net.DefaultResolver = resolver })
	learned := netip.MustParseAddrPort("[fe80::1%test0]:51820")
	removed := netip.MustParseAddrPort("192.0.2.30:51820")
	mapped := netip.MustParseAddrPort("192.0.2.42:51820")
	peers := []Peer{
		{PublicKey: (wgtypes.Key{1}).String(), Endpoint: new("no-address.invalid:51820")},
		{PublicKey: (wgtypes.Key{2}).String(), Endpoint: new("localhost:51820")},
		{PublicKey: (wgtypes.Key{3}).String(), Endpoint: new("[::ffff:192.0.2.42]:51820")},
	}
	live := []PeerStat{{PublicKey: wgtypes.Key{1}, Endpoint: &learned}, {PublicKey: wgtypes.Key{4}, Endpoint: &removed}}
	paths, err := ProposedEndpoints(t.Context(), peers, live, nil)
	if _, ok := errors.AsType[*net.DNSError](err); !ok {
		t.Fatalf("expected saved endpoint DNS error: %v", err)
	}
	if len(paths) != 3 || paths[0] != learned || !paths[1].Addr().IsLoopback() || paths[2] != mapped {
		t.Fatalf("projected endpoints: %v", paths)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// Reconciliation must retain the results even if its DNS budget expires.
	for i := range peers {
		p := desiredPeer{endpoint: &peers[i]}
		if update, _, err := p.changes(ctx); i == 0 && err == nil || i != 0 && (err != nil || update.Endpoint == nil) {
			t.Fatalf("peer %d did not reuse its endpoint resolution: %+v (%v)", i, update, err)
		}
	}
}
