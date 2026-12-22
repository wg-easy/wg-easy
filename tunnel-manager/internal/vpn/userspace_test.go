package vpn

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
)

func TestReadUserspaceStats(t *testing.T) {
	key := wgtypes.Key{1}
	dump := fmt.Sprintf(`listen_port=51820
fwmark=17
public_key=%x
endpoint=[fe80::1%%2]:1234
last_handshake_time_sec=15
last_handshake_time_nsec=0
rx_bytes=7000000000
tx_bytes=9
errno=0

`, key[:])
	var response userspaceDump
	if err := readUserspaceReply(strings.NewReader(dump), response.field); err != nil {
		t.Fatal(err)
	}
	stats := publicStats(&response.device)
	if stats.ListenPort != 51820 || stats.FirewallMark != 17 || len(stats.Peers) != 1 {
		t.Fatalf("status = %+v", stats)
	}
	peer := stats.Peers[0]
	if peer.PublicKey != key || peer.Endpoint == nil || peer.Endpoint.String() != "[fe80::1%2]:1234" ||
		peer.LatestHandshakeAt == nil || *peer.LatestHandshakeAt != 15 || peer.TransferRx != 7000000000 || peer.TransferTx != 9 {
		t.Errorf("peer = %+v", peer)
	}
	for _, invalid := range []string{"listen_port=51820\n\n", "errno=0\n", "errno=22\n\n", "public_key=bad\nerrno=0\n\n"} {
		if err := readUserspaceReply(strings.NewReader(invalid), response.field); err == nil {
			t.Errorf("accepted incomplete or invalid response %q", invalid)
		}
	}
}

func TestReadUserspaceConfiguration(t *testing.T) {
	key := wgtypes.Key{1}
	other := wgtypes.Key{2}
	control := Control{Name: ":test", Kind: "amneziawg", Userspace: true}
	longPacket := strings.Repeat("x", 65530)
	fields := fmt.Sprintf(`private_key=%x
jc=4
jmin=32
s4=55
h1=0
h3=100-120
i5=%s
header_protection_key=%x
random_trailers=0
disable_cookies=1
rekey_timeout=3-4
public_key=%x
preshared_key=%x
allowed_ip=::ffff:192.0.2.1/128
public_key=%x
allowed_ip=192.0.2.4/32
errno=0

`, key[:], longPacket, other[:], key[:], other[:], other[:])
	dump := newUserspaceDump(control, true)
	if err := readUserspaceReply(strings.NewReader(fields), dump.field); err != nil {
		t.Fatal(err)
	}
	d := &dump.device
	if d.PrivateKey != key || d.Jc != 4 || d.Jmin != 32 || d.S4 != 55 || d.H3.String() != "100-120" || d.I5 != longPacket ||
		d.HeaderProtectionKey == nil || *d.HeaderProtectionKey != [32]byte(other) || d.RekeyTimeout == nil || d.RekeyTimeout.String() != "3-4" ||
		d.AmneziaVersion != wgtypes.AWG31 || !d.SawRandomTrailers || d.RandomTrailers || !d.DisableCookies {
		t.Fatal("Amnezia device fields did not survive the dump")
	}
	if len(d.Peers) != 2 || d.Peers[0].PublicKey != key || d.Peers[0].PresharedKey != other || d.Peers[1].PublicKey != other ||
		len(d.Peers[0].AllowedIPs) != 1 || len(d.Peers[1].AllowedIPs) != 1 {
		t.Fatal("peer configuration fields did not survive the dump")
	}
	serving := (&Device{Device: d}).Settings()
	awg := serving.Amnezia
	if awg.H1 == nil || *awg.H1 != "0" || awg.H2 == nil || *awg.H2 != "0" || awg.H3 == nil || *awg.H3 != "100-120" ||
		awg.RandomTrailers == nil || *awg.RandomTrailers || awg.RekeyTimeout == nil || *awg.RekeyTimeout != "3-4" {
		t.Fatal("down-hook settings lost an explicit or omitted zero header")
	}
	if bits, width := d.Peers[0].AllowedIPs[0].Mask.Size(); bits != 128 || width != 128 || !iputil.PrefixFromIPNet(d.Peers[0].AllowedIPs[0]).Addr().Is4In6() {
		t.Fatal("userspace dump changed the mapped prefix family")
	}
	for _, tc := range []struct {
		fields  string
		version wgtypes.AmneziaVersion
	}{
		{"", wgtypes.AWG30},
		{"rekey_timeout=0\n", wgtypes.AWG30},
		{"random_trailers=0\n", wgtypes.AWG31},
	} {
		dump := newUserspaceDump(control, true)
		if err := readUserspaceReply(strings.NewReader(tc.fields+"errno=0\n\n"), dump.field); err != nil || dump.device.AmneziaVersion != tc.version {
			t.Errorf("version = %v, want %v, error %v", dump.device.AmneziaVersion, tc.version, err)
		}
	}
	const sensitive = "invalid-private-data"
	dump = newUserspaceDump(control, true)
	err := readUserspaceReply(strings.NewReader("private_key="+sensitive+"\nerrno=0\n\n"), dump.field)
	if err == nil || strings.Contains(err.Error(), sensitive) {
		t.Fatal("invalid secret was accepted or exposed in the error")
	}
	if err := readUserspaceReply(strings.NewReader("errno=-22\n\n"), nil); !errors.Is(err, errUserspaceRejected) {
		t.Fatalf("rejected update: %v", err)
	}
}

