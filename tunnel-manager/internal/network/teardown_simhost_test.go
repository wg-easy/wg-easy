//go:build simhost

package network

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func simulatedTunnel(t *testing.T) (*Manager, Startup) {
	t.Helper()
	dir := t.TempDir()
	previous := simhost.Dir
	simhost.Dir = dir
	t.Cleanup(func() { simhost.Dir = previous })
	m := NewManager(dir)
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	input := Startup{Settings: Settings{
		Network:  &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd08::/64"},
		Device:   &vpn.DeviceSettings{PrivateKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAE=", ListenPort: 51820},
		Firewall: &firewall.Config{Enabled: new(false)}, RoutingTable: "off", Clients: []ClientSettings{},
	}}
	return m, input
}

func TestShutdownBudgetIncludesDispatchDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, s := simulatedTunnel(t)
		_, disconnect, end := m.OpenSession()
		StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
		// Ending the session after dispatch drains must not restart the clock.
		disconnect()
		time.Sleep(2 * time.Second)
		end()
		time.Sleep(6 * time.Second)

		if err := m.Close(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("close after the shutdown budget expired: %v", err)
		}
		if link, err := simhost.Read(); err != nil || link == nil {
			t.Fatalf("expected a tunnel awaiting recovery: %v", err)
		}
		fresh := NewManager(simhost.Dir)
		defer fresh.Close()
		if err := fresh.Recover("wg0", false); err != nil {
			t.Fatal(err)
		}
		if link, err := simhost.Read(); err != nil || link != nil {
			t.Fatalf("recovered tunnel after interrupted shutdown: %+v, %v", link, err)
		}
	})
}

func TestRecoveryFinishesPrivateCleanupAfterPostDown(t *testing.T) {
	m, input := simulatedTunnel(t)
	t.Setenv("WG_TEST_HOST", simhost.Dir)
	input.Hooks.PostDown = `echo down >> "$WG_TEST_HOST/runs"; rm "$CONFIG_FILE"; mkdir -p "$CONFIG_FILE/obstacle"`
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
	if err := m.Close(); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("expected blocked cleanup: %v", err)
	}
	private := filepath.Join(simhost.Dir, ".wg-easy", "down-configs", "wg0.conf")
	if err := os.Remove(filepath.Join(private, "obstacle")); err != nil {
		t.Fatal(err)
	}
	recoverAfterPublisherLoss(t)
	if _, err := os.Stat(private); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private input after recovery: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(simhost.Dir, "runs")); err != nil || string(data) != "down\n" {
		t.Fatalf("unexpected PostDown effects: %q, %v", data, err)
	}
}

func prepareSimulatedRestart(t *testing.T) (*Manager, *Status, Startup, *startPlan) {
	t.Helper()
	const name = "wg0"
	m, input := simulatedTunnel(t)
	original, err := m.StartTunnel(name, vpn.WireGuard, input)
	if err != nil {
		t.Fatal(err)
	}
	input.Device.ListenPort = 51901
	proposal, err := m.PrepareRestart(name, input)
	if err != nil || proposal == nil {
		t.Fatalf("warm restart preparation: %v", err)
	}
	return m, original, input, proposal
}

func TestRestartRetriesAdmissionAfterTeardownLookupFailure(t *testing.T) {
	m, original, input, proposal := prepareSimulatedRestart(t)
	name := original.Name
	// Fail the first observation in teardown, after admission has passed.
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("lookup"), 0600); err != nil {
		t.Fatal(err)
	}
	err := m.recover(name, true, proposal)
	if clearErr := os.Remove(fault); clearErr != nil {
		t.Fatal(clearErr)
	}
	if err == nil || !strings.Contains(err.Error(), "lookup") {
		t.Fatalf("expected teardown lookup failure: %v", err)
	}
	if err := os.WriteFile(filepath.Join(simhost.Dir, "occupied"), []byte("51901"), 0600); err != nil {
		t.Fatal(err)
	}
	if prepared, err := m.PrepareStart(name, vpn.WireGuard, input); prepared != nil || !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("retry skipped the new port conflict: prepared %t, error %v", prepared != nil, err)
	}
	link, err := simhost.Read()
	if err != nil || link == nil || link.Group != original.group || link.Device.ListenPort != 51820 || !m.ServingReady(t.Context(), name) {
		t.Fatalf("retry lost the original listener: %v", err)
	}
}

