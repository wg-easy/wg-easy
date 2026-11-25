package vpn

import (
	"net"
	"net/netip"
	"slices"
	"testing"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
)

func TestValidateWireGuard(t *testing.T) {
	private := wgtypes.Key{1}
	other := wgtypes.Key{2}
	for _, tc := range []struct {
		name, private, wantError string
		peer                     wgtypes.Key
		port                     uint16
	}{
		{"valid", private.String(), "", other, 51820},
		{"malformed private key", "invalid", "invalid WireGuard private key", other, 51820},
		{"zero private key", (wgtypes.Key{}).String(), "invalid WireGuard private key", other, 51820},
		{"device is a peer", private.String(), "device public key cannot be a peer", private.PublicKey(), 51820},
		{"missing listen port", private.String(), "device requires a listen port", other, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := DeviceSettings{PrivateKey: tc.private, ListenPort: tc.port}
			peers := []Peer{{PublicKey: tc.peer.String(), AllowedIPs: []netip.Prefix{}}}
			var got string
			if err := device.ValidateWireGuard(peers); err != nil {
				got = err.Error()
			}
			if got != tc.wantError {
				t.Fatalf("ValidateWireGuard() error = %q, want %q", got, tc.wantError)
			}
		})
	}
}

func TestAllowedIPOwnershipUsesNetworkPrefix(t *testing.T) {
	key := wgtypes.Key{1}
	for _, cidr := range []string{"192.0.2.19/24", "2001:db8::19/64", "::ffff:192.0.2.19/120"} {
		t.Run(cidr, func(t *testing.T) {
			prefix := netip.MustParsePrefix(cidr)
			network := prefix.Masked()
			peer := Peer{PublicKey: key.String(), AllowedIPs: []netip.Prefix{prefix, network}}
			desired, err := desiredPeers([]Peer{peer}, fullPeerConfig)
			if err != nil {
				t.Fatal(err)
			}
			live := wgtypes.Peer{PublicKey: key, AllowedIPs: []net.IPNet{iputil.IPNetFromPrefix(network)}}
			peerConfig := desired.byKey[key]
			peerConfig.live = &live
			if _, changed, err := peerConfig.changes(t.Context()); err != nil || changed {
				t.Fatalf("requested an update to a peer that already owns %s", network)
			}
			other := Peer{PublicKey: (wgtypes.Key{2}).String(), AllowedIPs: []netip.Prefix{network}}
			peer.AllowedIPs = []netip.Prefix{prefix}
			if err := ValidatePeers([]Peer{peer, other}); err == nil {
				t.Fatalf("accepted two peers owning %s", network)
			}
		})
	}
}

func TestPeerAllowedIPsMatchInAnyOrder(t *testing.T) {
	key := wgtypes.Key{1}
	v4 := netip.MustParsePrefix("192.0.2.0/24")
	v6 := netip.MustParsePrefix("::ffff:192.0.2.0/120")
	desired, err := desiredPeers([]Peer{{PublicKey: key.String(), AllowedIPs: []netip.Prefix{v6, v4}}}, fullPeerConfig)
	if err != nil {
		t.Fatal(err)
	}
	live := wgtypes.Peer{PublicKey: key, AllowedIPs: []net.IPNet{iputil.IPNetFromPrefix(v6), iputil.IPNetFromPrefix(v4)}}
	want := desired.byKey[key]
	want.live = &live
	if _, changed, err := want.changes(t.Context()); err != nil || changed {
		t.Fatal("different dump order requested a peer update")
	}

	live.AllowedIPs[0] = live.AllowedIPs[1]
	if desired.ownershipMatches(1) {
		t.Fatal("a repeated IPv4 network hid a missing mapped IPv6 network")
	}
	update, changed, err := want.changes(t.Context())
	if err != nil || !changed || !update.ReplaceAllowedIPs || !slices.EqualFunc(update.AllowedIPs, []netip.Prefix{v4, v6}, func(ip net.IPNet, prefix netip.Prefix) bool {
		return iputil.PrefixFromIPNet(ip) == prefix
	}) {
		t.Fatalf("expected replacement with both networks in canonical order, got %v", update.AllowedIPs)
	}
}

func TestVerifiedSourcesAfterPartialUpdate(t *testing.T) {
	key := wgtypes.Key{1}
	other := wgtypes.Key{2}
	site := netip.MustParsePrefix("192.0.2.0/24")
	host := netip.MustParsePrefix("192.0.2.1/32")
	missing := netip.MustParsePrefix("198.51.100.1/32")
	cover := netip.MustParsePrefix("198.51.100.0/24")
	mapped := netip.MustParsePrefix("::ffff:192.0.2.0/120")
	desired, err := desiredPeers([]Peer{{
		PublicKey: key.String(), AllowedIPs: []netip.Prefix{site, host, cover, missing, mapped},
	}}, fullPeerConfig)
	if err != nil {
		t.Fatal(err)
	}
	foreignSite := netip.MustParsePrefix("192.0.2.0/28")
	verified, err := desired.verifiedSources([]wgtypes.Peer{
		{PublicKey: key, AllowedIPs: []net.IPNet{
			iputil.IPNetFromPrefix(site), iputil.IPNetFromPrefix(host),
			iputil.IPNetFromPrefix(cover), iputil.IPNetFromPrefix(mapped),
		}},
		{PublicKey: other, AllowedIPs: []net.IPNet{iputil.IPNetFromPrefix(foreignSite)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Both final base64 digits encode the same 32 bytes because padding ignores the two low bits.
	owns := verified.ForPeer(key.String()[:42] + "B=")
	otherOwns := verified.ForPeer(other.String())
	if verified.ForPeer("invalid")(host) {
		t.Fatal("an invalid public key matched a verified source")
	}
	for _, tc := range []struct {
		prefix netip.Prefix
		want   bool
	}{
		{site, false},  // A different peer owns a more-specific live route.
		{host, true},   // This /32 still wins inside the other peer's /28.
		{cover, false}, // A desired host inside the site is missing.
		{missing, false},
		{mapped, true}, // The IPv4 change cannot affect the IPv6 family.
	} {
		if got := owns(tc.prefix); got != tc.want {
			t.Errorf("verified(%s) = %t, want %t", tc.prefix, got, tc.want)
		}
		if otherOwns(tc.prefix) {
			t.Errorf("verified %s for the wrong peer", tc.prefix)
		}
	}
}
