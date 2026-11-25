package vpn

import (
	"fmt"
	"strings"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
)

// UAPI distinguishes an omitted setting from an explicit zero or empty string.
func writeSetting[T int | string | wgtypes.UintRange](b *strings.Builder, name string, value *T) {
	if value != nil {
		fmt.Fprintf(b, "%s=%v\n", name, *value)
	}
}

func writeSwitch(b *strings.Builder, name string, enabled *bool) {
	if enabled != nil {
		if *enabled {
			fmt.Fprintf(b, "%s=1\n", name)
		} else {
			fmt.Fprintf(b, "%s=0\n", name)
		}
	}
}

func userspaceConfig(cfg wgtypes.Config) string {
	var b strings.Builder
	b.WriteString("set=1\n")
	if cfg.PrivateKey != nil {
		fmt.Fprintf(&b, "private_key=%x\n", cfg.PrivateKey[:])
	}
	writeSetting(&b, "listen_port", cfg.ListenPort)
	if cfg.FirewallMark != nil {
		fmt.Fprintf(&b, "fwmark=%d\n", uint32(*cfg.FirewallMark))
	}
	writeSetting(&b, "jc", cfg.Jc)
	writeSetting(&b, "jmin", cfg.Jmin)
	writeSetting(&b, "jmax", cfg.Jmax)
	writeSetting(&b, "s1", cfg.S1)
	writeSetting(&b, "s2", cfg.S2)
	writeSetting(&b, "s3", cfg.S3)
	writeSetting(&b, "s4", cfg.S4)
	writeSetting(&b, "h1", cfg.H1)
	writeSetting(&b, "h2", cfg.H2)
	writeSetting(&b, "h3", cfg.H3)
	writeSetting(&b, "h4", cfg.H4)
	writeSetting(&b, "i1", cfg.I1)
	writeSetting(&b, "i2", cfg.I2)
	writeSetting(&b, "i3", cfg.I3)
	writeSetting(&b, "i4", cfg.I4)
	writeSetting(&b, "i5", cfg.I5)
	if cfg.HeaderProtectionKey != nil {
		fmt.Fprintf(&b, "header_protection_key=%x\n", cfg.HeaderProtectionKey[:])
	}
	writeSetting(&b, "content_padding_addition", cfg.ContentPaddingAddition)
	writeSetting(&b, "rekey_after_time", cfg.RekeyAfterTime)
	writeSetting(&b, "rekey_timeout", cfg.RekeyTimeout)
	writeSetting(&b, "reject_after_time", cfg.RejectAfterTime)
	writeSetting(&b, "keepalive_timeout", cfg.KeepaliveTimeout)
	writeSetting(&b, "max_handshake_attempts", cfg.MaxHandshakeAttempts)
	writeSwitch(&b, "random_trailers", cfg.RandomTrailers)
	writeSwitch(&b, "disable_cookies", cfg.DisableCookies)
	if cfg.ReplacePeers {
		b.WriteString("replace_peers=true\n")
	}
	for _, p := range cfg.Peers {
		writeUserspacePeer(&b, p)
	}
	b.WriteByte('\n')
	return b.String()
}

func writeUserspacePeer(b *strings.Builder, p wgtypes.PeerConfig) {
	fmt.Fprintf(b, "public_key=%x\n", p.PublicKey[:])
	if p.Remove {
		b.WriteString("remove=true\n")
	}
	if p.UpdateOnly {
		b.WriteString("update_only=true\n")
	}
	if p.PresharedKey != nil {
		fmt.Fprintf(b, "preshared_key=%x\n", p.PresharedKey[:])
	}
	if p.Endpoint != nil {
		fmt.Fprintf(b, "endpoint=%s\n", p.Endpoint)
	}
	if p.PersistentKeepaliveInterval != nil {
		fmt.Fprintf(b, "persistent_keepalive_interval=%d\n", *p.PersistentKeepaliveInterval/time.Second)
	}
	if p.ReplaceAllowedIPs {
		b.WriteString("replace_allowed_ips=true\n")
	}
	for _, ip := range p.AllowedIPs {
		fmt.Fprintf(b, "allowed_ip=%s\n", iputil.PrefixFromIPNet(ip))
	}
}
