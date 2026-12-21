//go:build !simhost

package network_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
)

func replace(m *network.Manager, name, kind string, s network.Startup, families ...string) error {
	ticket, err := m.PrepareStart(name, kind, true, true, families, s)
	if err != nil {
		return err
	}
	if ticket == "" {
		if s.ReplacementClients != nil {
			s.Clients = s.ReplacementClients
		}
		ticket, err = m.PrepareStart(name, kind, false, false, families, s)
		if err != nil {
			return err
		}
	}
	link, err := m.Activate(name, kind, ticket)
	if err != nil {
		return err
	}
	return link.PendingRoutes
}

func TestSaveStagesGatewayWithoutTeardown(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	const name = "wg-staged"
	log := filepath.Join(dir, "hook phases $TABLE %i {{device}}")
	output := hookPath(t, "HOOK_LOG", log)
	m := testManager(t, dir)
	s := testStartup(t)
	s.RoutingTable = "100"
	s.Clients = testClients(testKey(t))
	s.Hooks.PreDown = "echo pre >> " + output
	s.Hooks.PostDown = "echo post >> " + output
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	// A changed key still revokes the old key, even with a pending gateway.
	s.Clients = testClients(testKey(t), "0.0.0.0/0", "192.0.2.0/24")
	for range 2 {
		if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrPendingDefaultRoutes) {
			t.Fatalf("save: %v", err)
		}
		if o := m.Outcome(name); o.RestartCause != network.Routing || !o.RestartRequired || !o.AccessConfirmed || o.SyncPending || o.Next != network.Maintain {
			t.Fatalf("staged gateway with a verified key change: %+v", o)
		}
		if link, err := m.Status(name); err != nil || link == nil || link.Index != original.Index || !m.Ready(t.Context(), name) {
			t.Fatalf("unexpected generation: %+v (%v)", link, err)
		}
		if _, err := os.Stat(log); !os.IsNotExist(err) {
			t.Fatal("save ran a down hook")
		}
		allowed := runCommand(t, "wg", "show", name, "allowed-ips")
		if !strings.Contains(allowed, s.Clients[0].PublicKey) || strings.Contains(allowed, "0.0.0.0/0") || !strings.Contains(allowed, "192.0.2.0/24") {
			t.Fatal("wrong serving grants:", allowed)
		}
		if peers := runCommand(t, "wg", "show", name, "peers"); peers != s.Clients[0].PublicKey {
			t.Fatal("revocation pending:", peers)
		}
	}
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(got, "0.0.0.0/0") {
		t.Fatal("missing default:", got)
	}
	if data, err := os.ReadFile(log); err != nil || string(data) != "pre\npost\n" {
		t.Fatalf("hook history %q (%v)", data, err)
	}
	s.Clients = []network.ClientSettings{}
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrPendingDefaultRoutes) {
		t.Fatalf("withdrawal: %v", err)
	}
	if got := runCommand(t, "wg", "show", name, "peers"); got != "" {
		t.Fatal("gateway key still present:", got)
	}
}

func TestRevocationAfterTeardown(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-retired"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PrepareStart(name, "wireguard", true, true, nil, s); err != nil {
		t.Fatal(err)
	}
	keys := []string{s.Clients[0].PublicKey}
	s.Clients = []network.ClientSettings{}
	if err := m.ReconcileAccess(name, s, nil, keys...); err != nil {
		t.Fatal(err)
	}
	if o := m.Outcome(name); !o.AccessConfirmed || o.Generation != network.Absent || o.Next != network.Recover {
		t.Fatalf("previous generation gone: %+v", o)
	}
	runCommand(t, "ip", "link", "add", name, "type", "dummy")
	runCommand(t, "ip", "link", "set", name, "up")
	if err := m.ReconcileAccess(name, s, nil, keys...); !errors.Is(err, network.ErrAccessPending) || !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("foreign replacement: %v", err)
	}
	if o := m.Outcome(name); o.AccessConfirmed || o.Generation != network.Unknown {
		t.Fatalf("reused stale observation: %+v", o)
	}
	if link, err := m.Status(name); err != nil || link == nil || !link.Up || link.Owned {
		t.Fatalf("changed operator link: %+v (%v)", link, err)
	}
}

