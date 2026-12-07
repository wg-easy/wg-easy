package vpn

import (
	"bytes"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/mdlayher/netlink"
	"github.com/mdlayher/netlink/nlenc"
	rtnetlink "github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"golang.org/x/sys/unix"
)

func decodedAttrs(t *testing.T, data []byte) map[uint16][]byte {
	t.Helper()
	attrs, err := netlink.UnmarshalAttributes(data)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[uint16][]byte, len(attrs))
	for _, a := range attrs {
		out[a.Type&^netlink.Nested] = a.Data
	}
	return out
}

func TestKernelPeerBatchesSelectCapturedIndex(t *testing.T) {
	const index = 89
	mapped := iputil.IPNetFromPrefix(netip.MustParsePrefix("::ffff:192.0.2.1/128"))
	endpoint := netip.MustParseAddrPort("[fe80::a%2]:1234")
	cfg := wgtypes.Config{FirewallMark: new(11), ReplacePeers: true, Peers: []wgtypes.PeerConfig{{
		PublicKey: wgtypes.Key{1}, ReplaceAllowedIPs: true, AllowedIPs: slices.Repeat([]net.IPNet{mapped}, 257),
		Endpoint: net.UDPAddrFromAddrPort(endpoint), PresharedKey: &wgtypes.Key{2},
	}}}
	for i := range 32 {
		cfg.Peers = append(cfg.Peers, wgtypes.PeerConfig{PublicKey: wgtypes.Key{byte(i + 2)}, Remove: true})
	}
	batches := slices.Collect(kernelBatches(cfg))
	if len(batches) != 3 {
		t.Fatalf("got %d batches", len(batches))
	}
	for i, batch := range batches {
		data, err := kernelConfigAttrs(index, 1, batch)
		if err != nil {
			t.Fatal(err)
		}
		device := decodedAttrs(t, data)
		if !bytes.Equal(device[unix.WGDEVICE_A_IFINDEX], nlenc.Uint32Bytes(index)) || device[unix.WGDEVICE_A_IFNAME] != nil {
			t.Fatalf("batch %d has the wrong device selector", i)
		}
		for _, field := range []uint16{unix.WGDEVICE_A_FLAGS, unix.WGDEVICE_A_FWMARK} {
			if (device[field] != nil) != (i == 0) {
				t.Fatalf("batch %d: unexpected presence of device attribute %d", i, field)
			}
		}
		peers := decodedAttrs(t, device[unix.WGDEVICE_A_PEERS])
		if len(peers) != []int{1, 32, 1}[i] {
			t.Fatalf("batch %d: %d peers", i, len(peers))
		}
		first := decodedAttrs(t, peers[0])
		switch i {
		case 0:
			got, err := peerEndpoint(first[unix.WGPEER_A_ENDPOINT])
			if err != nil || got.Addr().WithZone("") != endpoint.Addr().WithZone("") || got.Port() != endpoint.Port() ||
				nlenc.Uint32(first[unix.WGPEER_A_ENDPOINT][24:]) != 2 {
				t.Fatalf("scoped endpoint = %v, %v", got, err)
			}
			if !bytes.Equal(first[unix.WGPEER_A_FLAGS], nlenc.Uint32Bytes(unix.WGPEER_F_REPLACE_ALLOWEDIPS)) || !bytes.Equal(first[unix.WGPEER_A_PRESHARED_KEY], cfg.Peers[0].PresharedKey[:]) {
				t.Fatal("first peer fragment lost its replacement flags or key")
			}
		case 1:
			if !bytes.Equal(first[unix.WGPEER_A_FLAGS], nlenc.Uint32Bytes(unix.WGPEER_F_UPDATE_ONLY)) || first[unix.WGPEER_A_ENDPOINT] != nil || first[unix.WGPEER_A_PRESHARED_KEY] != nil {
				t.Fatal("continuation must only append AllowedIPs to the existing peer")
			}
		case 2:
			if !bytes.Equal(first[unix.WGPEER_A_FLAGS], nlenc.Uint32Bytes(unix.WGPEER_F_REMOVE_ME)) {
				t.Fatal("last removal was lost")
			}
			continue
		}
		ips := decodedAttrs(t, first[unix.WGPEER_A_ALLOWEDIPS])
		if len(ips) != []int{256, 1}[i] {
			t.Fatalf("batch %d: %d allowed IPs", i, len(ips))
		}
		ip := decodedAttrs(t, ips[0])
		if !bytes.Equal(ip[unix.WGALLOWEDIP_A_FAMILY], nlenc.Uint16Bytes(unix.AF_INET6)) || !bytes.Equal(ip[unix.WGALLOWEDIP_A_IPADDR], mapped.IP) || !bytes.Equal(ip[unix.WGALLOWEDIP_A_CIDR_MASK], []byte{128}) {
			t.Fatal("mapped IPv6 prefix lost its family, address or mask")
		}
	}
}

