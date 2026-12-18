//go:build simhost

package api_test

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func TestSimulatedTransportMark(t *testing.T) {
	m := simulatedManager(t)
	call, closeSession := session(t, m)
	startServing(t, call, servingSettings())
	closeSession()
	control, err := m.WireGuardControl("wg0")
	if err != nil {
		t.Fatal(err)
	}
	for _, mark := range []uint32{51820, 0} {
		device, err := control.Open(t.Context(), "wg0")
		if err != nil {
			t.Fatal(err)
		}
		err = device.SetMark(mark)
		device.Release()
		if err != nil {
			t.Fatal(err)
		}
		if stats, err := control.Stats(t.Context(), "wg0"); err != nil || stats.FirewallMark != int(mark) {
			t.Fatalf("fresh observation after setting mark %d: %+v (%v)", mark, stats, err)
		}
	}
}

func TestSimulatedDepartingScope(t *testing.T) {
	m := simulatedManager(t)
	call, _ := session(t, m)
	base := servingSettings()
	startServing(t, call, base)
	delete(base, "name")
	l, err := simhost.Read()
	if err != nil || l == nil {
		t.Fatalf("missing serving generation: %v", err)
	}
	link, err := net.InterfaceByIndex(l.Index)
	if err != nil {
		t.Skipf("need a resolvable local zone with simulated index %d", l.Index)
	}
	base["fingerprint"] = strings.Repeat("a", 64)
	for _, zone := range []string{link.Name, strconv.Itoa(link.Index)} {
		base["clients"].([]message)[0]["serverEndpoint"] = "[2001:db8::2%" + zone + "]:51821"
		token := begin(t, call, "restart", "replacement")
		r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": token, "replacement": base}})
		if !strings.Contains(r.Error, "departing interface") || r.Outcome.Generation != network.Retained {
			t.Fatalf("departing scope %s: %+v", zone, r)
		}
	}
}

func transportSettings() message {
	s := servingSettings()
	delete(s, "name")
	s["clients"].([]message)[0]["serverEndpoint"] = "198.51.100.1:51821"
	return s
}

func saveTransport(t *testing.T, call func(string, message) reply, s message, fault string) reply {
	t.Helper()
	if err := os.WriteFile(filepath.Join(simhost.Dir, "fault"), []byte(fault), 0600); err != nil {
		t.Fatal(err)
	}
	token := begin(t, call, "save", "serving")
	return call("tunnel.reconcile", message{"name": "wg0", "intent": "save", "resume": message{"token": token, "serving": s}})
}

func TestTransportRollbackAfterLostAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name, fault   string
		padding, junk int
	}{
		{"unconfirmed write", "after:configure", 64, 3},
		{"unchanged padding", "after:configure", 32, 3},
		{"confirmed transport", "after:mtu", 16, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			s := transportSettings()
			s["kind"] = vpn.AmneziaWG
			s["device"].(message)["amnezia"] = message{"S4": 32, "Jc": 3, "Jmin": 8, "Jmax": 24}
			startServing(t, call, s)
			s["device"].(message)["amnezia"] = message{"S4": tc.padding, "Jc": 8, "Jmin": 8, "Jmax": 24}
			s["clients"].([]message)[0]["serverEndpoint"] = "192.0.2.1:51821"
			r := saveTransport(t, call, s, tc.fault)
			if !strings.Contains(r.Error, tc.fault) || !r.Outcome.Ready || r.Outcome.Next != network.Sync {
				t.Fatalf("lost acknowledgement: %+v", r)
			}
			live, err := simhost.Read()
			if err != nil || live == nil || live.MTU != 1408 || live.Device.S4 != 32 || live.Device.Jc != tc.junk {
				t.Fatalf("expected serving MTU, S4=32 and Jc=%d after rollback: %v", tc.junk, err)
			}
			// A padding increase moves peers before writing the transport.
			if tc.padding > 32 && (len(live.Device.Peers) != 1 || live.Device.Peers[0].Endpoint.String() != "192.0.2.1:51821") {
				t.Fatal("rollback reverted the completed peer update")
			}
		})
	}
}

