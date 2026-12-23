//go:build simhost

package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func TestMain(m *testing.M) {
	hooks.MaybeRunSupervisor()
	os.Exit(m.Run())
}

func simulatedPeer(id int, v4, v6 string, sites ...string) ClientSettings {
	return ClientSettings{
		Client: firewall.Client{
			ID: id, PublicKey: (wgtypes.Key{byte(id)}).String(), IPv4Address: v4, IPv6Address: v6,
		},
		ServerAllowedIPs: sites,
	}
}

func TestRecoveryRejectsIncompatibleJournal(t *testing.T) {
	for _, tc := range []struct {
		scenario, name, fields string
	}{
		{"unversioned", "wg0", `,"linkGroup":24`},
		{"old hook input", "wg-old", `,"linkGroup":24,"privateDownConfig":true,"postDown":"exit 1"`},
		{"unknown version", "wg0", `,"linkGroup":24,"version":999`},
		{"wildcard name", "wg-old+", `,"linkGroup":24`},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			m, _ := simulatedTunnel(t)
			if err := m.Recover("wg0", false); err != nil {
				t.Fatal(err)
			}
			// A draft journal must never be treated as an absent record on
			// the reserved name, even if a kernel tunnel is unmarked.
			link := simhost.Link{Index: 9, Up: true, Protocol: vpn.WireGuard, Device: wgtypes.Device{Name: "wg0", Type: wgtypes.LinuxKernel}}
			if err := link.Create(); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(simhost.Dir, ".wg-easy")
			owner, err := os.ReadFile(filepath.Join(dir, "go-link-owner"))
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, "go-hooks-"+tc.name)
			record := fmt.Sprintf(`{"owner":%q,"name":%q,"index":9,"namespace":"simulated","phase":"ready"%s}`, owner, tc.name, tc.fields)
			if err := os.WriteFile(file, []byte(record), 0600); err != nil {
				t.Fatal(err)
			}
			for _, intent := range []Intent{boot, restart} {
				if _, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: intent}); err == nil || !strings.Contains(err.Error(), "originating build") {
					t.Fatalf("missing draft cleanup instructions on %s: %v", intent, err)
				}
				if got, err := os.ReadFile(file); err != nil || string(got) != record {
					t.Fatalf("draft journal changed: %q, %v", got, err)
				}
				if live, err := simhost.Read(); err != nil || live == nil || !live.Up || live.Index != link.Index || m.Outcome("wg0").Ready {
					t.Fatalf("draft recovery disturbed or adopted the tunnel: %v, %v", live, err)
				}
			}
		})
	}
}

func interruptedTunnel(t *testing.T, postDown string) (*Manager, Startup) {
	t.Helper()
	m, input := simulatedTunnel(t)
	t.Setenv("WG_TEST_HOST", simhost.Dir)
	input.Hooks.PostDown = postDown
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
	if err := m.owner.Close(); err != nil {
		t.Fatal(err)
	}
	fresh := NewManager(simhost.Dir)
	t.Cleanup(func() {
		if err := fresh.Close(); err != nil {
			t.Error(err)
		}
	})
	return fresh, input
}

func TestRecoveryKeepsMissingHookInput(t *testing.T) {
	fresh, _ := interruptedTunnel(t, `echo "$CONFIG_FILE" >> "$WG_TEST_HOST/paths"; test ! -e "$CONFIG_FILE"`)
	private := filepath.Join(simhost.Dir, ".wg-easy", "down-configs", "wg0.conf")
	if err := os.Remove(private); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(simhost.Dir, "wg0.conf"), []byte("later export"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Recover("wg0", false); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(simhost.Dir, "paths")); err != nil || string(data) != private+"\n" {
		t.Fatalf("PostDown did not keep its private path: %q, %v", data, err)
	}
}

