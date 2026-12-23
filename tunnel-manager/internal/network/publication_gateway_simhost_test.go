//go:build simhost

package network

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func TestPublicationPeerChange(t *testing.T) {
	for _, change := range []string{"change-peer-on-address-read", "change-peer-on-release"} {
		t.Run(change, func(t *testing.T) {
			m, s := simulatedTunnel(t)
			s.Clients = []ClientSettings{simulatedPeer(1, "10.8.0.2", "fd08::2")}
			_, record := interruptedPublication(t, m, s)
			j, err := m.owner.OpenHookJournal(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer j.Release()
			original, err := simhost.Read()
			if err != nil || original == nil || len(original.Device.Peers) != 1 || len(original.Device.Peers[0].AllowedIPs) == 0 {
				t.Fatalf("expected a peer with grants: %v", err)
			}
			fault := filepath.Join(simhost.Dir, "fault")
			if err := os.WriteFile(fault, []byte(change), 0600); err != nil {
				t.Fatal(err)
			}
			runtime := &m.generation("wg0").runtime
			if change == "change-peer-on-address-read" {
				// SQLite's final check gets just one observation. The second
				// read after guard release must not mask stale evidence here.
				plan, err := m.livePlan(t.Context(), runtime.record)
				if err != nil || plan != nil {
					t.Fatalf("accepted a peer proof from before the gateway read: %v", err)
				}
				if err := original.Write(); err != nil {
					t.Fatal(err)
				}
			}
			receipt, err := m.confirmPublication(j, record, runtime.record)
			if err != nil {
				t.Fatal(err)
			}
			changed, err := simhost.Read()
			if err != nil || changed == nil || len(changed.Device.Peers) != 1 || len(changed.Device.Peers[0].AllowedIPs) != 0 {
				t.Fatalf("host did not change peer grants: %v", err)
			}
			saved, err := j.Read("wg0")
			if err != nil {
				t.Fatal(err)
			}
			if saved == nil || !saved.Unpublished || receipt != nil || runtime.unpublished == nil {
				t.Fatal("accepted a stale peer proof")
			}
			checkPacketGuards(t)
			if err := os.Remove(fault); err != nil {
				t.Fatal(err)
			}
			if err := original.Write(); err != nil {
				t.Fatal(err)
			}
			receipt, err = m.confirmPublication(j, saved, runtime.record)
			if err != nil || receipt == nil || !receipt.managed || saved.Unpublished || runtime.unpublished != nil {
				t.Fatalf("failed to confirm restored peer grants: %v", err)
			}
		})
	}
}