func TestAutomaticMTUAfterLostManualAck(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		want       int
	}{
		{"automatic", vpn.WireGuard, 1440},
		{"WireGuard PostUp", vpn.WireGuard, 1450},
		{"unpadded AmneziaWG PostUp", vpn.AmneziaWG, 1450},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call, _ := session(t, simulatedManager(t))
			s := transportSettings()
			s["kind"] = tc.kind
			if tc.want == 1450 {
				s["hooks"] = message{"postUp": `cd "$WG_TEST_HOST" && sed 's/"MTU":1440/"MTU":1450/' link.json > changed && mv changed link.json`}
			}
			startServing(t, call, s)
			if l, err := simhost.Read(); err != nil || l == nil || l.MTU != tc.want {
				t.Fatalf("expected serving MTU %d before save: %v", tc.want, err)
			}
			log := filepath.Join(simhost.Dir, "effects")
			if err := os.WriteFile(log, nil, 0600); err != nil {
				t.Fatal(err)
			}
			s["mtu"] = 1300
			if r := saveTransport(t, call, s, "after:mtu"); !strings.Contains(r.Error, "after:mtu") || !r.Outcome.Ready || r.Outcome.Next != network.Sync {
				t.Fatalf("expected a lost acknowledgement: %+v", r)
			}
			if l, err := simhost.Read(); err != nil || l == nil || l.MTU != tc.want {
				t.Fatalf("expected automatic MTU after losing both write acknowledgements: %v", err)
			}
			// A rejected write leaves the same final MTU as a successful rollback.
			// Check both changes before the retry can mask a missing effect.
			effects, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			var writes []string
			for line := range strings.SplitSeq(string(effects), "\n") {
				if value, ok := strings.CutPrefix(line, "mtu "); ok {
					writes = append(writes, value)
				}
			}
			if !slices.Equal(writes, []string{"1300", strconv.Itoa(tc.want)}) {
				t.Fatalf("expected a manual write followed by rollback to %d, got %v", tc.want, writes)
			}
			s["mtu"] = 0
			if r := saveTransport(t, call, s, ""); r.Error != "" {
				t.Fatal(r.Error)
			}
			if l, err := simhost.Read(); err != nil || l == nil || l.MTU != tc.want {
				t.Fatalf("expected serving MTU after reverting: %v", err)
			}
		})
	}
}

func TestAutomaticMTUReflectsIPv6Minimum(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	s := transportSettings()
	if err := os.WriteFile(filepath.Join(simhost.Dir, "uplink"), []byte(`{"prefix":"198.51.100.0/24","mtu":1300}`), 0600); err != nil {
		t.Fatal(err)
	}
	s["disableIpv6"] = true
	startServing(t, call, s)
	if l, err := simhost.Read(); err != nil || l == nil || l.MTU != 1240 {
		t.Fatalf("expected initial IPv4-only MTU 1240: %v", err)
	}
	s["disableIpv6"] = false
	if r := saveTransport(t, call, s, ""); r.Error != "" {
		t.Fatal(r.Error)
	}
	if r := call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain"}); r.Error != "" {
		t.Fatal(r.Error)
	}
	if l, err := simhost.Read(); err != nil || l == nil || l.MTU != 1280 {
		t.Fatalf("expected dual-stack MTU 1280: %v", err)
	}
}

func TestPostUpMTULimitsLivePadding(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	s := transportSettings()
	s["kind"] = vpn.AmneziaWG
	s["hooks"] = message{"postUp": `cd "$WG_TEST_HOST" && sed 's/"MTU":1440/"MTU":1430/' link.json > changed && mv changed link.json`}
	startServing(t, call, s)
	for _, padding := range []int{8, 64} {
		s["device"].(message)["amnezia"] = message{"S4": padding}
		r := saveTransport(t, call, s, "")
		if padding == 8 && r.Error != "" || padding == 64 && !strings.Contains(r.Error, "PostUp MTU 1430") {
			t.Fatalf("padding %d: %+v", padding, r)
		}
		if l, err := simhost.Read(); err != nil || l == nil || l.MTU != 1430 || l.Device.S4 != 8 {
			t.Fatalf("expected retained MTU 1430 with S4=8: %v", err)
		}
	}
}

func TestPostUpMTULimitsEndpointMove(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	s := transportSettings()
	s["kind"] = vpn.AmneziaWG
	s["hooks"] = message{"postUp": `cd "$WG_TEST_HOST" && sed 's/"MTU":1440/"MTU":1370/' link.json > changed && mv changed link.json`}
	startServing(t, call, s)
	s["device"].(message)["amnezia"] = message{"S4": 64}
	if r := saveTransport(t, call, s, ""); r.Error != "" {
		t.Fatal(r.Error)
	}
	path := filepath.Join(simhost.Dir, "uplink")
	if err := os.WriteFile(path, []byte(`{"prefix":"192.0.2.0/24","mtu":1450}`), 0600); err != nil {
		t.Fatal(err)
	}
	s["clients"].([]message)[0]["serverEndpoint"] = "192.0.2.1:51821"
	if r := saveTransport(t, call, s, ""); !strings.Contains(r.Error, "PostUp MTU 1370") || !r.Outcome.Ready {
		t.Fatalf("unsafe move with unchanged padding: %+v", r)
	}
	check := func(endpoint string) {
		t.Helper()
		l, err := simhost.Read()
		if err != nil || l == nil || l.MTU != 1370 || l.Device.S4 != 64 || len(l.Device.Peers) != 1 || l.Device.Peers[0].Endpoint.String() != endpoint {
			t.Fatalf("expected PostUp MTU and S4 at %s: %v", endpoint, err)
		}
	}
	check("198.51.100.1:51821")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if r := saveTransport(t, call, s, ""); r.Error != "" {
		t.Fatal(r.Error)
	}
	check("192.0.2.1:51821")
}

