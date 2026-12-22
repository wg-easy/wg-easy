//go:build simhost

package network

import (
	"encoding/json"
	"errors"
	"fmt"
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

func TestRecoveryPreservesDraftJournal(t *testing.T) {
	for _, tc := range []struct {
		scenario, name, fields string
	}{
		{"alternate name only", "wg0", ""},
		{"wildcard name", "wg-old+", `,"linkGroup":24`},
		{"unidentified filter", "wg0", `,"linkGroup":24,"filtering":true`},
		{"unidentified PostUp guard", "wg0", `,"linkGroup":24,"postUpGuard":true`},
		{"unscoped gateway restore", "wg0", `,"linkGroup":24,"gateway":{"filters":[{"kind":"restore-mark"}]}`},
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

// A pre-upgrade Go manager's marker for this owner, namespace, index 2 and group 1.
const oldGoMarker = `{"name":"wg0","generation":"wg-easy-7d479783-e113-ae0b-8fd6-6173e04735f3"}`

func previousGoVolume(t *testing.T) (*Manager, Startup, string) {
	t.Helper()
	m, input := simulatedTunnel(t)
	dir := filepath.Join(simhost.Dir, ".wg-easy")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go-link-owner"), []byte("12345678901234567890123456789012"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WG_TEST_HOST", simhost.Dir)
	return m, input, filepath.Join(dir, "failed-post-up")
}

func interruptedTunnel(t *testing.T, postDown string) (*Manager, Startup, string) {
	t.Helper()
	m, input, marker := previousGoVolume(t)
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
	return fresh, input, marker
}

func TestRecoveryKeepsMissingHookInput(t *testing.T) {
	fresh, _, _ := interruptedTunnel(t, `echo "$CONFIG_FILE" >> "$WG_TEST_HOST/paths"; test ! -e "$CONFIG_FILE"`)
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

func TestPreviousManagerHookInput(t *testing.T) {
	for _, tc := range []struct {
		name, phase, extra string
		private, want      string
	}{
		{"public", "ready", "", "", "public"},
		{"staged", "ready", "", "serving", "serving"},
		{"reverted after PreDown", "ready", `,"privateDownConfig":true`, "", "public"},
		{"pinned", "deleting", `,"privateDownConfig":true`, "serving", "serving"},
		{"missing pinned", "deleting", `,"privateDownConfig":true`, "", ""},
		{"interrupted PostDown", "PostDown", `,"privateHookConfig":true`, "serving", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, marker := previousGoVolume(t)
			dir := filepath.Dir(marker)
			public := filepath.Join(simhost.Dir, "wg0.conf")
			private := filepath.Join(dir, "down-configs", "wg0.conf")
			const command = `echo "$CONFIG_FILE" >> "$WG_TEST_HOST/seen"; if test -f "$CONFIG_FILE"; then cat "$CONFIG_FILE" >> "$WG_TEST_HOST/seen"; fi`
			record := fmt.Sprintf(`{"owner":"12345678901234567890123456789012","namespace":"simulated","name":"wg0","index":2,"linkGroup":1,"phase":%q,"postDown":%q%s}`, tc.phase, command, tc.extra)
			if err := os.WriteFile(filepath.Join(dir, "go-hooks-wg0"), []byte(record), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(public, []byte("public"), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.private != "" {
				if err := os.Mkdir(filepath.Dir(private), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(private, []byte(tc.private), 0600); err != nil {
					t.Fatal(err)
				}
			}
			path := private
			if tc.want == "public" {
				path = public
			}
			seen := filepath.Join(simhost.Dir, "seen")
			want := path + "\n" + tc.want
			if tc.phase == "PostDown" {
				// The command left a partial effect before the previous worker died.
				want = path + "\n"
				if err := os.WriteFile(seen, []byte(want), 0600); err != nil {
					t.Fatal(err)
				}
				if err := m.Recover("wg0", false); !errors.Is(err, ErrHookHold) {
					t.Fatalf("interrupted PostDown escaped inspection: %v", err)
				}
			} else if err := m.Recover("wg0", false); err != nil {
				t.Fatal(err)
			}
			if err := m.Recover("wg0", tc.phase == "PostDown"); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(seen); err != nil || string(data) != want {
				t.Fatalf("unexpected PostDown input or replay: %q, %v", data, err)
			}
			if _, err := os.Stat(private); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("private input after recovery: %v", err)
			}
		})
	}
}

func TestRecoveryVerifiesPreviousGoMarker(t *testing.T) {
	fresh, input, marker := interruptedTunnel(t, `echo down >> "$WG_TEST_HOST/ran-down"`)
	for _, invalid := range []string{
		`{"name":"wg0","generation":"wg-easy-12345678-1234-1234-1234-123456789012"}`,
		strings.Replace(oldGoMarker, "wg0", "wg1", 1),
		oldGoMarker + "{",
		oldGoMarker + strings.Repeat(" ", 4097-len(oldGoMarker)),
		strings.TrimSuffix(oldGoMarker, "}") + `,"failedDownHook":"PostDown"}`,
		strings.TrimSuffix(oldGoMarker, "}") + `,"failedDownHook":"unknown"}`,
		strings.TrimSuffix(oldGoMarker, "}") + `,"failedDownHook":"PostDown","failedDownHook":""}`,
	} {
		if err := os.WriteFile(marker, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if err := fresh.Recover("wg0", false); !errors.Is(err, ErrHookHold) || !fresh.Outcome("wg0").InspectionHold {
			t.Fatalf("unverified marker authorized teardown: %.120s, %v", invalid, err)
		}
		if data, err := os.ReadFile(marker); err != nil || string(data) != invalid {
			t.Fatalf("inspection marker replaced: %v", err)
		}
		if live, err := simhost.Read(); err != nil || live == nil || !live.Up || fresh.Outcome("wg0").Ready {
			t.Fatalf("held generation disturbed or adopted: %v, %v", live, err)
		}
	}
	if err := os.WriteFile(marker, []byte(oldGoMarker), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Recover("wg0", false); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(simhost.Dir, "ran-down")); err != nil || string(data) != "down\n" {
		t.Fatalf("unexpected shutdown hook effects: %q, %v", data, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered generation left its old marker: %v", err)
	}
	StartPublishedForTest(t, fresh, "wg0", vpn.WireGuard, input)
}

func TestLegacyMarkerCannotIdentifyUnjournaledLink(t *testing.T) {
	fresh, _, marker := interruptedTunnel(t, "")
	if err := os.WriteFile(marker, []byte(oldGoMarker), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(filepath.Dir(marker), "go-hooks-wg0")); err != nil {
		t.Fatal(err)
	}
	for _, manual := range []bool{false, true} {
		if err := fresh.Recover("wg0", manual); !errors.Is(err, ErrForeignLink) {
			t.Fatalf("marker authorized removal without a journal: %v", err)
		}
		if live, err := simhost.Read(); err != nil || live == nil || !live.Up {
			t.Fatalf("unverified link disturbed: %v (%v)", live, err)
		}
		if data, err := os.ReadFile(marker); err != nil || string(data) != oldGoMarker {
			t.Fatalf("lost hold on collision: %q (%v)", data, err)
		}
	}
}

func TestHeldJournalSurvivesUpgradeAndRename(t *testing.T) {
	fresh, input, marker := interruptedTunnel(t, `echo ran >> "$WG_TEST_HOST/post"; exit 1`)
	if err := os.WriteFile(marker, []byte(oldGoMarker), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Recover("wg-new", true); !errors.Is(err, ErrHookHold) || !strings.Contains(err.Error(), "PostDown failed") {
		t.Fatalf("explicit recovery acknowledged a new failure: %v", err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != oldGoMarker {
		t.Fatalf("updated a pre-upgrade marker: %s (%v)", data, err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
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
	if err := fresh.Recover("wg-new", true); err != nil {
		t.Fatal(err)
	}
	StartPublishedForTest(t, fresh, "wg-new", vpn.WireGuard, input)
	if data, err := os.ReadFile(filepath.Join(simhost.Dir, "post")); err != nil || string(data) != "ran\n" {
		t.Fatalf("unexpected PostDown effects: %s (%v)", data, err)
	}
}

func TestStartupInspectsMarkerChangedByPostUp(t *testing.T) {
	for _, contents := range []string{"{", oldGoMarker} {
		t.Run(contents, func(t *testing.T) {
			m, input, marker := previousGoVolume(t)
			input.Hooks.PostUp = `umask 077; printf '` + contents + `' > "$WG_TEST_HOST/.wg-easy/failed-post-up"`
			if _, err := m.StartTunnel("wg0", vpn.WireGuard, input); !errors.Is(err, ErrHookHold) || m.Outcome("wg0").Ready {
				t.Fatalf("new inspection marker ignored: %v", err)
			}
			if data, err := os.ReadFile(marker); err != nil || string(data) != contents {
				t.Fatalf("new marker replaced: %q, %v", data, err)
			}
		})
	}
}

func TestInterruptedRecoveryChecksOriginalMarker(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%t", changed), func(t *testing.T) {
			m, input, marker := previousGoVolume(t)
			input.Hooks.PreDown = `echo ran >> "$WG_TEST_HOST/runs" && echo lookup > "$WG_TEST_HOST/fault"`
			expected := oldGoMarker
			if changed {
				input.Hooks.PreDown += ` && printf ' ' >> "$WG_TEST_HOST/.wg-easy/failed-post-up"`
				expected += " "
			}
			StartPublishedForTest(t, m, "wg0", vpn.WireGuard, input)
			if err := os.WriteFile(marker, []byte(oldGoMarker), 0600); err != nil {
				t.Fatal(err)
			}
			if err := m.Recover("wg0", false); err == nil || !strings.Contains(err.Error(), "lookup") {
				t.Fatalf("expected interruption after PreDown: %v", err)
			}
			checkMarker := func() {
				t.Helper()
				if data, err := os.ReadFile(marker); err != nil || string(data) != expected {
					t.Fatalf("unexpected hold after PreDown: %q, %v", data, err)
				}
			}
			checkMarker()
			if err := m.owner.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(simhost.Dir, "fault")); err != nil {
				t.Fatal(err)
			}
			fresh := NewManager(simhost.Dir)
			defer fresh.Close()
			if changed {
				if err := fresh.Recover("wg0", false); !errors.Is(err, ErrHookHold) || !fresh.Outcome("wg0").InspectionHold {
					t.Fatalf("changed marker acknowledged after interruption: %v", err)
				}
				checkMarker()
			}
			if err := fresh.Recover("wg0", changed); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("marker survived completed recovery: %v", err)
			}
			if data, err := os.ReadFile(filepath.Join(simhost.Dir, "runs")); err != nil || string(data) != "ran\n" {
				t.Fatalf("unexpected PreDown effects: %q, %v", data, err)
			}
		})
	}
}

func TestRecoveryInspectsMarkerChangedByPostDown(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, change string
		manual               bool
	}{
		{"automatic", "", "{", false},
		{"manual", "", "{", true},
		{"manual oversized", strings.Repeat("x", 4097), "{", true},
		{"changed matching marker", oldGoMarker, " ", false},
		{"manual changed matching marker", oldGoMarker, " ", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh, _, marker := interruptedTunnel(t, `umask 077; echo down >> "$WG_TEST_HOST/ran-down" && printf '`+tc.change+`' >> "$WG_TEST_HOST/.wg-easy/failed-post-up"`)
			if tc.prefix != "" {
				if err := os.WriteFile(marker, []byte(tc.prefix), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, acknowledge := range []bool{tc.manual, false} {
				if err := fresh.Recover("wg0", acknowledge); !errors.Is(err, ErrHookHold) || !fresh.Outcome("wg0").InspectionHold {
					t.Fatalf("new inspection marker ignored: %v", err)
				}
				if data, err := os.ReadFile(marker); err != nil || string(data) != tc.prefix+tc.change {
					t.Fatalf("new marker replaced: %q, %v", data, err)
				}
			}
			if err := fresh.Recover("wg0", true); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(simhost.Dir, "ran-down")); err != nil || string(data) != "down\n" {
				t.Fatalf("unexpected shutdown hook effects: %q, %v", data, err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("acknowledged hold left a rollback marker: %v", err)
			}
		})
	}
}

func TestRetiredLegacyMarker(t *testing.T) {
	fresh, input, marker := interruptedTunnel(t, "")
	file := filepath.Join(simhost.Dir, ".wg-easy", "go-hooks-wg0")
	record, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(string(record), "simulated", "other namespace", 1)), 0600); err != nil {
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
	checkAbsent := func() {
		t.Helper()
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected legacy marker: %v", err)
		}
	}
	checkAbsent()
	if err := fresh.Recover("wg0", false); err != nil {
		t.Fatal(err)
	}
	checkAbsent()
	// Older Go managers also left a marker naming the archived generation.
	archives, err := filepath.Glob(filepath.Join(filepath.Dir(file), "retired-wg-easy-*.conf"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("expected the archived shutdown configuration: %v (%v)", archives, err)
	}
	generation := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(archives[0]), "retired-"), ".conf")
	retired := fmt.Sprintf(`{"name":"wg0","generation":%q,"retired":true}`, generation)
	// Even a complete, matching retired record must fit within the limit.
	padded := retired + strings.Repeat(" ", 4096-len(retired))
	if err := os.WriteFile(marker, []byte(padded+" "), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Recover("wg0", false); !errors.Is(err, ErrHookHold) || !fresh.Outcome("wg0").InspectionHold {
		t.Fatalf("oversized retired marker bypassed inspection: %v", err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != padded+" " {
		t.Fatalf("inspection lost the oversized marker: %v", err)
	}
	if err := os.WriteFile(marker, []byte(padded), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Recover("wg0", false); err != nil {
		t.Fatalf("bounded retired marker blocked recovery: %v", err)
	}
	// Reusing the name must leave a pre-existing retired marker untouched.
	input.Hooks.PreDown = "true"
	StartPublishedForTest(t, fresh, "wg0", vpn.WireGuard, input)
	checkUnchanged := func() {
		t.Helper()
		if data, err := os.ReadFile(marker); err != nil || string(data) != padded {
			t.Fatalf("changed the archived marker: %v", err)
		}
	}
	checkUnchanged()
	if err := fresh.Stop("wg0"); err != nil {
		t.Fatal(err)
	}
	checkUnchanged()
	// Removing the archive leaves a marker that can no longer be accounted for.
	if err := os.Remove(strings.TrimSuffix(archives[0], ".conf")); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Recover("wg0", false); !errors.Is(err, ErrHookHold) {
		t.Fatalf("unverified retired marker bypassed inspection: %v", err)
	}
	checkUnchanged()
	if err := fresh.Recover("wg0", true); err != nil {
		t.Fatal(err)
	}
	checkAbsent()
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
	plan, routeErr, applyErr := m.applyLive(g.runtime.record, &u, nil)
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
			replacement, err := m.RestartTunnel("wg0", vpn.WireGuard, input)
			if data, readErr := os.ReadFile(filepath.Join(simhost.Dir, "post-down")); readErr != nil || strings.TrimSpace(string(data)) != "{" {
				t.Fatalf("PostDown did not receive the unreadable snapshot: %v (restart: %v)", readErr, err)
			}
			if !tc.fix {
				if replacement != nil || !errors.Is(err, io.ErrUnexpectedEOF) || !strings.Contains(err.Error(), "endpoints") {
					t.Fatalf("unrepaired snapshot authorized replacement: %t, %v", replacement != nil, err)
				}
				if link, err := simhost.Read(); err != nil || link != nil {
					t.Fatalf("unexpected link after failed admission: %v", err)
				}
				return
			}
			if err != nil || replacement == nil {
				t.Fatalf("repaired snapshot rejected: %v", err)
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
			// recovery selects another name. No proposal survives that change.
			if tc.prepared {
				if _, err := m.PrepareRestart("wg0", input); err != nil {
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