func TestKernelAmneziaWireVersions(t *testing.T) {
	cfg := wgtypes.Config{
		S3: new(12), H1: new("17"), I5: new("<t>"), HeaderProtectionKey: &[32]byte{3},
		ContentPaddingAddition: &wgtypes.UintRange{Lo: 2, Hi: 6}, RandomTrailers: new(false), DisableCookies: new(true),
		Peers: []wgtypes.PeerConfig{{PublicKey: wgtypes.Key{2}, PersistentKeepaliveInterval: new(5 * time.Second)}},
	}
	for version := uint8(1); version <= 3; version++ {
		data, err := kernelConfigAttrs(11, version, cfg)
		if err != nil {
			t.Fatal(err)
		}
		dump := kernelDump{version: version, config: true, device: wgtypes.Device{IsAmnezia: true}}
		if err := dump.decode(data); err != nil {
			t.Fatal(err)
		}
		d := &dump.device
		if d.H1 != (wgtypes.UintRange{Lo: 17, Hi: 17}) || len(d.Peers) != 1 || d.Peers[0].PersistentKeepaliveInterval != 5*time.Second {
			t.Fatalf("v%d: failed to decode header or keepalive", version)
		}
		if version >= 2 && (d.I5 != *cfg.I5 || d.S3 != *cfg.S3) {
			t.Fatalf("v%d: failed to decode packet or padding", version)
		}
		if version == 3 && (d.HeaderProtectionKey == nil || *d.HeaderProtectionKey != *cfg.HeaderProtectionKey ||
			d.ContentPaddingAddition == nil || *d.ContentPaddingAddition != *cfg.ContentPaddingAddition ||
			d.AmneziaVersion != wgtypes.AWG31 || !d.SawRandomTrailers || d.RandomTrailers || !d.DisableCookies) {
			t.Fatal("missing AmneziaWG 3.1 settings")
		}
		attrs := decodedAttrs(t, data)
		wantHeader := [][]byte{nlenc.Uint32Bytes(17), nlenc.Bytes("17"), nlenc.Uint64Bytes(17<<32 | 17)}[version-1]
		if !bytes.Equal(attrs[14], wantHeader) {
			t.Errorf("v%d: header encoded as %x", version, attrs[14])
		}
		peer := decodedAttrs(t, decodedAttrs(t, attrs[unix.WGDEVICE_A_PEERS])[0])
		wantKeepalive := nlenc.Uint16Bytes(5)
		if version >= 3 {
			wantKeepalive = nlenc.Uint32Bytes(5<<16 | 5)
		}
		if !bytes.Equal(peer[unix.WGPEER_A_PERSISTENT_KEEPALIVE_INTERVAL], wantKeepalive) {
			t.Errorf("v%d: incorrect persistent keepalive", version)
		}
		for id, data := range map[uint16][]byte{19: nlenc.Uint16Bytes(12), 25: nlenc.Bytes("<t>"), 26: cfg.HeaderProtectionKey[:], 27: nlenc.Uint32Bytes(6<<16 | 2), 33: {0}, 34: {1}} {
			if version < 2 || (id > 25 && version < 3) {
				data = nil
			}
			if !bytes.Equal(attrs[id], data) {
				t.Errorf("v%d: attribute %d = %x, want %x", version, id, attrs[id], data)
			}
		}
	}
}

func TestSavedZeroHeaderProtectionKey(t *testing.T) {
	live := &wgtypes.Device{Type: wgtypes.LinuxKernel, IsAmnezia: true, AmneziaVersion: wgtypes.AWG30}
	saved := AmneziaSettings{
		HeaderProtectionKey: new(wgtypes.Key{}.String()),
		S1:                  new(12), S2: new(12), S3: new(12), S4: new(12),
	}
	var cfg wgtypes.Config
	if restart, err := saved.savedChanges(&cfg, live, PacketSyntaxUnknown); restart || err != nil {
		t.Fatalf("applying saved header key to fresh kernel device: restart %t, error %v", restart, err)
	}
	data, err := kernelConfigAttrs(11, 3, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decodedAttrs(t, data)[awgDeviceHeaderProtection], make([]byte, 32)) {
		t.Fatal("configured zero key was omitted or changed")
	}
}

// An ordinary link suffices to check rtnetlink identity without privileges.
func TestVerifyKernelLinkGroup(t *testing.T) {
	link, err := rtnetlink.LinkByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	attrs := link.Attrs()
	c := Control{Name: attrs.Name, Index: attrs.Index, Group: attrs.Group, Kind: link.Type()}
	if err := c.verifyKernelLink(); err != nil {
		t.Fatal(err)
	}
	c.Group ^= 1
	if err := c.verifyKernelLink(); !errors.Is(err, errDeviceChanged) {
		t.Fatalf("mismatched link group: got %v", err)
	}
}