func TestPendingTransportChecksServingEndpointPaths(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	s := transportSettings()
	s["kind"] = vpn.AmneziaWG
	s["device"].(message)["amnezia"] = message{
		"S1": 12, "S2": 12, "S3": 12, "S4": 64,
		"HeaderProtectionKey": "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
	}
	startServing(t, call, s)
	// Clearing kernel header protection stages both the unpadded transport
	// and its manual MTU. Subsequent peer saves still use S4=64 and MTU 1376.
	s["device"].(message)["amnezia"] = message{}
	s["mtu"] = 1280
	if r := saveTransport(t, call, s, ""); r.Error != "" || r.Outcome.RestartCause != network.Transport {
		t.Fatalf("stage reset: %+v", r)
	}
	peer := s["clients"].([]message)[0]
	peer["serverEndpoint"] = "192.0.2.1:51821"
	const site = "203.0.113.0/24"
	peer["serverAllowedIps"] = []string{site}
	check := func(endpoint string) {
		t.Helper()
		l, err := simhost.Read()
		if err != nil || l == nil || l.MTU != 1376 || l.Device.S4 != 64 || l.Device.HeaderProtectionKey == nil ||
			len(l.Device.Peers) != 1 || l.Device.Peers[0].Endpoint.String() != endpoint ||
			!slices.ContainsFunc(l.Device.Peers[0].AllowedIPs, func(ip net.IPNet) bool { return ip.String() == site }) {
			t.Fatalf("expected serving transport and live grants at %s: %v", endpoint, err)
		}
	}
	for _, path := range []struct{ mtu, failure string }{
		{"1400", "below the IPv6 minimum"},
		{"1450", "serving MTU 1376 exceeds the path limit 1326"},
		{"1500", ""},
	} {
		if err := os.WriteFile(filepath.Join(simhost.Dir, "uplink"), []byte(`{"prefix":"192.0.2.0/24","mtu":`+path.mtu+`}`), 0600); err != nil {
			t.Fatal(err)
		}
		r := saveTransport(t, call, s, "")
		if !r.Outcome.Ready || r.Outcome.RestartCause != network.Transport {
			t.Fatalf("lost pending reset on path %s: %+v", path.mtu, r)
		}
		if path.failure != "" {
			if !strings.Contains(r.Error, path.failure) || !strings.Contains(r.Error, "S4=64") || r.Outcome.Next != network.Sync {
				t.Fatalf("expected rejection on path %s: %+v", path.mtu, r)
			}
			check("198.51.100.1:51821")
			continue
		}
		if r.Error != "" || r.Outcome.Next != network.Maintain {
			t.Fatalf("compatible move: %+v", r)
		}
		check("192.0.2.1:51821")
	}
}

