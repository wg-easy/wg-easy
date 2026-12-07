package vpn

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

func TestResolveEndpointUsesResolverOrder(t *testing.T) {
	v4 := netip.MustParseAddr("192.0.2.1")
	v6 := netip.MustParseAddr("2001:db8::1")
	for _, answers := range [][]netip.Addr{{v6, v4}, {v4, v6}} {
		peers := []Peer{{Endpoint: new("vpn_peer:51820")}}
		hosts := lookupEndpointHosts(t.Context(), peers, func(_ context.Context, network, host string) ([]netip.Addr, error) {
			if network != "ip" || host != "vpn_peer" {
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

func TestEndpointResolutionRetries(t *testing.T) {
	addr := netip.MustParseAddr("192.0.2.1")
	temporary := &net.DNSError{Name: "peer.test", Err: "server misbehaving", IsTemporary: true}
	missing := &net.DNSError{Name: "peer.test", Err: "no such host", IsNotFound: true}
	for _, tc := range []struct {
		name, setting string
		failure       error
		wantCalls     int
		wantErr       error
	}{
		{"default", "unset", temporary, 3, nil},
		{"two retries", "2", temporary, 3, nil},
		{"one retry", "1", temporary, 2, temporary},
		{"no retries", "0", temporary, 1, temporary},
		{"unlimited retries", "infinity", temporary, 3, nil},
		{"permanent failure", "infinity", missing, 1, missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WG_ENDPOINT_RESOLUTION_RETRIES", tc.setting)
			if tc.setting == "unset" {
				if err := os.Unsetenv("WG_ENDPOINT_RESOLUTION_RETRIES"); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				peers := []Peer{{Endpoint: new("peer.test:53")}, {Endpoint: new("peer.test:51820")}}
				answers := lookupEndpointHosts(t.Context(), peers, func(context.Context, string, string) ([]netip.Addr, error) {
					calls++
					if calls < 3 {
						return nil, tc.failure
					}
					return []netip.Addr{addr}, nil
				})
				got := answers["peer.test"]
				if calls != tc.wantCalls || !errors.Is(got.err, tc.wantErr) || (tc.wantErr == nil && got.addr != addr) {
					t.Fatalf("got %d calls, address %s, error %v", calls, got.addr, got.err)
				}
			})
		})
	}
}

func TestEndpointRetryBudget(t *testing.T) {
	t.Setenv("WG_ENDPOINT_RESOLUTION_RETRIES", "infinity")
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		answers := lookupEndpointHosts(t.Context(), []Peer{{Endpoint: new("peer.test:53")}}, func(context.Context, string, string) ([]netip.Addr, error) {
			calls++
			return nil, &net.DNSError{IsTemporary: true}
		})
		if calls < 2 || time.Since(start) != endpointResolutionTimeout || !errors.Is(answers["peer.test"].err, context.DeadlineExceeded) {
			t.Fatalf("unlimited retries took %s, calls %d, error %v", time.Since(start), calls, answers["peer.test"].err)
		}
	})
}

func TestInvalidEndpointRetrySetting(t *testing.T) {
	for _, invalid := range []string{"-1", "3s", "2147483648"} {
		t.Setenv("WG_ENDPOINT_RESOLUTION_RETRIES", invalid)
		answers := lookupEndpointHosts(t.Context(), []Peer{{Endpoint: new("peer.test:53")}}, func(context.Context, string, string) ([]netip.Addr, error) {
			t.Fatal("looked up a host with an invalid retry count")
			return nil, nil
		})
		if err := answers["peer.test"].err; err == nil || !strings.Contains(err.Error(), "WG_ENDPOINT_RESOLUTION_RETRIES") {
			t.Fatalf("invalid setting %q produced %v", invalid, err)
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

func TestLargeEndpointBatchLeavesTimeForReconciliation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const slowHosts = 161
		peers := make([]Peer, slowHosts)
		for i := range peers {
			peers[i].Endpoint = new("slow" + strconv.Itoa(i) + ".example:51820")
		}
		peers = append(peers, Peer{Endpoint: new("ready.example:51820")}, Peer{Endpoint: new("192.0.2.1:51820")})
		ready := netip.MustParseAddrPort("192.0.2.1:51820")
		start := time.Now()
		hosts := lookupEndpointHosts(t.Context(), peers, func(ctx context.Context, _, host string) ([]netip.Addr, error) {
			if host == "ready.example" {
				return []netip.Addr{ready.Addr()}, nil
			}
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
		want := desiredPeer{key: live.PublicKey, endpoint: &Peer{Endpoint: &tc.endpoint}, live: &live}
		update, changed, err := want.changes(nil)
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
	update, _, err := peer.changes(nil)
	if err != nil || update.Endpoint == nil || update.Endpoint.AddrPort() != want {
		t.Fatalf("peer update endpoint = %v, error %v", update.Endpoint, err)
	}
	peer.live = &wgtypes.Peer{PublicKey: peer.key, Endpoint: &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 51820}}
	if _, changed, err := peer.changes(nil); err != nil || changed {
		t.Fatalf("matching live IPv4 endpoint requested an update: changed %t, error %v", changed, err)
	}
}

func TestSavedEndpoint(t *testing.T) {
	for _, tc := range []struct{ endpoint, address string }{
		{" [192.0.2.10] : domain # office ", "192.0.2.10:53"},
		{"192.0.2.10:0000053", "192.0.2.10:53"},
		{"2001:db8::1:51820", "[2001:db8::1]:51820"},
		{"fe80::1%1:domain", "[fe80::1%1]:53"},
		{"::ffff:192.0.2.1:53", "192.0.2.1:53"},
		{"192.0.2.01:51820", "192.0.2.1:51820"},
		{"0300.0.2.010:51820", "192.0.2.8:51820"},
		{"0xC0.0x0201:51820", "192.0.2.1:51820"},
		{"192.0.513:51820", "192.0.2.1:51820"},
		{"3221225985:51820", "192.0.2.1:51820"},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			want := netip.MustParseAddrPort(tc.address)
			peers := []Peer{{PublicKey: (wgtypes.Key{1}).String(), AllowedIPs: []netip.Prefix{}, Endpoint: &tc.endpoint}}
			if err := ValidatePeers(peers); err != nil {
				t.Fatal(err)
			}
			if addr, err := resolveEndpoint(tc.endpoint, nil); err != nil || addr != want {
				t.Fatalf("literal endpoint without DNS = %v, error %v", addr, err)
			}
			paths, err := ProposedEndpoints(t.Context(), peers, nil, nil)
			if err != nil || len(paths) != 1 || paths[0] != want {
				t.Fatalf("preflight endpoints = %v, error %v", paths, err)
			}
			checked, ok := peers[0].CheckedEndpoint()
			replacement := Peer{Endpoint: &tc.endpoint}
			if !ok || checked.Endpoint != tc.endpoint || replacement.UseCheckedEndpoint(checked) != nil {
				t.Fatalf("could not reuse checked endpoint %+v", checked)
			}
			peer := desiredPeer{key: wgtypes.Key{1}, endpoint: &replacement}
			update, _, err := peer.changes(nil)
			if err != nil || update.Endpoint == nil || update.Endpoint.AddrPort() != want {
				t.Fatalf("live endpoint = %v, error %v", update.Endpoint, err)
			}
		})
	}
}

func TestNumericLookingEndpointAliases(t *testing.T) {
	for _, alias := range []string{"0xC0.edge", "0x100000000"} {
		host, _, err := splitEndpoint(alias + ":51820")
		if err != nil || host != alias {
			t.Errorf("DNS alias %q parsed as %q, error %v", alias, host, err)
		}
	}
}

func TestInvalidEndpointRejectedByValidationAndPreflight(t *testing.T) {
	for _, endpoint := range []string{
		"", ":51820", "192.0.2.1:0", "[::1]:65536", "127.0.0.1:wg-unknown-udp-service", "127.0.0.1:domain\n",
		"999.1.1.1:51820", "192.0.2.08:51820", "192.65535.1:51820", "4294967296:51820",
		"2001:db8::g:51820", "2001:db8::1:65536", "fe80::1%bad%scope:51820", "[2001:db8::1:51820",
	} {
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
	update, _, err := p.changes(nil)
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
	batch, err := desired.peerUpdates(nil)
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
	// Reconciliation must retain the results even if its parent is canceled.
	hosts := lookupEndpointHosts(ctx, peers, func(context.Context, string, string) ([]netip.Addr, error) {
		t.Error("queried DNS again after preflight")
		return nil, context.Canceled
	})
	for i := range peers {
		p := desiredPeer{endpoint: &peers[i]}
		if update, _, err := p.changes(hosts); i == 0 && err == nil || i != 0 && (err != nil || update.Endpoint == nil) {
			t.Fatalf("peer %d did not reuse its endpoint resolution: %+v (%v)", i, update, err)
		}
	}
}
