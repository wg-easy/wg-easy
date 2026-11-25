package vpn

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

func TestUserspaceConfig(t *testing.T) {
	if got := userspaceConfig(wgtypes.Config{}); got != "set=1\n\n" {
		t.Fatal("zero config included a setting")
	}
	var zero wgtypes.Key
	first, second := wgtypes.Key{1}, wgtypes.Key{2}
	ip := net.ParseIP("192.0.2.7")
	cfg := wgtypes.Config{
		PrivateKey: &first, ListenPort: new(51820), FirewallMark: new(0),
		Jc: new(0), S4: new(12), H1: new("10-15"), I5: new(""),
		HeaderProtectionKey: (*[32]byte)(&zero), RekeyTimeout: &wgtypes.UintRange{Lo: 4, Hi: 6},
		RandomTrailers: new(true), DisableCookies: new(false),
		ReplacePeers: true,
		Peers: []wgtypes.PeerConfig{
			{PublicKey: first, Remove: true},
			{PublicKey: second, PresharedKey: &zero, UpdateOnly: true, ReplaceAllowedIPs: true,
				Endpoint:                    &net.UDPAddr{IP: net.ParseIP("fe80::1"), Zone: "lan0", Port: 1234},
				PersistentKeepaliveInterval: new(25 * time.Second),
				AllowedIPs:                  []net.IPNet{{IP: ip, Mask: net.CIDRMask(32, 32)}, {IP: ip, Mask: net.CIDRMask(128, 128)}},
			},
		},
	}
	want := fmt.Sprintf(`set=1
private_key=%x
listen_port=51820
fwmark=0
jc=0
s4=12
h1=10-15
i5=
header_protection_key=%x
rekey_timeout=4-6
random_trailers=1
disable_cookies=0
replace_peers=true
public_key=%x
remove=true
public_key=%x
update_only=true
preshared_key=%x
endpoint=[fe80::1%%lan0]:1234
persistent_keepalive_interval=25
replace_allowed_ips=true
allowed_ip=192.0.2.7/32
allowed_ip=::ffff:192.0.2.7/128

`, first[:], zero[:], first[:], second[:], zero[:])
	if got := userspaceConfig(cfg); got != want {
		t.Errorf("UAPI update = %q, want %q", got, want)
	}
}
