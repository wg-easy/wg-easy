package vpn

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

func TestCanceledEndpointScope(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, zone := range []string{"1", "eth0"} {
		addr := netip.MustParseAddr("fe80::1").WithZone(zone)
		if err := (Control{}).CheckEndpointZone(ctx, addr, ""); !errors.Is(err, context.Canceled) {
			t.Errorf("scope lookup for %s ignored cancellation: %v", addr, err)
		}
	}
}

func TestResolveEndpointUsesResolverOrder(t *testing.T) {
	v4 := netip.MustParseAddr("192.0.2.1")
	v6 := netip.MustParseAddr("2001:db8::1")
	for _, answers := range [][]netip.Addr{{v6, v4}, {v4, v6}} {
		peers := []Peer{{Endpoint: new("vpn-peer:51820")}}
		hosts := lookupEndpointHosts(t.Context(), peers, func(_ context.Context, network, host string) ([]netip.Addr, error) {
			if network != "ip" || host != "vpn-peer" {
				t.Errorf("unexpected lookup %s %s", network, host)
			}
			return answers, nil
		})
		addr, err := peers[0].endpointAddress(hosts)
		if err != nil || addr != netip.AddrPortFrom(answers[0], 51820) {
			t.Fatalf("resolve %v: got %v, %v", answers, addr, err)
		}
	}
}

func TestEndpointLookupWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const uniqueHosts = 2*maxEndpointLookups + 2
		peers := make([]Peer, uniqueHosts)
		for i := range peers {
			peers[i].Endpoint = new("host" + strconv.Itoa(i) + ".example:51820")
		}
		peers = append(peers, Peer{Endpoint: new("host0.example:51821")})
		addr := netip.MustParseAddr("192.0.2.1")
		var calls, active atomic.Int32
		start := time.Now()
		hosts := lookupEndpointHosts(t.Context(), peers, func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
			calls.Add(1)
			if n := active.Add(1); n > maxEndpointLookups {
				t.Errorf("started %d concurrent lookups", n)
			}
			defer active.Add(-1)
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) != endpointResolutionTimeout {
				t.Errorf("lookup did not receive its full window: %v", deadline)
			}
			select {
			case <-time.After(9 * time.Second):
				return []netip.Addr{addr}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		if calls.Load() != uniqueHosts {
			t.Fatalf("got %d DNS lookups for %d hosts", calls.Load(), uniqueHosts)
		}
		if elapsed := time.Since(start); elapsed != 27*time.Second {
			t.Fatalf("lookup time = %s, want three 9s waves", elapsed)
		}
		for i := range peers {
			got, err := peers[i].endpointAddress(hosts)
			port := uint16(51820)
			if i == uniqueHosts {
				port = 51821
			}
			if err != nil || got != netip.AddrPortFrom(addr, port) {
				t.Errorf("endpoint %d = %v, %v", i, got, err)
			}
		}
	})
}

func TestEndpointLookupsHonorCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		peers := make([]Peer, 2*maxEndpointLookups)
		for i := range peers {
			peers[i].Endpoint = new("host" + strconv.Itoa(i) + ".example:51820")
		}
		var calls atomic.Int32
		hosts := lookupEndpointHosts(ctx, peers, func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
			calls.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		if calls.Load() != maxEndpointLookups {
			t.Fatalf("started %d lookups before cancellation", calls.Load())
		}
		for i := range peers {
			if _, err := peers[i].endpointAddress(hosts); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("endpoint %d after cancellation: %v", i, err)
			}
		}
	})
}

func TestEndpointBatchDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const slowHosts = 161
		peers := make([]Peer, slowHosts)
		for i := range peers {
			peers[i].Endpoint = new("slow" + strconv.Itoa(i) + ".example:51820")
		}
		peers = append(peers, Peer{Endpoint: new("192.0.2.1:51820")})
		ready := netip.MustParseAddrPort("192.0.2.1:51820")
		start := time.Now()
		hosts := lookupEndpointHosts(t.Context(), peers, func(ctx context.Context, _, host string) ([]netip.Addr, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		if elapsed := time.Since(start); elapsed > time.Minute {
			t.Errorf("DNS took %v for %d unresponsive hosts", elapsed, slowHosts)
		}
		for i := range peers {
			got, err := peers[i].endpointAddress(hosts)
			if i < slowHosts {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("endpoint %d returned %v", i, err)
				}
			} else if err != nil || got != ready {
				t.Errorf("ready endpoint %d = %v, %v", i, got, err)
			}
		}
	})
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
		peers := []Peer{{Endpoint: &tc.endpoint}}
		(Control{}).ResolveEndpoints(t.Context(), peers)
		want := desiredPeer{key: live.PublicKey, endpoint: &peers[0], live: &live}
		update, changed, err := want.changes(t.Context())
		if err != nil || changed != tc.changed || (update.Endpoint != nil) != tc.changed {
			t.Errorf("endpoint %q: changed %t, update %v, error %v", tc.endpoint, changed, update.Endpoint, err)
		}
	}
}

