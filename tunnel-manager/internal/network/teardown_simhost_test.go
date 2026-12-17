//go:build simhost

package network

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func prepareSimulatedRestart(t *testing.T) (*Manager, *Status, Startup, *preparedRestart) {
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
	const name = "wg0"
	input := Startup{
		Network:  &NetworkSettings{IPv4CIDR: "10.8.0.0/24", IPv6CIDR: "fd08::/64"},
		Device:   &vpn.DeviceSettings{PrivateKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAE=", ListenPort: 51820},
		Firewall: &firewall.Config{Enabled: new(false)}, RoutingTable: "off", Clients: []ClientSettings{},
	}
	original, err := m.StartTunnel(name, vpn.WireGuard, input)
	if err != nil {
		t.Fatal(err)
	}
	input.Device.ListenPort = 51901
	proposal, err := m.PrepareRestart(name, nil, input)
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
	if ticket, err := m.PrepareStart(name, vpn.WireGuard, true, true, nil, input); ticket != "" || !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("retry skipped the new port conflict: ticket %q, error %v", ticket, err)
	}
	link, err := simhost.Read()
	if err != nil || link == nil || link.Group != original.group || link.Device.ListenPort != 51820 || !m.Ready(t.Context(), name) {
		t.Fatalf("retry lost the original listener: %v", err)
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
