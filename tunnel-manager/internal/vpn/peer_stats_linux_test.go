//go:build !simhost

package vpn

import (
	"errors"
	"testing"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/mdlayher/genetlink"
	"github.com/mdlayher/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

func TestMultipartPeerStatsKeepFirstCounters(t *testing.T) {
	key := wgtypes.Key{1}
	other := wgtypes.Key{2}
	dump := kernelDump{}
	// The next kernel message finishes the first peer's AllowedIPs and starts
	// a new peer. The continuation contains no counters of its own.
	for _, keys := range [][]wgtypes.Key{{key}, {key, other}} {
		peers := netlink.NewAttributeEncoder()
		for i, k := range keys {
			peers.Nested(uint16(i+1), func(peer *netlink.AttributeEncoder) error {
				peer.Bytes(unix.WGPEER_A_PUBLIC_KEY, k[:])
				if len(keys) == 1 {
					peer.Uint64(unix.WGPEER_A_RX_BYTES, 123)
				}
				return nil
			})
		}
		data, err := peers.Encode()
		if err != nil {
			t.Fatal(err)
		}
		decoder, err := netlink.NewAttributeDecoder(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := dump.decodePeers(t.Context(), decoder); err != nil {
			t.Fatal(err)
		}
	}
	stats := publicStats(&dump.device)
	if len(stats.Peers) != 2 || stats.Peers[0].PublicKey != key || stats.Peers[0].TransferRx != 123 || stats.Peers[1].PublicKey != other {
		t.Fatalf("multipart stats: %+v", stats)
	}
}

func TestInterruptedPeerDump(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replies []error
		want    error
	}{
		{"retry", []error{nl.ErrDumpInterrupted, unix.EINTR, nil}, nil},
		{"exhausted", []error{nl.ErrDumpInterrupted, nl.ErrDumpInterrupted, nl.ErrDumpInterrupted}, nl.ErrDumpInterrupted},
		{"device gone", []error{unix.ENODEV}, unix.ENODEV},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			control := Control{Name: "wg0", Index: 42, Kind: WireGuard}
			snapshot, err := control.completeKernelDump(t.Context(), control.Name, 1, true, func() ([][]byte, error) {
				if calls == len(tc.replies) {
					t.Fatal("unexpected dump retry")
				}
				err := tc.replies[calls]
				calls++
				// Every fragment has a valid identity. Only the complete response
				// contains the live peer that reconciliation must revoke.
				attrs := netlink.NewAttributeEncoder()
				attrs.Uint32(unix.WGDEVICE_A_IFINDEX, uint32(control.Index))
				attrs.String(unix.WGDEVICE_A_IFNAME, control.Name)
				if err == nil {
					attrs.Nested(unix.WGDEVICE_A_PEERS, func(peers *netlink.AttributeEncoder) error {
						peers.Nested(1, func(peer *netlink.AttributeEncoder) error {
							key := wgtypes.Key{7}
							peer.Bytes(unix.WGPEER_A_PUBLIC_KEY, key[:])
							return nil
						})
						return nil
					})
				}
				data, encodeErr := attrs.Encode()
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				raw, encodeErr := (genetlink.Message{Data: data}).MarshalBinary()
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				return [][]byte{raw}, err
			})
			if !errors.Is(err, tc.want) || calls != len(tc.replies) {
				t.Fatalf("got %d reads and error %v", calls, err)
			}
			if err != nil {
				if snapshot != nil {
					t.Fatal("returned a partial device on error")
				}
				return
			}
			d := Device{Device: snapshot}
			removals := d.matchLivePeers([]Peer{}, nil)
			if len(removals) != 1 || removals[0].PublicKey != (wgtypes.Key{7}) || !removals[0].Remove {
				t.Fatalf("revocations from completed snapshot: %v", removals)
			}
		})
	}
}