func TestHeldJournalSurvivesRestartAndRename(t *testing.T) {
	fresh, input := interruptedTunnel(t, `echo ran >> "$WG_TEST_HOST/post"; exit 1`)
	if err := fresh.Recover("wg-new", true); !errors.Is(err, ErrHookHold) || !strings.Contains(err.Error(), "PostDown failed") {
		t.Fatalf("explicit recovery acknowledged a new failure: %v", err)
	}
	if err := fresh.Recover("wg-new", false); !errors.Is(err, ErrHookHold) || !fresh.HeldTunnelGone("wg-new") {
		t.Fatalf("lost hold or removal proof on a former name: %v", err)
	}
	input.Hooks.PostDown = ""
	for _, name := range []string{"wg0", "wg-new"} {
		if _, err := fresh.StartTunnel(name, vpn.WireGuard, input); !errors.Is(err, ErrHookHold) {
			t.Fatalf("startup of %s did not report the inspection hold: %v", name, err)
		}
	}
	if _, err := fresh.RestartTunnel("wg-new", vpn.WireGuard, input); err != nil || !fresh.ServingReady(t.Context(), "wg-new") {
		t.Fatalf("manual acknowledgement did not restore service: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(simhost.Dir, "post")); err != nil || string(data) != "ran\n" {
		t.Fatalf("unexpected PostDown effects: %s (%v)", data, err)
	}
}

func TestRecoveryArchivesForeignHookConfig(t *testing.T) {
	fresh, _ := interruptedTunnel(t, "exit 1")
	file := filepath.Join(simhost.Dir, ".wg-easy", "go-hooks-wg0")
	record, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	foreign := []byte(strings.Replace(string(record), "simulated", "other namespace", 1))
	if err := os.WriteFile(file, foreign, 0600); err != nil {
		t.Fatal(err)
	}
	if err := simhost.Remove(); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Recover("wg0", false); err == nil || !strings.Contains(err.Error(), "other namespace") {
		t.Fatalf("recovered a foreign namespace: %v", err)
	}
	if err := fresh.Recover("wg0", true); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Recover("wg0", false); err != nil {
		t.Fatal(err)
	}
	archives, err := filepath.Glob(filepath.Join(filepath.Dir(file), "retired-wg-easy-*.conf"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("expected the archived shutdown configuration: %v (%v)", archives, err)
	}
	checkPending := func(reason string) {
		t.Helper()
		req := ReconcileRequest{Name: "wg0", Intent: maintain, RevokedKeys: []string{(wgtypes.Key{1}).String()}}
		_, err := fresh.Reconcile(req)
		o := fresh.Outcome(req.Name)
		if err == nil || !strings.Contains(err.Error(), reason) || o.Terminal == nil || o.Generation != Unknown || o.AccessConfirmed || o.AccessProof != nil {
			t.Fatalf("expected unverified withdrawal after %s: %+v (%v)", reason, o, err)
		}
	}
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("lookup"), 0600); err != nil {
		t.Fatal(err)
	}
	checkPending("lookup")
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	// Recreate the crash window after archiving but before removing the journal.
	if err := os.WriteFile(file, foreign, 0600); err != nil {
		t.Fatal(err)
	}
	checkPending("other namespace")
}

func TestRecoverUnmarkedKernelTunnel(t *testing.T) {
	for _, kind := range []string{vpn.WireGuard, vpn.AmneziaWG} {
		t.Run(kind, func(t *testing.T) {
			m, _ := simulatedTunnel(t)
			legacy := simhost.Link{Index: 9, Protocol: kind, Device: wgtypes.Device{Name: "wg0", Type: wgtypes.LinuxKernel}}
			if err := legacy.Create(); err != nil {
				t.Fatal(err)
			}
			if err := m.Recover("wg0", false); err != nil {
				t.Fatal(err)
			}
			if live, err := simhost.Read(); err != nil || live != nil {
				t.Fatalf("unmarked tunnel after recovery: %v (%v)", live, err)
			}
		})
	}
}

// A marked generation must match the journal even on the configured name.
// A second installation can use the same name, driver and even the same keys.
func TestRecoveryPreservesOtherGeneration(t *testing.T) {
	for _, kind := range []string{vpn.WireGuard, vpn.AmneziaWG} {
		t.Run(kind, func(t *testing.T) {
			owner, config := simulatedTunnel(t)
			config.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2")}
			StartPublishedForTest(t, owner, "wg0", kind, config)
			other := NewManager(t.TempDir())
			for _, manual := range []bool{false, true} {
				if err := other.Recover("wg0", manual); !errors.Is(err, ErrForeignLink) {
					t.Fatalf("recovery claimed another installation's tunnel (manual %t): %v", manual, err)
				}
			}
			if err := other.Close(); err != nil {
				t.Fatal(err)
			}
			if live, err := simhost.Read(); err != nil || live == nil || !live.Up || len(live.Device.Peers) != 1 || !owner.ServingReady(t.Context(), "wg0") {
				t.Fatalf("collision disturbed the serving tunnel: %v", err)
			}
		})
	}
}

func TestStagedAutoRoutingPreservesOnlyServingDefaultOwners(t *testing.T) {
	const v4, v6 = "0.0.0.0/0", "::/0"
	for _, mode := range []string{"save", "access"} {
		t.Run(mode, func(t *testing.T) {
			m, input := simulatedTunnel(t)
			first := simulatedPeer(1, "10.8.0.2", "fd08::2", v4, v6)
			second := simulatedPeer(2, "10.8.0.3", "fd08::3")
			input.Clients = []ClientSettings{first, second}
			StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
			// The previous command lost its final observation. A missing
			// cache cannot authorize dropping a still-live default.
			fault := filepath.Join(simhost.Dir, "fault")
			if err := os.WriteFile(fault, []byte("read-device"), 0600); err != nil {
				t.Fatal(err)
			}
			input.RoutingTable = "auto"
			err := m.ApplySettings("wg0", input)
			if o := m.Outcome("wg0"); err == nil || o.Terminal == nil || o.Generation != Unknown {
				t.Fatalf("expected an inconclusive observation: %+v (%v)", o, err)
			}
			if err := os.Remove(fault); err != nil {
				t.Fatal(err)
			}
			for _, step := range []struct {
				name          string
				first, second []string
				want          map[string]string
			}{
				{"unchanged", []string{v4, v6}, nil, map[string]string{v4: first.PublicKey, v6: first.PublicKey}},
				{"transfer IPv4", []string{v6}, []string{v4}, map[string]string{v6: first.PublicKey}},
				{"attempt to reclaim IPv4", []string{v4, v6}, nil, map[string]string{v6: first.PublicKey}},
				{"withdraw IPv6", []string{v4}, nil, nil},
			} {
				input.Clients[0].ServerAllowedIPs, input.Clients[1].ServerAllowedIPs = step.first, step.second
				if mode == "save" {
					m.ExpectStagedSave(t, "wg0", input, ErrPendingDefaultRoutes)
				} else if err := m.ReconcileAccess("wg0", input); err != nil {
					t.Fatalf("%s: %v", step.name, err)
				}
				link, err := simhost.Read()
				if err != nil || link == nil || !link.Up || len(link.Defaults) != 0 || len(link.Device.Peers) != 2 {
					t.Fatalf("%s: expected both peers without managed routes: %v", step.name, err)
				}
				owners := make(map[string]string)
				for _, peer := range link.Device.Peers {
					for _, ip := range peer.AllowedIPs {
						if prefix := ip.String(); prefix == v4 || prefix == v6 {
							owners[prefix] = peer.PublicKey.String()
						}
					}
				}
				if !maps.Equal(owners, step.want) {
					t.Fatalf("%s: live default owners %v, want %v", step.name, owners, step.want)
				}
			}
		})
	}
}

func TestRestartDownLinkWithStagedDefault(t *testing.T) {
	for _, mode := range []string{"direct", "retry"} {
		t.Run(mode, func(t *testing.T) {
			m, input := simulatedTunnel(t)
			input.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2")}
			StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
			original, err := simhost.Read()
			if err != nil || original == nil {
				t.Fatalf("read serving link: %v", err)
			}
			original.Up = false
			if err := original.Write(); err != nil {
				t.Fatal(err)
			}
			input.RoutingTable = "600"
			input.Clients[0].ServerAllowedIPs = []string{"0.0.0.0/0"}
			proposal := restartProposal{coldProposal: input.fixtureProposal(vpn.WireGuard)}
			send := func(answer *dataResponse) any {
				t.Helper()
				result, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: restart, Resume: answer})
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			request := send(nil).(dataRequest)
			if mode == "retry" {
				fault := filepath.Join(simhost.Dir, "fault")
				if err := os.WriteFile(fault, []byte("read-device"), 0600); err != nil {
					t.Fatal(err)
				}
				response := dataResponse{Token: request.Token, Replacement: &proposal}
				_, err := m.Reconcile(ReconcileRequest{Name: "wg0", Intent: restart, Resume: &response})
				if err == nil || !strings.Contains(err.Error(), "read-device") || m.Outcome("wg0").Next != Recover {
					t.Fatalf("unverified device admitted: %v", err)
				}
				if err := os.Remove(fault); err != nil {
					t.Fatal(err)
				}
				request = send(nil).(dataRequest)
				request = send(&dataResponse{Token: request.Token, Grants: &proposal.savedSettings}).(dataRequest)
				link, err := simhost.Read()
				if err != nil || link == nil || link.Group != original.Group || link.Up || len(link.Device.Peers) != 1 {
					t.Fatalf("expected the original down link before replacement: %v", err)
				}
				for _, ip := range link.Device.Peers[0].AllowedIPs {
					if ip.String() == "0.0.0.0/0" {
						t.Fatal("granted the pending default before replacement")
					}
				}
			}
			request = send(&dataResponse{Token: request.Token, Replacement: &proposal}).(dataRequest)
			verified := send(&dataResponse{Token: request.Token, Operation: activate, Snapshot: proposal.Fingerprint}).(verifiedLink)
			send(&dataResponse{Token: verified.Request.Token, Operation: activate, Snapshot: proposal.Fingerprint})
			link, err := simhost.Read()
			if err != nil || link == nil || link.Group == original.Group || !link.Up || link.Defaults[defaultIPv4] == 0 || !m.ServingReady(t.Context(), "wg0") {
				t.Fatalf("expected a published replacement with a managed default: %v", err)
			}
		})
	}
}

