//go:build simhost

package network

import (
	"encoding/json"
	"errors"
	"io"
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
			a := m.begin(reconciliation{Name: "wg0"}, apply, input.Clients)
			if a.observe() != Unknown {
				t.Fatal("expected an inconclusive observation")
			}
			if err := os.Remove(fault); err != nil {
				t.Fatal(err)
			}
			input.RoutingTable = "auto"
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
					if err := m.ApplySettings("wg0", input); err != ErrPendingDefaultRoutes {
						t.Fatalf("%s: expected a staged table change: %v", step.name, err)
					}
				} else if err := m.ReconcileAccess("wg0", input, nil); err != nil {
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
			saved := savedSettings{desiredConfig: input.desired(), Kind: vpn.WireGuard}
			proposal := restartProposal{coldProposal: coldProposal{savedSettings: saved, Fingerprint: strings.Repeat("a", 64)}}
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
				grants := saved.grants()
				request = send(&dataResponse{Token: request.Token, Grants: &grants}).(dataRequest)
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
	input.RoutingTable, input.MTU = "100", 1300
	input.Hooks.PostDown = "true"
	old := simulatedPeer(1, "10.8.0.2", "fd08::2", "192.0.2.0/24")
	input.Clients = []ClientSettings{old}
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
	input.RoutingTable, input.MTU = "200", 1400
	next := simulatedPeer(2, "10.8.0.3", "fd08::3", "192.0.2.0/24")
	input.Clients = []ClientSettings{next}
	saved, err := input.parseConfig()
	if err != nil {
		t.Fatal(err)
	}
	g := m.generation("wg0")
	u, err := g.planUpdate("wg0", saved)
	if err != nil || u.routeErr != nil {
		t.Fatalf("plan table move: %v / %v", err, u.routeErr)
	}
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("read-routes"), 0600); err != nil {
		t.Fatal(err)
	}
	plan, routeErr, applyErr := m.applyLive(g.runtime.record, &u)
	if applyErr != nil || routeErr == nil || !strings.Contains(routeErr.Error(), "read-routes") || plan == nil || plan.table.id != 200 || g.base.table.id != 100 {
		t.Fatalf("expected a hard route failure after the peer update: %v / %v", routeErr, applyErr)
	}
	check := func(path, table, mtu, peer string) {
		t.Helper()
		data, err := os.ReadFile(path)
		config := string(data)
		if err != nil || !strings.Contains(config, "Table = "+table+"\n") || !strings.Contains(config, "MTU = "+mtu+"\n") ||
			strings.Count(config, "[Peer]") != 1 || !strings.Contains(config, "PublicKey = "+peer+"\n") {
			t.Fatalf("expected table %s, MTU %s and peer %s in %s: %v", table, mtu, peer, path, err)
		}
	}
	public := filepath.Join(simhost.Dir, "wg0.conf")
	private := filepath.Join(simhost.Dir, ".wg-easy", "down-configs", "wg0.conf")
	// With the route dump still unavailable the old hook export must survive.
	if err := m.exportLiveUpdate("wg0", u.live, plan, true); err == nil || !strings.Contains(err.Error(), "read-routes") {
		t.Fatalf("expected a failed snapshot: %v", err)
	}
	check(private, "100", "1300", old.PublicKey)
	check(public, "200", "1400", next.PublicKey)
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	// Retrying only the snapshot cannot complete the move or advance the baseline.
	if err := m.exportLiveUpdate("wg0", u.live, plan, true); err != nil {
		t.Fatal(err)
	}
	check(private, "100", "1300", next.PublicKey)
	check(public, "200", "1400", next.PublicKey)
}

func TestPostDownRepairsServingEndpointSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name               string
		duringPreDown, fix bool
	}{
		{"repair existing", false, true},
		{"leave existing unreadable", false, false},
		{"repair after PreDown", true, true},
		{"leave unreadable after PreDown", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, input := simulatedTunnel(t)
			t.Setenv("WG_TEST_HOST", simhost.Dir)
			input.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2")}
			const path = `"$WG_TEST_HOST/.wg-easy/go-learned-wg0"`
			input.Hooks.PreDown = "true"
			if tc.duringPreDown {
				input.Hooks.PreDown = `umask 077 && mv "$WG_TEST_HOST/roamed" "$WG_TEST_HOST/link.json" && echo '{' > ` + path
			}
			command := "cp"
			if tc.fix {
				command = "mv"
			}
			input.Hooks.PostDown = command + " " + path + ` "$WG_TEST_HOST/post-down"`
			StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
			original, err := simhost.Read()
			if err != nil || original == nil || len(original.Device.Peers) != 1 {
				t.Fatalf("missing serving peer: %v", err)
			}
			endpoint := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 8), Port: 51821}
			original.Device.Peers[0].Endpoint = endpoint
			snapshot := filepath.Join(simhost.Dir, ".wg-easy", "go-learned-wg0")
			if tc.duringPreDown {
				// The initial admission sees a silent peer. Only the final
				// device read can carry its address past the failed snapshot.
				roamed, err := json.Marshal(original)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(simhost.Dir, "roamed"), roamed, 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := original.Write(); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(snapshot, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			input.Hooks = hooks.Commands{}
			input.Device.ListenPort = 51901
			ticket, err := m.PrepareStart("wg0", vpn.WireGuard, true, true, nil, input)
			if data, readErr := os.ReadFile(filepath.Join(simhost.Dir, "post-down")); readErr != nil || strings.TrimSpace(string(data)) != "{" {
				t.Fatalf("PostDown did not receive the unreadable snapshot: %v (restart: %v)", readErr, err)
			}
			if !tc.fix {
				if ticket != "" || !errors.Is(err, io.ErrUnexpectedEOF) || !strings.Contains(err.Error(), "endpoints") {
					t.Fatalf("unrepaired snapshot authorized replacement: %q, %v", ticket, err)
				}
				if link, err := simhost.Read(); err != nil || link != nil {
					t.Fatalf("unexpected link after failed admission: %v", err)
				}
				return
			}
			if err != nil || ticket == "" {
				t.Fatalf("repaired snapshot rejected: %v", err)
			}
			if _, err := m.Activate("wg0", vpn.WireGuard, ticket); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(snapshot)
			var hints state.LearnedEndpoints
			if err != nil || json.Unmarshal(data, &hints) != nil || hints.Peers[input.Clients[0].PublicKey].String() != endpoint.String() {
				t.Fatalf("replacement lost the fresh observation: %v (%v)", hints.Peers, err)
			}
			if link, err := simhost.Read(); err != nil || link == nil || !link.Up || link.Device.ListenPort != 51901 ||
				len(link.Device.Peers) != 1 || link.Device.Peers[0].Endpoint != nil {
				t.Fatalf("expected a passive peer on the new listener: %v", err)
			}
		})
	}
}

