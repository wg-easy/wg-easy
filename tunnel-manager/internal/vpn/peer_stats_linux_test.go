package vpn

import (
	"errors"
	"testing"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/mdlayher/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

func TestMultipartPeerStatsKeepFirstCounters(t *testing.T) {
	key := wgtypes.Key{1}
	other := wgtypes.Key{2}
	stats := DeviceStats{}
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
		if err := stats.decodePeers(decoder); err != nil {
			t.Fatal(err)
		}
	}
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
			messages, err := completePeerDump(func() ([][]byte, error) {
				if calls == len(tc.replies) {
					t.Fatal("unexpected dump retry")
				}
				err := tc.replies[calls]
				calls++
				return [][]byte{{byte(calls)}}, err
			})
			if !errors.Is(err, tc.want) || calls != len(tc.replies) {
				t.Fatalf("got %d reads and error %v", calls, err)
			}
			if err != nil && messages != nil {
				t.Fatal("returned a partial dump on error")
			}
			if err == nil && (len(messages) != 1 || messages[0][0] != byte(calls)) {
				t.Fatalf("expected only the complete dump, got %v", messages)
			}
		})
	}
}