func TestCheckedEndpointRevalidatesRemovedZone(t *testing.T) {
	for _, kind := range []string{WireGuard, AmneziaWG} {
		for _, userspace := range []bool{false, true} {
			control := Control{Kind: kind, Userspace: userspace}
			for _, zone := range []string{"removed-test-interface", "2147483647"} {
				for _, host := range []string{"2001:db8::2", "fe80::2"} {
					endpoint := "[" + host + "%" + zone + "]:51821"
					peers := []Peer{{Endpoint: &endpoint}}
					addr := netip.MustParseAddrPort(endpoint)
					if err := peers[0].UseCheckedEndpoint(CheckedEndpoint{endpoint, addr}); err != nil {
						t.Fatal(err)
					}
					got, err := control.ProposedEndpoints(t.Context(), peers, nil, nil)
					if userspace && host == "2001:db8::2" {
						if err != nil || len(got) != 1 || got[0] != addr {
							t.Errorf("userspace %s lost checked endpoint %s: %v (%v)", kind, addr, got, err)
						}
					} else if err == nil || len(got) != 0 {
						t.Errorf("%s (userspace %t) accepted unavailable zone on %s: %v (%v)", kind, userspace, addr, got, err)
					}
				}
			}
		}
	}
}

func TestMappedEndpointUsesIPv4ForPreflightAndApply(t *testing.T) {
	peers := []Peer{{Endpoint: new("[::ffff:192.0.2.1%missing-uplink]:51820")}}
	want := netip.MustParseAddrPort("192.0.2.1:51820")
	paths, err := (Control{}).ProposedEndpoints(t.Context(), peers, nil, nil)
	if err != nil || len(paths) != 1 || paths[0] != want {
		t.Fatalf("preflight endpoints = %v, error %v", paths, err)
	}
	peer := desiredPeer{key: wgtypes.Key{1}, endpoint: &peers[0]}
	update, _, err := peer.changes(t.Context())
	if err != nil || update.Endpoint == nil || update.Endpoint.AddrPort() != want {
		t.Fatalf("peer update endpoint = %v, error %v", update.Endpoint, err)
	}
	peer.live = &wgtypes.Peer{PublicKey: peer.key, Endpoint: &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 51820}}
	if _, changed, err := peer.changes(t.Context()); err != nil || changed {
		t.Fatalf("matching live IPv4 endpoint requested an update: changed %t, error %v", changed, err)
	}
}

func TestInvalidEndpointRejectedByValidationAndPreflight(t *testing.T) {
	for _, endpoint := range []string{
		"", ":51820", "192.0.2.1:0", "[::1]:65536", "127.0.0.1:wg-unknown-udp-service", "127.0.0.1:domain\n",
		"192.0.2.1:domain", "0xc0.0x201:53", "vpn_peer:53", "[localhost]:53", "192.0.2.1:53 # comment",
		"999.1.1.1:51820", "192.0.2.08:51820", "192.65535.1:51820", "4294967296:51820",
		"2001:db8::g:51820", "2001:db8::1:65536", "fe80::1%bad%scope:51820", "[2001:db8::1:51820",
	} {
		peers := []Peer{{PublicKey: (wgtypes.Key{1}).String(), AllowedIPs: []netip.Prefix{}, Endpoint: &endpoint}}
		if _, ok := errors.AsType[PeerConfigError](ValidatePeers(peers)); !ok {
			t.Errorf("expected peer validation error for %q", endpoint)
		}
		if paths, err := (Control{}).ProposedEndpoints(t.Context(), peers, nil, nil); err == nil || len(paths) != 0 {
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
	paths, err := (Control{}).ProposedEndpoints(t.Context(), peers, live, func(netip.AddrPort) error { return blocked })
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
	device.control.ResolveEndpoints(t.Context(), peers)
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
	paths, err := (Control{}).ProposedEndpoints(t.Context(), peers, live, nil)
	if _, ok := errors.AsType[*net.DNSError](err); !ok {
		t.Fatalf("expected saved endpoint DNS error: %v", err)
	}
	if len(paths) != 3 || paths[0] != learned || !paths[1].Addr().IsLoopback() || paths[2] != mapped {
		t.Fatalf("projected endpoints: %v", paths)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// Reconciliation must retain the results even if its parent is canceled.
	lookupEndpointHosts(ctx, peers, func(context.Context, string, string) ([]netip.Addr, error) {
		t.Error("queried DNS again after preflight")
		return nil, context.Canceled
	})
	for i := range peers {
		p := desiredPeer{endpoint: &peers[i]}
		if update, _, err := p.changes(t.Context()); i == 0 && err == nil || i != 0 && (err != nil || update.Endpoint == nil) {
			t.Fatalf("peer %d did not reuse its endpoint resolution: %+v (%v)", i, update, err)
		}
	}
}