func TestPreparedStartIsSingleUse(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name, kind = "wg-attempt", "wireguard"
	s := testStartup(t)
	prepare := func() string {
		t.Helper()
		ticket, err := m.PrepareStart(name, kind, false, false, nil, s)
		if err != nil || ticket == "" {
			t.Fatalf("prepare: %v", err)
		}
		return ticket
	}
	reject := func(n, k, ticket string) {
		t.Helper()
		if _, err := m.Activate(n, k, ticket); err == nil || !strings.Contains(err.Error(), "stale") {
			t.Fatalf("accepted stale ticket for %s/%s: %v", n, k, err)
		}
	}
	end := m.BeginSession(t.Context())
	disconnected := prepare()
	end()
	defer m.BeginSession(t.Context())()
	reject(name, kind, disconnected)
	s.Clients = testClients(testKey(t))
	beforeRevocation := prepare()
	s.Clients = []network.ClientSettings{}
	if err := m.ReconcileAccess(name, s, nil); err != nil {
		t.Fatal(err)
	}
	reject(name, kind, beforeRevocation)
	first := prepare()
	second := prepare()
	reject(name, kind, first)
	reject("wg-other", kind, second)
	reject(name, "amneziawg", second)
	runCommand(t, "ip", "link", "add", name, "type", "dummy")
	if _, err := m.Activate(name, kind, second); !errors.Is(err, network.ErrLinkExists) {
		t.Fatal(err)
	}
	runCommand(t, "ip", "link", "del", name)
	reject(name, kind, second)
	last := prepare()
	s.Device.ListenPort = 51909
	if _, err := m.Activate(name, kind, last); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "wg", "show", name, "listen-port"); got != "51820" {
		t.Fatal("proposal changed:", got)
	}
	if got := runCommand(t, "wg", "show", name, "peers"); got != "" {
		t.Fatal("revoked peer started:", got)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	reject(name, kind, last)
}

func TestStartVerifiesUnfilteredDevice(t *testing.T) {
	for _, effect := range []string{"peer", "port", "link", "gateway"} {
		t.Run(effect, func(t *testing.T) {
			enterNetworkNamespace(t)
			m := testManager(t, t.TempDir())
			const name = "wg-postup"
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			switch effect {
			case "peer":
				s.Hooks.PostUp = "wg set %i peer " + s.Clients[0].PublicKey + " remove"
			case "port":
				s.Hooks.PostUp = "wg set %i listen-port 51111"
			case "gateway":
				s.Hooks.PostUp = "ip -4 addr flush dev %i"
			case "link":
				s.Hooks.PostUp = "ip link set %i down"
			}
			marker := filepath.Join(t.TempDir(), "changed")
			t.Setenv("POST_UP_MARKER", marker)
			s.Hooks.PostUp += ` && touch "$POST_UP_MARKER"`
			if _, err := m.StartTunnel(name, "wireguard", s); err == nil || m.Ready(t.Context(), name) {
				t.Fatalf("accepted modified %s after PostUp: %v", effect, err)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatal("PostUp never changed the device:", err)
			}
			s.Hooks.PostUp = ""
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil || !m.Ready(t.Context(), name) {
				t.Fatalf("corrected start: %v", err)
			}
			if got := runCommand(t, "wg", "show", name, "peers"); got != s.Clients[0].PublicKey {
				t.Fatal("missing peer after retry:", got)
			}
		})
	}
}