func TestProbeUserspace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply string
		kind  string
		err   error
	}{
		{"default header", "h1=1\nerrno=0\n\n", AmneziaWG, nil},
		{"WireGuard", "errno=0\n\n", WireGuard, nil},
		{"unsupported AmneziaWG", "errno=0\n\n", AmneziaWG, ErrAmneziaSettings},
		{"truncated reply", "h1=1\nerrno=0\n", AmneziaWG, io.ErrUnexpectedEOF},
		{"rejected request", "h1=1\nerrno=-22\n\n", AmneziaWG, errUserspaceRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := serveControlRequest(t, "get=1\n\n", func(c net.Conn) error {
				_, err := io.WriteString(c, tc.reply)
				return err
			})
			err := ProbeUserspace(t.Context(), path, nil, tc.kind)
			if tc.err == ErrAmneziaSettings && (err == nil || !strings.Contains(err.Error(), "upgrade") || !strings.Contains(err.Error(), "amneziawg-go")) {
				t.Fatalf("missing daemon upgrade instruction: %v", err)
			}
			if !errors.Is(err, tc.err) {
				t.Errorf("probe error = %v, want %v", err, tc.err)
			}
		})
	}
}

func TestStalledUserspaceControl(t *testing.T) {
	for _, request := range []string{"get=1\n\n", "set=1\nlisten_port=51820\n\n"} {
		t.Run(request[:3], func(t *testing.T) {
			path := serveControlRequest(t, request, func(c net.Conn) error {
				if _, err := io.WriteString(c, "errno=0\n"); err != nil {
					return err
				}
				_, err := io.Copy(io.Discard, c) // Keep the incomplete reply open.
				return err
			})
			socket := userspaceSocket{path: path, timeout: 100 * time.Millisecond}
			if err := socket.request(t.Context(), request, nil); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("expected deadline exceeded after partial reply, got %v", err)
			}
		})
	}
}

func serveControlRequest(t *testing.T, request string, reply func(net.Conn) error) string {
	t.Helper()
	// A relative socket name fits sockaddr_un even when TempDir has a long path.
	t.Chdir(t.TempDir())
	const path = "control.sock"
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	workers.Go(func() {
		c, err := listener.Accept()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		}()
		buf := make([]byte, len(request))
		if _, err := io.ReadFull(c, buf); err != nil {
			t.Error(err)
		} else if string(buf) != request {
			t.Errorf("got request %q, want %q", buf, request)
		} else if err := reply(c); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
		workers.Wait()
	})
	return path
}