func TestRestorationRetriesFailedDepartureObservation(t *testing.T) {
	m, input := simulatedTunnel(t)
	t.Setenv("WG_TEST_HOST", simhost.Dir)
	// The port probe after PostDown rejects the replacement and the
	// following lookup cannot confirm the departed generation.
	input.Hooks.PostDown = `echo 51901 > "$WG_TEST_HOST/occupied"; echo lookup-after-index > "$WG_TEST_HOST/fault"`
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
	input.Device.ListenPort = 51901
	input.Hooks.PostDown = ""
	_, err := m.RestartTunnel("wg0", vpn.WireGuard, input)
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("expected a PostDown port conflict: %v", err)
	}
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	if o := m.Outcome("wg0"); o.Terminal == nil || o.Terminal.State != "previous" || o.Generation != Unknown || !o.RestorePending || o.Ready {
		t.Fatalf("unexpected outcome without a final observation: %+v", o)
	}
	if err := m.Maintain("wg0", input); err != nil {
		t.Fatalf("maintenance could not recheck departure: %v", err)
	}
	link, err := simhost.Read()
	if err != nil || link == nil || link.Device.ListenPort != 51820 || !m.ServingReady(t.Context(), "wg0") {
		t.Fatalf("expected the original listener to be restored: %v", err)
	}
}

func TestUnreadableJournalStillSuspendsWarmRestart(t *testing.T) {
	m, original, _, proposal := prepareSimulatedRestart(t)
	name := original.Name
	path := filepath.Join(simhost.Dir, ".wg-easy", "go-hooks-"+name)
	record, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	err = m.recover(name, true, proposal)
	if restoreErr := os.WriteFile(path, record, 0600); restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if err == nil || m.Ready(t.Context(), name) || m.generation(name).runtime.record != nil {
		t.Fatalf("unreadable journal must leave teardown pending: %v", err)
	}
	if link, err := simhost.Read(); err != nil || link == nil || link.Group != original.group || link.Up {
		t.Fatalf("original generation was not suspended: %v", err)
	}
	if err := m.Recover(name, false); err != nil {
		t.Fatalf("could not resume the repaired journal: %v", err)
	}
}

// The caller owns the wire buffer. Reusing its slice while the worker waits
// for SQLite must not change the targeted keys or authorize a retired grant.
func TestReconciliationPinsRemovalTargets(t *testing.T) {
	const name = "wg0"
	const retired = "Hh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4="
	m, input := simulatedTunnel(t)
	StartPublishedForTest(t, m, name, vpn.WireGuard, input)
	keys := []string{retired}
	result, err := m.Reconcile(ReconcileRequest{Name: name, Intent: maintain, RevokedKeys: keys})
	request, ok := result.(dataRequest)
	if err != nil || !ok || request.Kind != requestServing {
		t.Fatalf("expected serving settings request: %v (%v)", result, err)
	}
	keys[0] = "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	input.Clients = []ClientSettings{{Client: firewall.Client{
		ID: 1, PublicKey: retired, IPv4Address: "10.8.0.2", IPv6Address: "fd08::2",
	}}}
	answer := ReconcileRequest{Name: name, Intent: maintain, Resume: &dataResponse{
		Token: request.Token, Serving: &savedSettings{Settings: input.Settings, Kind: vpn.WireGuard},
	}}
	replacement := answer
	replacement.RevokedKeys = keys
	if _, err := m.Reconcile(replacement); !errors.Is(err, ErrInvalidReconcile) {
		t.Fatalf("resume replaced the removal targets: %v", err)
	}
	_, err = m.Reconcile(answer)
	if !errors.Is(err, errRetiredGrant) || !errors.Is(err, ErrAccessPending) {
		t.Fatalf("expected conflicting grant to be rejected: %v", err)
	}
	if o := m.Outcome(name); o.AccessConfirmed || o.AccessProof != nil || o.Ready {
		t.Fatalf("retired grant was confirmed: %+v", o)
	}
	if link, err := simhost.Read(); err != nil || link == nil || link.Up || len(link.Device.Peers) != 0 {
		t.Fatalf("expected suspended generation with no grants: %v", err)
	}
}