func TestPartialTableMovePublishesVerifiedDownConfig(t *testing.T) {
	m, input := simulatedTunnel(t)
	t.Setenv("WG_TEST_HOST", simhost.Dir)
	input.RoutingTable, input.MTU = "100", 1300
	input.Hooks.PostDown = `cp "$CONFIG_FILE" "$WG_TEST_HOST/post.conf"`
	input.Device.Amnezia = &vpn.AmneziaSettings{S4: new(64)}
	old := simulatedPeer(1, "10.8.0.2", "fd08::2", "192.0.2.0/24")
	input.Clients = []ClientSettings{old}
	StartPublishedForTest(t, m, "wg0", vpn.AmneziaWG, input)
	input.RoutingTable, input.MTU = "200", 1400
	input.Device.Amnezia = &vpn.AmneziaSettings{S4: new(16)}
	next := simulatedPeer(2, "10.8.0.3", "fd08::3", "192.0.2.0/24")
	input.Clients = []ClientSettings{next}
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("read-routes"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplySettings("wg0", input); err == nil || !strings.Contains(err.Error(), "read-routes") {
		t.Fatalf("expected a route failure: %v", err)
	}
	o := m.Outcome("wg0")
	if o.Intent != save || o.Next != Sync || !o.SyncPending || !o.RestartRequired || o.Terminal == nil ||
		len(o.Terminal.Pending) != 1 || o.Terminal.Pending[0] != Transport {
		t.Fatalf("lost pending table move or transport reset: %+v, report %+v", o, o.Terminal)
	}
	live, err := simhost.Read()
	if err != nil || live == nil || live.Device.S4 != 64 || len(live.Device.Peers) != 1 || live.Device.Peers[0].PublicKey.String() != next.PublicKey {
		t.Fatalf("expected the new peer on the original transport: %v", err)
	}
	type expectedConfig struct{ table, mtu, padding string }
	serving := expectedConfig{table: "100", mtu: "1300", padding: "64"}
	staged := expectedConfig{table: "200", mtu: "1400", padding: "16"}
	check := func(path string, want expectedConfig, peer string) {
		t.Helper()
		data, err := os.ReadFile(path)
		config := string(data)
		if err != nil || !strings.Contains(config, "Table = "+want.table+"\n") || !strings.Contains(config, "MTU = "+want.mtu+"\n") ||
			!strings.Contains(config, "S4 = "+want.padding+"\n") || strings.Count(config, "[Peer]") != 1 || !strings.Contains(config, "PublicKey = "+peer+"\n") {
			t.Fatalf("expected %+v and peer %s in %s: %v", want, peer, path, err)
		}
	}
	public := filepath.Join(simhost.Dir, "wg0.conf")
	private := filepath.Join(simhost.Dir, ".wg-easy", "down-configs", "wg0.conf")
	// With the route dump still unavailable the old hook export must survive.
	check(private, serving, old.PublicKey)
	check(public, staged, next.PublicKey)
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	// A withdrawal refreshes grants without completing the table move.
	if err := m.Revoke("wg0", input, old.PublicKey); err != nil {
		t.Fatal(err)
	}
	if o := m.Outcome("wg0"); !o.SyncPending || !o.AccessConfirmed || o.Terminal == nil || o.Terminal.RestartReason != ErrPendingTransport.Error() {
		t.Fatalf("withdrawal lost pending work: %+v, report %+v", o, o.Terminal)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	check(filepath.Join(simhost.Dir, "post.conf"), serving, next.PublicKey)
	check(public, staged, next.PublicKey)
}

func TestSuspendedDefaultOwner(t *testing.T) {
	m, s := simulatedTunnel(t)
	gateway := simulatedPeer(1, "10.8.0.2", "fd08::2", "0.0.0.0/0")
	retired := simulatedPeer(2, "10.8.0.3", "fd08::3")
	s.Clients = []ClientSettings{gateway, retired}
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
	s.RoutingTable = "auto"
	m.ExpectStagedSave(t, "wg0", s, ErrPendingDefaultRoutes)
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("read-device"), 0600); err != nil {
		t.Fatal(err)
	}
	s.Clients = []ClientSettings{gateway}
	if err := m.Revoke("wg0", s, retired.PublicKey); !errors.Is(err, ErrAccessPending) || !m.generation("wg0").base.rebuild {
		t.Fatalf("expected suspended revocation: %v", err)
	}
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	if err := m.Maintain("wg0", s, retired.PublicKey); err != nil || !m.ServingReady(t.Context(), "wg0") || m.Outcome("wg0").Generation != Restored {
		t.Fatal(err)
	}
	link, err := simhost.Read()
	if err != nil || link == nil || !link.Up || len(link.Device.Peers) != 1 || link.Device.Peers[0].PublicKey.String() != gateway.PublicKey {
		t.Fatalf("unexpected peer after rebuild: %v", err)
	}
	for _, ip := range link.Device.Peers[0].AllowedIPs {
		if ip.String() == "0.0.0.0/0" {
			return
		}
	}
	t.Fatal("suspended rebuild lost the retained gateway")
}

func TestInterruptedRenameFinishesPostDownBeforeRepair(t *testing.T) {
	for _, tc := range []struct {
		intent   Intent
		observed bool
	}{{boot, false}, {boot, true}, {restart, false}, {restart, true}} {
		t.Run(fmt.Sprintf("%s/observed=%t", tc.intent, tc.observed), func(t *testing.T) {
			m, input := simulatedTunnel(t)
			t.Setenv("WG_TEST_HOST", simhost.Dir)
			input.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2"), simulatedPeer(2, "10.8.0.3", "fd08::3")}
			input.Hooks.PostDown = `test ! -e "$WG_TEST_HOST/link.json" && echo "$INTERFACE" >> "$WG_TEST_HOST/runs"`
			StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
			endpoint := netip.MustParseAddrPort("192.0.2.1:51820")
			if tc.observed {
				link, err := simhost.Read()
				if err != nil || link == nil {
					t.Fatalf("serving link: %v", err)
				}
				link.Device.Peers[0].Endpoint = net.UDPAddrFromAddrPort(endpoint)
				if err := link.Write(); err != nil {
					t.Fatal(err)
				}
			}
			// The manager deletes the link but cannot launch the saved command.
			path := os.Getenv("PATH")
			t.Setenv("PATH", simhost.Dir)
			if err := m.Close(); !errors.Is(err, hooks.ErrNotStarted) {
				t.Fatalf("interrupt before PostDown: %v", err)
			}
			t.Setenv("PATH", path)
			if link, err := simhost.Read(); err != nil || link != nil {
				t.Fatalf("expected link removal: %v", err)
			}
			input.Hooks.PostDown = ""
			dest := filepath.Join(simhost.Dir, ".wg-easy", "go-learned-wg-new")
			if err := os.WriteFile(dest, []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
			fresh := NewManager(simhost.Dir)
			_, err := fresh.runFixture(&ReconcileRequest{Name: "wg-new", Intent: tc.intent}, vpn.WireGuard, input, "")
			if err == nil || !strings.Contains(err.Error(), "endpoint snapshot for wg-new") || fresh.Outcome("wg-new").Ready {
				t.Errorf("expected blocked startup: %v", err)
			}
			if link, err := simhost.Read(); err != nil || link != nil {
				t.Errorf("started with corrupt destination: %v", err)
			}
			checkRuns := func() {
				t.Helper()
				if data, err := os.ReadFile(filepath.Join(simhost.Dir, "runs")); err != nil || string(data) != "wg0\n" {
					t.Errorf("PostDown effects: %q, %v", data, err)
				}
			}
			checkRuns()
			if err := fresh.Close(); err == nil || !strings.Contains(err.Error(), "endpoint snapshot for wg-new") {
				t.Fatalf("shutdown lost the pending merge error: %v", err)
			}

			first, second := input.Clients[0].PublicKey, input.Clients[1].PublicKey
			want := map[string]netip.AddrPort{
				first:  netip.MustParseAddrPort("192.0.2.2:51820"),
				second: netip.MustParseAddrPort("192.0.2.3:51820"),
			}
			writeSimulatedHints(t, dest, want)
			if tc.observed {
				want[first] = endpoint
			}
			repaired := NewManager(simhost.Dir)
			defer repaired.Close()
			StartPublishedForTest(t, repaired, "wg-new", vpn.WireGuard, input)
			checkRuns()
			data, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			var got state.LearnedEndpoints
			if err := json.Unmarshal(data, &got); err != nil || !maps.Equal(got.Peers, want) {
				t.Fatalf("merged endpoints: %v, want %v (%v)", got.Peers, want, err)
			}
		})
	}
}
