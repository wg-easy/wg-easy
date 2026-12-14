package network_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	m := testManager(t, dir)
	s := testStartup(t)
	s.RoutingTable = "100"
	s.Clients = testClients(testKey(t))
	log := filepath.Join(dir, "phases")
	s.Hooks.PreDown = "echo pre >> " + log
	s.Hooks.PostDown = "echo post >> " + log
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
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	reject(name, kind, last)
}