// A legacy row may supply no usable WireGuard keys. The application still
// needs a proof covering that exact empty set before it can retire the row.
func TestLegacyRemovalWithoutValidKeys(t *testing.T) {
	const name = "wg0"
	m, _ := simulatedTunnel(t)
	_, err := m.Reconcile(ReconcileRequest{Name: name, Intent: maintain, RevokedKeys: []string{"legacy invalid"}})
	sum := sha256.Sum256([]byte("removed\n"))
	want := AccessProof{Kind: "removed", Fingerprint: hex.EncodeToString(sum[:])}
	o := m.Outcome(name)
	if err != nil || o.Terminal == nil || o.Generation != Absent || !o.AccessConfirmed || o.AccessProof == nil || *o.AccessProof != want {
		t.Fatalf("expected proof for empty removal set: %+v (%v)", o, err)
	}
	result, err := m.Reconcile(ReconcileRequest{Name: name, Intent: maintain})
	if req, ok := result.(dataRequest); err != nil || !ok || req.Kind != requestCold || m.Outcome(name).AccessProof != nil {
		t.Fatalf("expected a fresh cold request without the old proof: %v (%v)", result, err)
	}
}

func TestSimulatedAdmissionCancellation(t *testing.T) {
	m, input := simulatedTunnel(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := create(ctx, "wg0", vpn.WireGuard, "", 1, &restartDriver{kind: vpn.WireGuard}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled creation: %v", err)
	}
	if files, err := os.ReadDir(simhost.Dir); err != nil || len(files) != 0 {
		t.Fatalf("canceled creation changed the host: %v (%v)", files, err)
	}
	s, err := input.startConfig("wg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.checkInitialMTU(ctx, "wg0", &mtuInputs{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled MTU probe: %v", err)
	}
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
	b, err := m.linkBatch("wg0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lookupContext(ctx, 0, "wg0"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled lookup: %v", err)
	}
	if err := ensureAddress(ctx, b.index, defaultIPv4); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled address: %v", err)
	}
	if _, err := (routeTable{id: 600}).read(ctx, b.index, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled dump: %v", err)
	}
	b.ctx = ctx
	if _, err := new(routePlan).syncRoutes(b, nil, routeState{{600, false}: {defaultIPv4: true}}, routeEndpoints{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled route: %v", err)
	}
	l, err := simhost.Read()
	if err != nil || l == nil || len(l.Defaults) != 0 || len(l.Addresses) != 2 {
		t.Fatalf("canceled effects changed the host: %v", err)
	}
}

func TestSimulatedDefaultWithdrawal(t *testing.T) {
	m, input := simulatedTunnel(t)
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
	link, err := m.linkBatch("wg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(simhost.Dir, "default-table"), []byte("601"), 0600); err != nil {
		t.Fatal(err)
	}
	desired := routeState{{600, false}: {defaultIPv4: true}, {600, true}: {defaultIPv6: true}}
	p := routePlan{entries: desired}
	for _, withdraw := range []bool{false, true} {
		if withdraw {
			delete(desired, routeTable{600, false})
		}
		if pending, err := p.syncRoutes(link, nil, desired, routeEndpoints{}); err != nil || pending != nil {
			t.Fatalf("sync: %v / %v", pending, err)
		}
		l, err := simhost.Read()
		if err != nil || l == nil {
			t.Fatalf("missing link: %v", err)
		}
		v4, exists := l.Defaults[defaultIPv4]
		if exists == withdraw || (exists && v4 != 600) || l.Defaults[defaultIPv6] != 600 {
			t.Fatalf("defaults after withdrawal=%t: %v", withdraw, l.Defaults)
		}
		if table, err := simhost.DefaultTable(); err != nil || table != 601 {
			t.Fatalf("operator default moved: %d (%v)", table, err)
		}
	}
}

func writeSimulatedHints(t *testing.T, path string, peers map[string]netip.AddrPort) {
	t.Helper()
	data, err := json.Marshal(state.LearnedEndpoints{Namespace: "simulated", Peers: peers})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestUnchangedSnapshotAcrossRestartAndShutdown(t *testing.T) {
	m, input := simulatedTunnel(t)
	input.Hooks.PreDown = "true"
	input.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2")}
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
	endpoint := netip.MustParseAddrPort("192.0.2.1:51820")
	hints := map[string]netip.AddrPort{input.Clients[0].PublicKey: endpoint}
	if err := roamedLink(t, input.Clients[0].PublicKey, endpoint).Write(); err != nil {
		t.Fatal(err)
	}
	if err := m.MaintainRoutes("wg0"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(simhost.Dir, ".wg-easy", "go-learned-wg0")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		if got, err := os.Stat(path); err != nil || !os.SameFile(before, got) || !got.ModTime().Equal(before.ModTime()) {
			t.Fatalf("snapshot changed: %v, %v", got, err)
		}
		checkSimulatedHints(t, path, hints)
	}
	if err := m.MaintainRoutes("wg0"); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := m.RestartTunnel("wg0", vpn.WireGuard, input); err != nil {
		t.Fatal(err)
	}
	check()
	// A newer copy under a former name still matches the current file.
	former := filepath.Join(simhost.Dir, ".wg-easy", "go-learned-wg-old")
	writeSimulatedHints(t, former, hints)
	newer := before.ModTime().Add(time.Minute)
	if err := os.Chtimes(former, newer, newer); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := os.Stat(former); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("obsolete snapshot after shutdown: %v", err)
	}
}