func TestPaddingIncreaseWaitsForPeerMove(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	s := transportSettings()
	s["kind"] = vpn.AmneziaWG
	// The old path allows MTU 1290 without padding, and only 1278 with S4=12.
	if err := os.WriteFile(filepath.Join(simhost.Dir, "uplink"), []byte(`{"prefix":"198.51.100.0/24","mtu":1350}`), 0600); err != nil {
		t.Fatal(err)
	}
	startServing(t, call, s)
	s["device"].(message)["amnezia"] = message{"S4": 12, "HeaderProtectionKey": "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}
	s["clients"].([]message)[0]["serverEndpoint"] = "192.0.2.1:51821"
	// A failed peer write leaves the old path in use. Enabling header
	// protection first would make rollback require an entirely new link.
	r := saveTransport(t, call, s, "before:peers")
	if !strings.Contains(r.Error, "before:peers") || !strings.Contains(r.Error, "below the IPv6 minimum") || !r.Outcome.Ready || r.Outcome.Next != network.Sync {
		t.Fatalf("rejection on the retained path: %+v", r)
	}
	live, err := simhost.Read()
	if err != nil || live == nil || live.Device.S4 != 0 || live.Device.HeaderProtectionKey != nil || live.MTU != 1290 || len(live.Device.Peers) != 1 || live.Device.Peers[0].Endpoint.String() != "198.51.100.1:51821" {
		t.Fatalf("failed move changed the original transport: %v", err)
	}
	if r := saveTransport(t, call, s, ""); r.Error != "" {
		t.Fatal(r.Error)
	}
	updated, err := simhost.Read()
	if err != nil || updated == nil || updated.Index != live.Index || updated.Device.S4 != 12 || updated.Device.HeaderProtectionKey == nil || updated.MTU != 1428 || len(updated.Device.Peers) != 1 || updated.Device.Peers[0].Endpoint.String() != "192.0.2.1:51821" {
		t.Fatalf("moving to the wider path failed: %v", err)
	}
}

func TestRebuildPreservesPendingTransportReset(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	s := transportSettings()
	s["kind"] = vpn.AmneziaWG
	protected := message{"S4": 64, "HeaderProtectionKey": "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}
	s["device"].(message)["amnezia"] = protected
	startServing(t, call, s)
	s["device"].(message)["amnezia"] = message{}
	if r := saveTransport(t, call, s, ""); r.Error != "" || !r.Outcome.RestartRequired || r.Outcome.RestartCause != network.Transport {
		t.Fatalf("stage reset: %+v", r)
	}

	// A failed unfiltered withdrawal forces a rebuild on the old transport.
	key := s["clients"].([]message)[0]["publicKey"].(string)
	s["clients"] = []message{}
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("before:peers"), 0600); err != nil {
		t.Fatal(err)
	}
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "revokedKeys": []string{key}})
	token := requestToken(t, r, "serving")
	r = call("tunnel.reconcile", message{"name": "wg0", "intent": "revoke", "resume": message{"token": token, "serving": s}})
	if !strings.Contains(r.Error, "before:peers") || r.Outcome.Next != network.Rebuild {
		t.Fatalf("failed withdrawal: %+v", r)
	}
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	token = begin(t, call, "maintain", "rebuild")
	r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain", "resume": message{"token": token, "serving": s}})
	token = requestToken(t, r, "grants")
	r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain", "resume": message{"token": token, "grants": s}})
	o := r.Outcome
	if r.Error != "" || !o.Ready || !o.AccessConfirmed || o.Generation != network.Restored || o.Next != network.Sync ||
		!o.RestartRequired || o.StagedOnly || o.RestartCause != network.Transport || o.Terminal == nil || o.Terminal.RestartReason != network.ErrPendingTransport.Error() {
		t.Fatalf("lost pending transport reset after grant refresh: %+v, report %+v", r, o.Terminal)
	}
	live, err := simhost.Read()
	if err != nil || live == nil || live.Device.HeaderProtectionKey == nil || live.Device.S4 != 64 || len(live.Device.Peers) != 0 {
		t.Fatalf("expected the previous transport with current grants: %v", err)
	}
	s["device"].(message)["amnezia"] = protected
	if r := saveTransport(t, call, s, ""); r.Error != "" || r.Outcome.RestartRequired || r.Outcome.RestartCause != "" || r.Outcome.Next != network.Maintain {
		t.Fatalf("compatible live save left a pending reset: %+v", r)
	}
}

func TestKernelHeaderRollbackRebuildKeepsRevocation(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	s := transportSettings()
	s["kind"] = vpn.AmneziaWG
	// Removing the sole peer raises the automatic MTU, so the lost
	// acknowledgement comes after enabling kernel header protection.
	if err := os.WriteFile(filepath.Join(simhost.Dir, "uplink"), []byte(`{"prefix":"198.51.100.0/24","mtu":1400}`), 0600); err != nil {
		t.Fatal(err)
	}
	startServing(t, call, s)
	s["device"].(message)["amnezia"] = message{"S4": 64, "HeaderProtectionKey": "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}
	s["clients"] = []message{}
	r := saveTransport(t, call, s, "after:mtu")
	if !strings.Contains(r.Error, "restoring transport padding requires a fresh device") || r.Outcome.Next != network.Rebuild {
		t.Fatalf("unrecoverable in-place rollback: %+v", r)
	}
	if err := os.Remove(filepath.Join(simhost.Dir, "fault")); err != nil {
		t.Fatal(err)
	}
	token := begin(t, call, "maintain", "rebuild")
	r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain", "resume": message{"token": token, "serving": s}})
	token = requestToken(t, r, "grants")
	r = call("tunnel.reconcile", message{"name": "wg0", "intent": "maintain", "resume": message{"token": token, "grants": s}})
	if r.Error != "" || r.Outcome.Next != network.Sync || !r.Outcome.Ready {
		t.Fatalf("expected a live retry on the previous transport: %+v", r)
	}
	live, err := simhost.Read()
	if err != nil || live == nil || live.Device.HeaderProtectionKey != nil || live.Device.S4 != 0 || len(live.Device.Peers) != 0 || live.MTU != 1420 {
		t.Fatalf("expected the previous transport with current grants: %v", err)
	}
}
