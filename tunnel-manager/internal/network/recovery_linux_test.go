//go:build !simhost

package network

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"golang.org/x/sys/unix"
)

func EnterNetworkNamespace(t *testing.T) {
	t.Helper()
	runtime.LockOSThread()
	original, err := os.Open("/proc/thread-self/ns/net")
	if err != nil {
		runtime.UnlockOSThread()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := original.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
		runtime.UnlockOSThread()
		if errors.Is(err, unix.EPERM) && os.Getenv("E2E_WG_DRIVER") == "" {
			t.Skip("creating the test network namespace requires CAP_SYS_ADMIN")
		}
		t.Fatalf("create test network namespace: %v", err)
	}
	t.Cleanup(func() {
		if err := unix.Setns(int(original.Fd()), unix.CLONE_NEWNET); err != nil {
			// Exiting the test goroutine discards its locked thread.
			t.Fatalf("restore network namespace: %v", err)
		}
		runtime.UnlockOSThread()
	})
}

func TestMTUInputsPreservePeerEndpoints(t *testing.T) {
	a := netip.MustParseAddrPort("192.0.2.1:51820")
	b := netip.MustParseAddrPort("192.0.2.2:51820")
	paths := routeEndpoints{endpoints: []netip.AddrPort{b, a, b}}
	for range 2 {
		inputs := paths.mtuInputs(3, 10)
		if !slices.Equal(inputs.endpoints, []netip.AddrPort{a, b}) || inputs.unknownEndpoint {
			t.Fatalf("unexpected MTU inputs: %+v", inputs)
		}
	}
	if !slices.Equal(paths.endpoints, []netip.AddrPort{b, a, b}) {
		t.Fatalf("MTU preflight changed the peer endpoints: %v", paths.endpoints)
	}
}