func TestActivationRequiresPlannedPeerAddresses(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-publish"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.AddressPlan = strings.Repeat("b", 64)
	s.Hooks.PostUp = "wg set " + name + " peer " + s.Clients[0].PublicKey + " allowed-ips 10.8.0.42/32,fd08::2/128"
	activate := func() error {
		t.Helper()
		ticket, err := m.PrepareStart(name, "wireguard", false, false, nil, s)
		if err != nil {
			t.Fatal(err)
		}
		_, err = m.Activate(name, "wireguard", ticket)
		return err
	}
	if err := activate(); err == nil || !strings.Contains(err.Error(), "peer grants differ") {
		t.Fatalf("expected peer verification to reject the changed address, got %v", err)
	}
	if plan, err := m.StartedPlan(name); err != nil || plan != nil || m.Ready(t.Context(), name) {
		t.Fatalf("failed activation confirmed addresses: %+v (%v)", plan, err)
	}
	s.Hooks.PostUp = ""
	if err := activate(); err != nil {
		t.Fatal(err)
	}
	if plan, err := m.StartedPlan(name); err != nil || plan == nil || !plan.Managed || plan.AddressPlan != s.AddressPlan {
		t.Fatalf("corrected activation plan: %+v (%v)", plan, err)
	}
}

func TestStartedPlanRejectsChangedGrants(t *testing.T) {
	for _, change := range []string{"apply", "access", "device", "gateway"} {
		t.Run(change, func(t *testing.T) {
			enterNetworkNamespace(t)
			m := testManager(t, t.TempDir())
			const name = "wg-plan"
			s := testStartup(t)
			s.AddressPlan = strings.Repeat("c", 64)
			s.Clients = testClients(testKey(t))
			ticket, err := m.PrepareStart(name, "wireguard", false, false, nil, s)
			if err != nil {
				t.Fatal(err)
			}
			link, err := m.Activate(name, "wireguard", ticket)
			if err != nil {
				t.Fatal(err)
			}
			if plan, err := m.StartedPlan(name); err != nil || plan == nil || plan.AddressPlan != s.AddressPlan {
				t.Fatalf("started plan = %+v (%v)", plan, err)
			}
			s.AddressPlan = strings.Repeat("d", 64)
			switch change {
			case "apply":
				s.Clients[0].IPv4Address = "10.8.0.42"
				err = m.ApplySettings(name, s)
			case "access":
				s.Clients = []network.ClientSettings{}
				err = m.ReconcileAccess(name, s, nil)
			case "gateway":
				runCommand(t, "ip", "-4", "addr", "flush", "dev", name)
			case "device":
				runCommand(t, "wg", "set", name, "peer", s.Clients[0].PublicKey, "allowed-ips", "10.8.0.43/32,fd08::2/128")
			}
			if err != nil {
				t.Fatal(err)
			}
			if plan, err := m.StartedPlan(name); err != nil || plan != nil {
				t.Fatalf("changed grants confirmed plan = %+v (%v)", plan, err)
			}
			if live, err := m.Status(name); err != nil || live == nil || live.Index != link.Index || !live.Up {
				t.Fatalf("verification disrupted the serving generation = %+v (%v)", live, err)
			}
		})
	}
}

func TestRestartCannotObservePreviousGeneration(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-observe"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	marker := link.Attrs().Group
	if err := netlink.LinkSetGroup(link, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PrepareStart(name, "wireguard", true, true, nil, s); !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("expected foreign link: %v", err)
	}
	if o := m.Outcome(name); o.Generation != network.Unknown || o.Ready || o.AccessConfirmed || o.Next != network.Recover {
		t.Fatalf("unverifiable generation: %+v", o)
	}
	if err := netlink.LinkSetGroup(link, int(marker)); err != nil {
		t.Fatal(err)
	}
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
}

func TestServingSaveInvalidatesInterruptedPreflight(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name, kind = "wg-live-save", "wireguard"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	original, err := m.StartTunnel(name, kind, s)
	if err != nil {
		t.Fatal(err)
	}
	s.Device.ListenPort = 51901
	proposal, err := m.PrepareRestart(name, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	s.Clients = []network.ClientSettings{}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	if link, err := m.Status(name); err != nil || link == nil || link.Index != original.Index || !link.Up ||
		runCommand(t, "wg", "show", name, "peers") != "" || runCommand(t, "wg", "show", name, "listen-port") != "51820" {
		t.Fatalf("lost the original serving network or retained the peer: %+v (%v)", link, err)
	}
	if err := m.Recover(name, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Activate(name, kind, proposal.Ticket); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("recovery made the superseded preflight eligible for activation: %v", err)
	}
}
