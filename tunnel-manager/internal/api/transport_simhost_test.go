//go:build simhost

package api_test

import (
	"net"
	"os"
	"path/filepath"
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

func TestAutomaticMTUAfterLostManualAck(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	s := transportSettings()
	startServing(t, call, s)
	s["mtu"] = 1300
	if r := saveTransport(t, call, s, "after:mtu"); !strings.Contains(r.Error, "after:mtu") {
		t.Fatalf("expected a lost acknowledgement: %+v", r)
	}
	if l, err := simhost.Read(); err != nil || l == nil || l.MTU != 1300 {
		t.Fatalf("manual MTU never reached the device: %v", err)
	}
	s["mtu"] = 0
	if r := saveTransport(t, call, s, ""); r.Error != "" {
		t.Fatal(r.Error)
	}
	if l, err := simhost.Read(); err != nil || l == nil || l.MTU != 1440 {
		t.Fatalf("expected automatic MTU 1440 after reverting: %v", err)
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

func TestKernelHeaderRollbackRebuildKeepsRevocation(t *testing.T) {
	call, _ := session(t, simulatedManager(t))
	s := transportSettings()
	s["kind"] = vpn.AmneziaWG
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