func TestStartedPlanAfterManagerCrash(t *testing.T) {
	EnterNetworkNamespace(t)
	dir := t.TempDir()
	const name = "wg-plan"
	first := NewManager(dir)
	t.Cleanup(func() {
		if err := first.Close(); err != nil {
			t.Error(err)
		}
	})
	input := Startup{
		Network:      &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd08::/64"},
		Device:       &vpn.DeviceSettings{PrivateKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAE=", ListenPort: 51820},
		Firewall:     &firewall.Config{Enabled: new(false)},
		RoutingTable: "off",
		Clients: []ClientSettings{{
			ID: 1, PublicKey: "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			IPv4Address: "10.8.0.2", IPv6Address: "fd08::2",
		}},
		AddressPlan: strings.Repeat("a", 64),
	}
	if _, err := first.StartTunnel(name, "wireguard", input); err == nil {
		t.Fatal("an unprepared start accepted an address plan")
	}
	ticket, err := first.PrepareStart(name, "wireguard", false, false, nil, input)
	if err != nil {
		t.Fatal(err)
	}
	if plan, err := first.StartedPlan(name); err != nil || plan != nil {
		t.Fatalf("preparation alone confirmed a plan: %+v (%v)", plan, err)
	}
	link, err := first.Activate(name, "wireguard", ticket)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := first.StartedPlan(name)
	if err != nil || plan == nil || !plan.Managed || plan.AddressPlan != input.AddressPlan {
		t.Fatalf("started plan = %+v (%v)", plan, err)
	}
	if first.generation(name).runtime.daemon != nil {
		t.Skip("only a kernel link survives the manager")
	}
	// Lose the manager after the final checkpoint and before its reply.
	if err := first.owner.Close(); err != nil {
		t.Fatal(err)
	}
	next := NewManager(dir)
	t.Cleanup(func() {
		if err := next.Close(); err != nil {
			t.Error(err)
		}
	})
	plan, err = next.StartedPlan(name)
	if err != nil || plan == nil || plan.Managed || plan.AddressPlan != input.AddressPlan {
		t.Fatalf("inherited plan = %+v (%v)", plan, err)
	}
	setPeer := func(field, value string) {
		t.Helper()
		if out, err := exec.Command("wg", "set", name, "peer", input.Clients[0].PublicKey, field, value).CombinedOutput(); err != nil {
			t.Fatalf("change peer %s: %s (%v)", field, out, err)
		}
	}
	// The kernel can retain the generation while peer ownership has changed.
	setPeer("allowed-ips", "10.8.0.42/32,fd08::2/128")
	if plan, err := next.StartedPlan(name); err != nil || plan != nil {
		t.Fatalf("stale inherited plan = %+v (%v)", plan, err)
	}
	setPeer("allowed-ips", "fd08::2/128,10.8.0.2/32")
	setPeer("endpoint", "192.0.2.1:51820")
	if plan, err := next.StartedPlan(name); err != nil || plan == nil || plan.Managed || plan.AddressPlan != input.AddressPlan {
		t.Fatalf("roaming endpoint invalidated the allocation: %+v (%v)", plan, err)
	}
	if out, err := exec.Command("ip", "-6", "addr", "flush", "dev", name).CombinedOutput(); err != nil {
		t.Fatalf("remove gateway: %s (%v)", out, err)
	}
	if plan, err := next.StartedPlan(name); err != nil || plan != nil {
		t.Fatalf("inherited plan without the IPv6 gateway: %+v (%v)", plan, err)
	}
	// An unrelated link with the same name must never confirm the plan.
	device, err := netlink.LinkByIndex(link.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkDel(device); err != nil {
		t.Fatal(err)
	}
	if plan, err := next.StartedPlan(name); err != nil || plan != nil {
		t.Fatalf("missing link confirmed plan = %+v (%v)", plan, err)
	}
	if err := netlink.LinkAdd(&netlink.Dummy{Name: name, Flags: net.FlagUp}); err != nil {
		t.Fatal(err)
	}
	if plan, err := next.StartedPlan(name); err != nil || plan != nil {
		t.Fatalf("foreign link confirmed plan = %+v (%v)", plan, err)
	}
}

func TestRecoverCreationAfterInterfaceNameChange(t *testing.T) {
	EnterNetworkNamespace(t)
	dir := t.TempDir()
	m := NewManager(dir)
	const old = "wg-partial"
	if err := m.createDown(old, "wireguard", nil); err != nil {
		t.Fatal(err)
	}
	if m.generation(old).runtime.daemon != nil {
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		t.Skip("only a kernel link survives the manager")
	}
	// A crash closes the lease while leaving the newly created link in place.
	if err := m.owner.Close(); err != nil {
		t.Fatal(err)
	}
	next := NewManager(dir)
	t.Cleanup(func() {
		if err := next.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := next.Recover("wg-new", false); err != nil {
		t.Fatal(err)
	}
	if link, err := lookup(old); err != nil || link != nil {
		t.Fatalf("interrupted creation left the old link: %+v (%v)", link, err)
	}
}

// Start the real userspace driver even when the suite's host already has
// the corresponding kernel module loaded.
func StartUserspaceForTest(m *Manager, name, kind string, input Startup) (*Status, error) {
	s, err := input.startConfig(name)
	if err != nil {
		return nil, err
	}
	routes, err := s.routePlan()
	if err != nil {
		return nil, err
	}
	executable, err := checkUserspaceDriver(kind)
	if err != nil {
		return nil, err
	}
	s.driver = &restartDriver{kind: kind, executable: executable}
	return m.executeStart(name, kind, startPlan{next: s, routes: routes, addressPlan: input.AddressPlan})
}

func TestHeldTunnelGone(t *testing.T) {
	for _, scenario := range []string{
		"held", "new name", "name collision", "old name collision", "recorded index", "other namespace",
		"legacy marker", "corrupt marker", "Node journal", "other Go journal", "unreadable journal", "retired generation",
	} {
		t.Run(scenario, func(t *testing.T) {
			EnterNetworkNamespace(t)
			dir := t.TempDir()
			m := NewManager(dir)
			if _, err := m.owner.Claim(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := m.Close(); err != nil {
					t.Error(err)
				}
			})
			j, err := m.owner.OpenHookJournal(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer j.Release()
			ns, err := networkNamespace()
			if err != nil {
				t.Fatal(err)
			}
			name := "wg-new"
			r := &state.HookRecord{Name: "wg-old", Namespace: ns, Index: 42, LinkGroup: 87, Failed: "PostDown"}
			switch scenario {
			case "held":
				name = r.Name
			case "name collision":
				name = "lo"
			case "old name collision":
				r.Name = "lo"
			case "recorded index":
				r.Index = 1 // The recorded index exists under another name.
			case "other namespace":
				r.Namespace = "previous namespace"
			}
			if err := j.Save(r, state.HookHeld); err != nil {
				t.Fatal(err)
			}
			if err := j.MarkLegacyHook(r); err != nil {
				t.Fatal(err)
			}
			var file, data string
			switch scenario {
			case "legacy marker":
				file, data = "failed-post-up", `{"failedDownHook":"PostDown"}`
			case "corrupt marker":
				file = "failed-post-up"
				marker, err := os.ReadFile(filepath.Join(dir, ".wg-easy", file))
				if err != nil {
					t.Fatal(err)
				}
				data = string(marker) + "{"
			case "Node journal":
				file, data = "wg-node.json", `{"version":1,"name":"wg-node"}`
			case "other Go journal":
				other := &state.HookRecord{Name: "wg-active", Namespace: ns, Index: 43}
				if err := j.Save(other, state.HookReady); err != nil {
					t.Fatal(err)
				}
			case "unreadable journal":
				file, data = "go-hooks-wg-bad", "{"
			case "retired generation":
				file = "retired-wg-easy-archive"
			}
			if file != "" {
				if err := os.WriteFile(filepath.Join(dir, ".wg-easy", file), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if got, want := m.HeldTunnelGone(name), scenario == "held" || scenario == "new name"; got != want {
				t.Fatalf("confirmed absent = %t, want %t", got, want)
			}
			if after, err := j.Read(r.Name); err != nil || after == nil || after.Phase != state.HookHeld {
				t.Fatalf("lost hold: %+v (%v)", after, err)
			}
		})
	}
}

func TestRecoverRenamedTunnelWithOnlySavedEndpoints(t *testing.T) {
	for _, phase := range []state.HookPhase{state.HookPreUp, state.HookPostUp, state.HookReady, state.HookPreDown, state.HookDeleting, state.HookPostDown} {
		t.Run(string(phase), func(t *testing.T) {
			EnterNetworkNamespace(t)
			const old, next = "wg-old", "wg-new"
			ns, err := networkNamespace()
			if err != nil {
				t.Fatal(err)
			}
			m := NewManager(t.TempDir())
			t.Cleanup(func() {
				if err := m.Close(); err != nil {
					t.Error(err)
				}
			})
			if _, err := m.owner.Claim(); err != nil {
				t.Fatal(err)
			}
			j, err := m.owner.OpenHookJournal(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer j.Release()
			// A dead daemon or interrupted teardown can leave only the journal and hints.
			record := &state.HookRecord{Name: old, Index: 2000, LinkGroup: 87, Namespace: ns}
			if phase == state.HookPreDown {
				record.PostDown = "exit 1"
			}
			if err := j.Save(record, phase); err != nil {
				t.Fatal(err)
			}
			oldHints := map[string]netip.AddrPort{"old peer": netip.MustParseAddrPort("192.0.2.1:51820")}
			newHints := map[string]netip.AddrPort{"another peer": netip.MustParseAddrPort("192.0.2.2:51820")}
			for name, hints := range map[string]map[string]netip.AddrPort{old: oldHints, next: newHints} {
				if err := j.SaveLearned(name, state.LearnedEndpoints{Namespace: ns, Peers: hints}); err != nil {
					t.Fatal(err)
				}
			}
			foreign := &netlink.Dummy{Name: old}
			if err := netlink.LinkAdd(foreign); err != nil {
				t.Fatal(err)
			}
			if err := m.Recover(next, false); !errors.Is(err, ErrForeignLink) {
				t.Fatalf("recovered a foreign link: %v", err)
			}
			if o := m.Outcome(next); o.Generation != Unknown || o.Ready || o.AccessConfirmed {
				t.Fatalf("a free replacement name cannot prove the old tunnel is gone: %+v", o)
			}
			interrupted := phase != state.HookReady && phase != state.HookDeleting
			if o := m.Outcome(next); o.InspectionHold != interrupted || interrupted && o.Next != Hold {
				t.Fatalf("collision masked interrupted hook: %+v", o)
			}
			// A save can still request revocation while cleanup is blocked.
			const retired = "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
			if err := m.ReconcileAccess(next, Startup{}, nil, retired); !errors.Is(err, ErrAccessPending) {
				t.Fatalf("unverified removal: %v", err)
			}
			if o := m.Outcome(next); o.Generation != Unknown || o.AccessConfirmed || o.InspectionHold != interrupted {
				t.Fatalf("save forgot the unresolved generation: %+v", o)
			}
			if got, err := j.ReadLearned(next, ns); err != nil || !maps.Equal(got, newHints) {
				t.Fatalf("collision changed the replacement's hints: %v (%v)", got, err)
			}
			if err := netlink.LinkDel(foreign); err != nil {
				t.Fatal(err)
			}
			maps.Copy(newHints, oldHints)
			check := func(name string) {
				t.Helper()
				if got, err := j.ReadLearned(name, ns); err != nil || !maps.Equal(got, newHints) {
					t.Fatalf("replacement lost saved hints for %s: %v (%v)", name, got, err)
				}
			}
			err = m.Recover(next, false)
			if interrupted {
				if !errors.Is(err, ErrHookHold) {
					t.Fatalf("interrupted hook was not held: %v", err)
				}
				if phase == state.HookPreDown {
					data, readErr := os.ReadFile(filepath.Join(m.owner.Dir, ".wg-easy", "failed-post-up"))
					if readErr != nil || !strings.Contains(string(data), `"failedDownHook":"PreDown and PostDown"`) ||
						!strings.Contains(err.Error(), "PreDown outcome unknown and PostDown failed") {
						t.Fatalf("lost down-hook outcomes for rollback: %s (%v, %v)", data, readErr, err)
					}
				}
				// The operator chose a different name before acknowledging the
				// interrupted hook. Its original journal now records a hold.
				if err := m.Recover("wg-second", true); err != nil {
					t.Fatal(err)
				}
				if got, err := j.ReadLearned("wg-second", ns); err != nil || !maps.Equal(got, oldHints) {
					t.Fatalf("held retry lost the original hints: %v (%v)", got, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			check(next)
			if err := m.Recover(next, false); err != nil {
				t.Fatal(err)
			}
			check(next)
		})
	}
}

func TestRecoverLinkCreationIntent(t *testing.T) {
	const old = "wg-partial"
	for _, scenario := range []string{"before create", "name collision", "different backend", "other namespace"} {
		t.Run(scenario, func(t *testing.T) {
			EnterNetworkNamespace(t)
			namespace, err := networkNamespace()
			if err != nil {
				t.Fatal(err)
			}
			m := NewManager(t.TempDir())
			t.Cleanup(func() {
				if err := m.Close(); err != nil {
					t.Error(err)
				}
			})
			if _, err := m.owner.Claim(); err != nil {
				t.Fatal(err)
			}
			j, err := m.owner.OpenHookJournal(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer j.Release()
			intent := &state.HookRecord{Name: old, Namespace: namespace, LinkGroup: 19}
			if scenario == "other namespace" {
				intent.Namespace = "previous namespace"
			}
			collision := scenario == "name collision" || scenario == "different backend"
			if collision {
				link := &netlink.GenericLink{Name: old, LinkType: "wireguard"}
				if scenario == "different backend" {
					link.Group = intent.LinkGroup
					intent.Env.Amnezia = true
				}
				if err := netlink.LinkAdd(link); err != nil {
					if errors.Is(err, unix.EOPNOTSUPP) {
						t.Skip("requires kernel WireGuard")
					}
					t.Fatal(err)
				}
			}
			if err := j.Save(intent, state.HookCreating); err != nil {
				t.Fatal(err)
			}
			if collision {
				if err := m.Recover(old, false); !errors.Is(err, ErrForeignLink) {
					t.Fatalf("recovered a foreign link from an intent: %v", err)
				}
			}
			if scenario == "other namespace" {
				if err := m.Recover("wg-new", false); err == nil {
					t.Fatal("automatic recovery discarded another namespace's intent")
				}
			}
			if err := m.Recover("wg-new", scenario == "other namespace"); err != nil {
				t.Fatal(err)
			}
			if r, err := j.Read(old); r != nil || err != nil {
				t.Fatalf("remaining creation intent: %+v (%v)", r, err)
			}
			if link, err := lookup(old); err != nil || (link != nil) != collision {
				t.Fatalf("old name after recovery: %+v (%v)", link, err)
			}
		})
	}
}

func TestRecoverMismatchedRecordedKind(t *testing.T) {
	EnterNetworkNamespace(t)
	link := &netlink.GenericLink{Name: "wg-recorded", Group: 19, LinkType: "wireguard"}
	if err := netlink.LinkAdd(link); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			t.Skip("requires kernel WireGuard")
		}
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	m := NewManager(t.TempDir())
	owner, err := m.owner.Claim()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	j, err := m.owner.OpenHookJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.Release()
	ns, err := networkNamespace()
	if err != nil {
		t.Fatal(err)
	}
	hookLog := filepath.Join(m.owner.Dir, "down-ran")
	t.Setenv("WG_TEST_DOWN_LOG", hookLog)
	record := &state.HookRecord{Name: link.Name, Index: link.Index, LinkGroup: link.Group, Namespace: ns, PostDown: `touch "$WG_TEST_DOWN_LOG"`}
	record.Env.Amnezia = true
	for _, phase := range []state.HookPhase{state.HookReady, state.HookDeleting} {
		if err := j.Save(record, phase); err != nil {
			t.Fatal(err)
		}
		if _, err := m.recoveredStats(context.Background(), record); !errors.Is(err, ErrForeignLink) {
			t.Fatalf("%s read statistics from a different VPN kind: %v", phase, err)
		}
		for _, manual := range []bool{false, true} {
			if err := m.Recover(link.Name, manual); !errors.Is(err, ErrForeignLink) {
				t.Fatalf("%s recovery (manual %t) accepted a different VPN kind: %v", phase, manual, err)
			}
			if saved, err := j.Read(link.Name); err != nil || !reflect.DeepEqual(saved, record) {
				t.Fatalf("%s recovery changed the journal: %+v (%v)", phase, saved, err)
			}
		}
	}
	if err := m.stopLink(link.Name, owner, record); !errors.Is(err, ErrForeignLink) {
		t.Fatalf("final deletion check accepted a different VPN kind: %v", err)
	}
	if _, err := os.Stat(hookLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("down hook ran for a different VPN kind: %v", err)
	}
	current, err := lookup(link.Name)
	if err != nil || current == nil || !current.Up || current.Kind != link.LinkType ||
		current.Index != link.Index || current.group != link.Group || len(current.altNames) != 0 {
		t.Fatalf("recovery changed the link: %+v (%v)", current, err)
	}
}

func TestLiveControlChecksTrackedProtocol(t *testing.T) {
	EnterNetworkNamespace(t)
	m := NewManager(t.TempDir())
	defer func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	}()
	const name = "wg-live-kind"
	if err := m.createDown(name, vpn.WireGuard, nil); err != nil {
		t.Fatal(err)
	}
	tracked, ok := m.peerDevices.Load(name)
	if !ok {
		t.Fatal("created link has no published generation")
	}
	d := tracked.(*peerDevice)
	if d.daemon != nil {
		t.Skip("requires a kernel link")
	}
	// Model an opposite-protocol record with otherwise identical identity.
	d.link.Kind = vpn.AmneziaWG
	defer func() { d.link.Kind = vpn.WireGuard }()
	if status, err := m.Status(name); err != nil || status == nil || status.Owned {
		t.Errorf("status accepted the opposite kernel protocol: %+v (%v)", status, err)
	}
	if _, err := m.WireGuardControl(name); err == nil {
		t.Error("issued a device control for the opposite protocol")
	}
	// Teardown unpublishes the peer reader before it finishes retiring the link.
	m.peerDevices.Delete(name)
	if err := m.suspendGeneration(name, nil); !errors.Is(err, ErrForeignLink) {
		t.Errorf("suspension accepted the opposite kernel protocol: %v", err)
	}
}

func TestResumeTeardownBeforeStartupRecord(t *testing.T) {
	EnterNetworkNamespace(t)
	m := NewManager(t.TempDir())
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	const name = "wg-partial"
	if err := m.createDown(name, "wireguard", nil); err != nil {
		t.Fatal(err)
	}
	if err := m.stop(name, resumeRecordedTeardown); err != nil {
		t.Fatal(err)
	}
	if err := m.createDown(name, "wireguard", nil); err != nil {
		t.Fatalf("tracked generation prevented retry: %v", err)
	}
}

func TestDeleteKeepsReusedLink(t *testing.T) {
	for _, when := range []string{"before inspection", "after inspection"} {
		t.Run(when, func(t *testing.T) {
			EnterNetworkNamespace(t)
			link := &netlink.GenericLink{Name: "wg-reused", LinkType: "wireguard"}
			if err := netlink.LinkAdd(link); err != nil {
				if errors.Is(err, unix.EOPNOTSUPP) {
					t.Skip("requires kernel WireGuard")
				}
				t.Fatal(err)
			}
			// Isolate the temporary tag check. Even if inspection cannot tell
			// two links apart, the deletion must only select the tagged link.
			replacement := &netlink.GenericLink{Name: link.Name, Index: link.Index, LinkType: link.LinkType}
			swap := func() {
				t.Helper()
				if err := netlink.LinkDel(link); err != nil {
					t.Fatal(err)
				}
				if err := netlink.LinkAdd(replacement); err != nil {
					t.Fatal(err)
				}
			}
			swapped := false
			err := changeTaggedLink(t.Context(), linkStatus(link), func(context.Context) (*Status, error) {
				if !swapped && when == "before inspection" {
					swap()
				}
				checked, err := lookup(link.Name)
				if !swapped && when == "after inspection" {
					swap()
				}
				swapped = true
				return checked, err
			}, unix.RTM_DELLINK, nil, false)
			if !errors.Is(err, ErrForeignLink) {
				t.Fatalf("delete after replacement: %v", err)
			}
			got, err := lookup(replacement.Name)
			if err != nil || got == nil || got.Index != link.Index || len(got.altNames) != 0 {
				t.Fatalf("replacement after deletion: %+v (%v)", got, err)
			}
		})
	}
}

func TestDeleteLeavesForeignLinkUntagged(t *testing.T) {
	EnterNetworkNamespace(t)
	for _, link := range []netlink.Link{
		&netlink.Dummy{Name: "other-device"},
		&netlink.GenericLink{Name: "other-vpn", LinkType: "wireguard"},
		&netlink.Tuntap{Name: "other-tap", Mode: netlink.TUNTAP_MODE_TAP},
	} {
		if err := netlink.LinkAdd(link); err != nil {
			if link.Type() == "wireguard" && errors.Is(err, unix.EOPNOTSUPP) {
				t.Log("kernel WireGuard unavailable:", err)
				continue
			}
			if link.Type() == "tuntap" && (errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENODEV)) {
				t.Log("TAP unavailable:", err)
				continue
			}
			t.Fatal(err)
		}
		name := link.Attrs().Name
		err := removeCheckedLink(t.Context(), name, func(context.Context) (*Status, error) {
			seen, err := lookup(name)
			if err != nil || seen == nil || len(seen.altNames) != 0 {
				t.Fatalf("changed foreign link during inspection: %+v (%v)", seen, err)
			}
			return nil, ErrForeignLink
		})
		if !errors.Is(err, ErrForeignLink) {
			t.Fatal("expected a name collision", err)
		}
		seen, err := lookup(name)
		if err != nil || seen == nil || seen.Index != link.Attrs().Index || len(seen.altNames) != 0 {
			t.Fatalf("changed foreign link after inspection: %+v (%v)", seen, err)
		}
	}
}

func testLinkBatch(link netlink.Link) *linkBatch {
	device := &peerDevice{link: *linkStatus(link)}
	return &linkBatch{ctx: context.Background(), index: device.link.Index, inspect: func() (*Status, error) { return device.currentLink(context.Background()) }}
}

func TestRouteReplacementAfterSnapshot(t *testing.T) {
	EnterNetworkNamespace(t)
	link := &netlink.Dummy{Name: "routes"}
	if err := netlink.LinkAdd(link); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	for _, cidr := range []string{"192.0.2.0/24", "2001:db8::/64", "198.51.100.0/24"} {
		prefix := netip.MustParsePrefix(cidr)
		table := routeTable{id: 100, ipv6: prefix.Addr().Is6()}
		if err := table.changeRoute(t.Context(), unix.RTM_NEWROUTE, link.Index, prefix); err != nil {
			t.Fatal(err)
		}
		live, err := table.read(t.Context(), link.Index, false)
		if err != nil {
			t.Fatal(err)
		}
		dst := iputil.IPNetFromPrefix(prefix)
		readRoute := func() netlink.Route {
			t.Helper()
			filter := &netlink.Route{Dst: &dst, Table: int(table.id)}
			routes, err := netlink.RouteListFiltered(int(table.family()), filter, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
			if err != nil || len(routes) != 1 {
				t.Fatalf("expected one route for %s: %v (%v)", prefix, routes, err)
			}
			return routes[0]
		}
		replacement := readRoute()
		if cidr == "198.51.100.0/24" {
			if err := netlink.RouteDel(&replacement); err != nil {
				t.Fatal(err)
			}
			replacement.Priority = 100
		} else {
			replacement.MTU = 1400
		}
		if err := netlink.RouteReplace(&replacement); err != nil {
			t.Fatal(err)
		}
		if cidr == "198.51.100.0/24" {
			// A replacement can also arrive after the final ownership check.
			// Send the same delete that would follow that stale check.
			if err := table.changeRoute(t.Context(), unix.RTM_DELROUTE, link.Index, prefix); !errors.Is(err, unix.ESRCH) {
				t.Fatalf("delete matched a different route priority: %v", err)
			}
		}
		owned := map[netip.Prefix]bool{prefix: true}
		if _, failures := table.removeStaleRoutes(testLinkBatch(link), live, owned, nil); len(failures) != 0 {
			t.Fatal(failures)
		}
		if owned[prefix] || len(live[prefix]) != 1 || live[prefix][0].managed {
			t.Fatalf("replacement was lost or still claimed: %v, owned %v", live, owned)
		}

		current, err := table.read(t.Context(), link.Index, false)
		if err != nil || len(current[prefix]) != 1 || current[prefix][0].managed {
			t.Fatalf("kernel lost replacement %s: %v (%v)", prefix, current[prefix], err)
		}
		left := readRoute()
		if left.MTU != replacement.MTU || left.Priority != replacement.Priority {
			t.Fatalf("kernel changed replacement %s: got %v, want MTU %d and priority %d", prefix, left, replacement.MTU, replacement.Priority)
		}
	}
}

func TestPreferredRouteAppearsBeforeAdd(t *testing.T) {
	EnterNetworkNamespace(t)
	link := &netlink.Dummy{Name: "routes"}
	uplink := &netlink.Dummy{Name: "wan"}
	for _, dev := range []*netlink.Dummy{link, uplink} {
		if err := netlink.LinkAdd(dev); err != nil {
			t.Fatal(err)
		}
		if err := netlink.LinkSetUp(dev); err != nil {
			t.Fatal(err)
		}
	}
	for _, cidr := range []string{"192.0.2.0/24", "2001:db8::/64", "0.0.0.0/0"} {
		prefix := netip.MustParsePrefix(cidr)
		table := routeTable{id: 100, ipv6: prefix.Addr().Is6()}
		live, err := table.read(t.Context(), link.Index, false)
		if err != nil {
			t.Fatal(err)
		}
		dst := iputil.IPNetFromPrefix(prefix)
		other := netlink.Route{Dst: &dst, Table: int(table.id), LinkIndex: uplink.Index, Scope: netlink.SCOPE_LINK}
		if table.ipv6 {
			other.Priority = 100
		}
		if err := netlink.RouteAdd(&other); err != nil {
			t.Fatal(err)
		}
		owned := make(map[netip.Prefix]bool)
		pending, fatal := table.addRoutes(testLinkBatch(link), live, owned, map[netip.Prefix]bool{prefix: true}, &routePlan{}, routeEndpoints{})
		if !owned[prefix] || errors.Is(pending, ErrRouteConflict) != (prefix.Bits() != 0) || errors.Is(fatal, ErrRouteConflict) != (prefix.Bits() == 0) {
			t.Fatalf("%s: owned %v, pending %v, fatal %v", prefix, owned, pending, fatal)
		}
		if _, err := table.sync(testLinkBatch(link), owned, nil, &routePlan{}, routeEndpoints{}); err != nil {
			t.Fatal(err)
		}
		current, err := table.read(t.Context(), link.Index, false)
		if err != nil || len(current[prefix]) != 1 || !current[prefix][0].offTunnel {
			t.Fatalf("withdrawing %s changed the uplink route: %v (%v)", prefix, current[prefix], err)
		}
	}
}

func TestLinkDownRouteCannotProtectEndpoint(t *testing.T) {
	EnterNetworkNamespace(t)
	uplink := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "uplink"}, PeerName: "carrier"}
	if err := netlink.LinkAdd(uplink); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(uplink); err != nil {
		t.Fatal(err)
	}
	peer, err := netlink.LinkByName("carrier")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := netip.MustParseAddrPort("198.51.100.2:51820")
	site := netip.MustParsePrefix("198.51.100.0/24")
	dst := iputil.IPNetFromPrefix(netip.PrefixFrom(endpoint.Addr(), 32))
	if err := netlink.RouteAdd(&netlink.Route{Dst: &dst, LinkIndex: uplink.Index, Scope: netlink.SCOPE_LINK}); err != nil {
		t.Fatal(err)
	}
	table := routeTable{id: unix.RT_TABLE_MAIN}
	for _, carrier := range []bool{false, true} {
		if carrier {
			if err := netlink.LinkSetUp(peer); err != nil {
				t.Fatal(err)
			}
			// Carrier notifications update IPv4 nexthops asynchronously.
			deadline := time.Now().Add(2 * time.Second)
			for {
				routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Dst: &dst}, netlink.RT_FILTER_DST)
				if err != nil || len(routes) != 1 {
					t.Fatalf("read endpoint route: %v (%v)", routes, err)
				}
				if routes[0].Flags&unix.RTNH_F_LINKDOWN == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("uplink did not acquire carrier")
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		live, err := table.read(t.Context(), 0, false)
		if err != nil {
			t.Fatal(err)
		}
		blocked := live.endpointConflicts(t.Context(), 0, map[netip.Prefix]bool{site: true}, routeEndpoints{endpoints: []netip.AddrPort{endpoint}}, table, 0)
		if (len(blocked) == 0) != carrier {
			t.Fatalf("carrier %t: conflicts %v (routes %v)", carrier, blocked, live)
		}
	}
}

func TestLocalEndpointSiteRoute(t *testing.T) {
	EnterNetworkNamespace(t)
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(lo); err != nil {
		t.Fatal(err)
	}
	tunnel := &netlink.Dummy{Name: "tunnel"}
	if err := netlink.LinkAdd(tunnel); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(tunnel); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ endpoint, site string }{
		{"127.0.0.1:51821", "0.0.0.0/1"},
		{"[::1]:51821", "::/1"},
	} {
		ep := netip.MustParseAddrPort(tc.endpoint)
		site := netip.MustParsePrefix(tc.site)
		table := routeTable{unix.RT_TABLE_MAIN, ep.Addr().Is6()}
		paths := routeEndpoints{endpoints: []netip.AddrPort{ep}, listenPort: 51820}
		owned, wanted := make(map[netip.Prefix]bool), map[netip.Prefix]bool{site: true}
		sync := func(wantConflict bool) {
			t.Helper()
			pending, err := table.sync(testLinkBatch(tunnel), owned, wanted, &routePlan{}, paths)
			if err != nil || errors.Is(pending, ErrRouteConflict) != wantConflict || owned[site] == wantConflict {
				t.Fatalf("%s: owned %v, pending %v, error %v", site, owned, pending, err)
			}
			if route := paths.lookup(t.Context(), ep, 0); !route.localDelivery || route.index != lo.Attrs().Index {
				t.Fatalf("%s: expected local delivery, got %+v", ep, route)
			}
		}
		sync(false)

		if ep.Addr().Is4() {
			// A merged IPv4 lookup gives a more-specific site priority over
			// the local 127/8 route that normally delivers this alias.
			alias := netip.MustParseAddrPort("127.1.2.3:51821")
			if route := paths.lookup(t.Context(), alias, unix.RTM_F_FIB_MATCH); route.table == unix.RT_TABLE_MAIN {
				host := netip.PrefixFrom(alias.Addr(), 32)
				paths.endpoints = append(paths.endpoints, alias)
				wanted[host] = true
				pending, err := table.sync(testLinkBatch(tunnel), owned, wanted, &routePlan{}, paths)
				if err != nil || !errors.Is(pending, ErrRouteConflict) || owned[host] || !owned[site] {
					t.Fatalf("merged local and main: owned %v, pending %v, error %v", owned, pending, err)
				}
				delete(wanted, host)
			}
		}

		// If main runs first, the site would capture the endpoint even
		// though the socket lookup still succeeds locally without the site.
		local := netlink.NewRule()
		local.Family, local.Table, local.Priority = int(table.family()), unix.RT_TABLE_LOCAL, 32767
		if err := netlink.RuleAdd(local); err != nil {
			t.Fatal(err)
		}
		local.Priority = 0
		if err := netlink.RuleDel(local); err != nil {
			t.Fatal(err)
		}
		sync(true)
		sync(true)
	}
}

func TestTUNIdentityAfterNameReuse(t *testing.T) {
	EnterNetworkNamespace(t)
	const name = "wg-tun"
	tun, err := openTUN(name)
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyTUN(tun, link, name); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetName(link, "moved"); err != nil {
		t.Fatal(err)
	}
	other, err := openTUN(name)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	replacement, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(verifyTUN(tun, replacement, name), ErrForeignLink) {
		t.Fatal("accepted a different TUN under the original name")
	}
}