func TestTeardownAfterSnapshotWriteFailure(t *testing.T) {
	// Isolate the process-wide file size limit from Go's test log.
	const child = "WG_TEST_LIMIT_SNAPSHOT"
	scenario := os.Getenv(child)
	if scenario == "" {
		for _, scenario := range []string{"migration", "failed PreDown", "shutdown"} {
			t.Run(scenario, func(t *testing.T) {
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTeardownAfterSnapshotWriteFailure$")
				cmd.Env = append(os.Environ(), child+"="+scenario)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("teardown subprocess: %v\n%s", err, out)
				}
			})
		}
		return
	}

	m, input := simulatedTunnel(t)
	t.Setenv("WG_TEST_HOST", simhost.Dir)
	input.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2")}
	input.Hooks.PreDown = `mv "$WG_TEST_HOST/snapshot" "$WG_TEST_HOST/.wg-easy/go-learned-wg0"`
	switch scenario {
	case "migration":
		input.Hooks.PreDown = `mv "$WG_TEST_HOST/snapshot" "$WG_TEST_HOST/.wg-easy/go-learned-wg-old"`
	case "failed PreDown":
		input.Hooks.PreDown += "; exit 1"
	}
	input.Hooks.PostDown = `test ! -e "$WG_TEST_HOST/link.json" && echo down >> "$WG_TEST_HOST/runs"`
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)

	if scenario != "migration" {
		// The snapshot installed by PreDown still has .1 for this live peer.
		if err := roamedLink(t, input.Clients[0].PublicKey, netip.MustParseAddrPort("192.0.2.2:51820")).Write(); err != nil {
			t.Fatal(err)
		}
	}
	// Only the updated endpoint snapshot exceeds the temporary file size
	// limit. The hook journal and the initial single-peer save still fit.
	peers := make(map[string]netip.AddrPort)
	for i := 1; i <= 80; i++ {
		peers[(wgtypes.Key{byte(i)}).String()] = netip.MustParseAddrPort("192.0.2.1:51820")
	}
	writeSimulatedHints(t, filepath.Join(simhost.Dir, "snapshot"), peers)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 4096, Max: 4096}); err != nil {
		t.Fatal(err)
	}
	var err error
	switch scenario {
	case "migration":
		_, err = m.RestartTunnel("wg0", vpn.WireGuard, input)
		if !errors.Is(err, ErrRestartRejected) {
			t.Errorf("expected rejection after failed migration: %v", err)
		}
		if link, err := simhost.Read(); err != nil || link == nil || !link.Up {
			t.Errorf("lost serving link: %v, %v", link, err)
		}
		checkSimulatedHints(t, filepath.Join(simhost.Dir, ".wg-easy", "go-learned-wg-old"), peers)
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
	case "failed PreDown":
		_, err = m.RestartTunnel("wg0", vpn.WireGuard, input)
		if !errors.Is(err, ErrHookHold) || !strings.Contains(err.Error(), "PreDown failed") ||
			!m.Outcome("wg0").InspectionHold || !m.HeldTunnelGone("wg0") {
			t.Errorf("expected PreDown inspection hold: %v", err)
		}
	case "shutdown":
		err = m.Close()
		if errors.Is(err, ErrHookHold) {
			t.Errorf("unexpected shutdown hold: %v", err)
		}
	}
	if !errors.Is(err, syscall.EFBIG) {
		t.Errorf("missing endpoint write failure: %v", err)
	}
	if link, err := simhost.Read(); err != nil || link != nil {
		t.Errorf("expected interface removal: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(simhost.Dir, "runs")); err != nil || string(data) != "down\n" {
		t.Errorf("PostDown effects: %q, %v", data, err)
	}
}