func TestRecoverRenamedEndpointSnapshot(t *testing.T) {
	const path = `"$WG_TEST_HOST/.wg-easy/go-learned-wg-new"`
	const observe = `cat ` + path + ` >> "$WG_TEST_HOST/hook"`
	const repair = observe + ` && mv "$WG_TEST_HOST/repaired" ` + path
	const corrupt = `printf '{' > ` + path
	for _, tc := range []struct {
		name, preDown, postDown                 string
		prepared, unrepaired, closeBeforeRepair bool
	}{
		{name: "PreDown", preDown: repair},
		{name: "PostDown", postDown: repair},
		{name: "prepared PreDown", preDown: repair, prepared: true},
		{name: "prepared PostDown", postDown: repair, prepared: true},
		{name: "during PreDown", preDown: corrupt, postDown: repair, prepared: true},
		{name: "unrepaired", postDown: observe, unrepaired: true},
		{name: "unrepaired PostDown close", postDown: observe, unrepaired: true, closeBeforeRepair: true},
		{name: "unrepaired PreDown close", preDown: observe, unrepaired: true, closeBeforeRepair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, input := simulatedTunnel(t)
			t.Setenv("WG_TEST_HOST", simhost.Dir)
			input.Hooks = hooks.Commands{PreDown: tc.preDown, PostDown: tc.postDown}
			peer := simulatedPeer(1, "10.8.0.2", "fd08::2")
			other := simulatedPeer(2, "10.8.0.3", "fd08::3")
			input.Clients = []ClientSettings{peer, other}
			StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
			original, err := simhost.Read()
			if err != nil || original == nil || len(original.Device.Peers) != 2 {
				t.Fatalf("read serving peers: %v", err)
			}
			roamed := netip.MustParseAddrPort("198.51.100.8:51821")
			original.Device.Peers[0].Endpoint = net.UDPAddrFromAddrPort(roamed)
			if err := original.Write(); err != nil {
				t.Fatal(err)
			}
			snapshot := filepath.Join(simhost.Dir, ".wg-easy", "go-learned-wg-new")
			if tc.preDown != corrupt {
				if err := os.WriteFile(snapshot, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			hints := state.LearnedEndpoints{Namespace: original.Namespace, Peers: map[string]netip.AddrPort{
				other.PublicKey: netip.MustParseAddrPort("198.51.100.9:51821"),
			}}
			data, err := json.Marshal(hints)
			if err != nil {
				t.Fatal(err)
			}
			repairedFile := filepath.Join(simhost.Dir, "repaired")
			if err := os.WriteFile(repairedFile, data, 0600); err != nil {
				t.Fatal(err)
			}
			input.Hooks = hooks.Commands{}
			// A previously admitted proposal can still be present when
			// recovery selects another name. Its ticket will be discarded.
			if tc.prepared {
				if _, err := m.PrepareRestart("wg0", nil, input); err != nil {
					t.Fatal(err)
				}
			}
			err = m.Recover("wg-new", true)
			if tc.unrepaired {
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("unrepaired snapshot accepted: %v", err)
				}
				if err := m.Recover("wg-new", true); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("retry ignored the failed repair: %v", err)
				}
				if tc.closeBeforeRepair {
					if err := m.Close(); err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Fatal(err)
					}
					m = NewManager(simhost.Dir)
					t.Cleanup(func() {
						if err := m.Close(); err != nil {
							t.Error(err)
						}
					})
				}
				if err := os.Rename(repairedFile, snapshot); err != nil {
					t.Fatal(err)
				}
				err = m.Recover("wg-new", true)
			}
			if ran, readErr := os.ReadFile(filepath.Join(simhost.Dir, "hook")); readErr != nil || string(ran) != "{" {
				t.Fatalf("hook did not see the unreadable snapshot exactly once: %q, %v (recovery: %v)", ran, readErr, err)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.StartTunnel("wg-new", vpn.WireGuard, input); err != nil {
				t.Fatal(err)
			}
			hints.Peers[peer.PublicKey] = roamed
			data, err = os.ReadFile(snapshot)
			var got state.LearnedEndpoints
			if err != nil || json.Unmarshal(data, &got) != nil || !maps.Equal(got.Peers, hints.Peers) {
				t.Fatalf("renamed tunnel lost endpoint hints: %v (%v)", got.Peers, err)
			}
		})
	}
}

func TestSuspendedDefaultOwner(t *testing.T) {
	m, s := simulatedTunnel(t)
	gateway := simulatedPeer(1, "10.8.0.2", "fd08::2", "0.0.0.0/0")
	retired := simulatedPeer(2, "10.8.0.3", "fd08::3")
	s.Clients = []ClientSettings{gateway, retired}
	StartPublishedForTest(t, m, "wg0", vpn.WireGuard, s)
	s.RoutingTable = "auto"
	if err := m.ApplySettings("wg0", s); !errors.Is(err, ErrPendingDefaultRoutes) {
		t.Fatalf("stage automatic gateway: %v", err)
	}
	fault := filepath.Join(simhost.Dir, "fault")
	if err := os.WriteFile(fault, []byte("read-device"), 0600); err != nil {
		t.Fatal(err)
	}
	s.Clients = []ClientSettings{gateway}
	if err := m.ReconcileAccess("wg0", s, nil, retired.PublicKey); !errors.Is(err, ErrAccessPending) || !m.generation("wg0").base.rebuild {
		t.Fatalf("expected suspended revocation: %v", err)
	}
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	if err := m.RecoverServing("wg0", s, retired.PublicKey); err != nil && !errors.Is(err, ErrPendingDefaultRoutes) {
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
