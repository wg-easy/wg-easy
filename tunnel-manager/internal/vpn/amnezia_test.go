package vpn

import (
	"errors"
	"reflect"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

func TestAmneziaChanges(t *testing.T) {
	for _, tt := range []struct {
		name      string
		version   wgtypes.AmneziaVersion
		settings  AmneziaSettings
		wantError string
	}{
		{"plain WireGuard", wgtypes.AWGNone, AmneziaSettings{Jc: new(4)}, "require an amneziawg interface"},
		{"legacy header range", wgtypes.AWG15, AmneziaSettings{H1: new("10-12")}, "2.0"},
		{"legacy custom packet", wgtypes.AWG15, AmneziaSettings{I5: new("<b 0x01>")}, "2.0"},
		{"unsupported timing", wgtypes.AWG20, AmneziaSettings{RekeyTimeout: new("5")}, "3.0"},
		{"unsupported toggle", wgtypes.AWG30, AmneziaSettings{RandomTrailers: new(false)}, "3.1"},
		{"overlapping headers", wgtypes.AWG31, AmneziaSettings{H1: new("10-20"), H2: new("20-30")}, "H1 and H2 overlap"},
		{"range overflow", wgtypes.AWG31, AmneziaSettings{RekeyTimeout: new("65535-65536")}, "invalid RekeyTimeout"},
		{"inverted junk sizes", wgtypes.AWG31, AmneziaSettings{Jmin: new(20), Jmax: new(10)}, "Jmin exceeds Jmax"},
		{"minimum above default maximum", wgtypes.AWG31, AmneziaSettings{Jmin: new(10)}, "Jmin exceeds Jmax"},
		{"invalid key", wgtypes.AWG31, AmneziaSettings{HeaderProtectionKey: new("secret-material")}, "invalid AmneziaWG header protection key"},
		{"missing nonce space", wgtypes.AWG31, AmneziaSettings{HeaderProtectionKey: new(wgtypes.Key{1}.String())}, "at least 12"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			live := &wgtypes.Device{IsAmnezia: tt.version != wgtypes.AWGNone, AmneziaVersion: tt.version}
			var cfg wgtypes.Config
			_, err := tt.settings.savedChanges(&cfg, live, PacketSyntaxUnknown)
			if err == nil || !strings.Contains(err.Error(), tt.wantError) || strings.Contains(err.Error(), "secret-material") {
				t.Fatal("expected a field-specific error without key material")
			}
		})
	}
}

func TestLegacyHandshakePadding(t *testing.T) {
	d := &Device{Device: &wgtypes.Device{
		Type: wgtypes.LinuxKernel, IsAmnezia: true, AmneziaVersion: wgtypes.AWG15,
		S1: 10, S2: 60,
	}}
	// On save, omitted S1 resets to zero, giving both messages a length of 148.
	saved := AmneziaSettings{S2: new(56)}
	if err := d.CheckSavedAmnezia(saved); !errors.Is(err, ErrAmneziaSettings) || !strings.Contains(err.Error(), "148 bytes") {
		t.Errorf("expected a handshake length error on save, got %v", err)
	}
	if err := d.CheckSavedAmnezia(AmneziaSettings{S2: new(55)}); err != nil {
		t.Fatalf("distinct lengths on legacy kernel: %v", err)
	}
	d.AmneziaVersion = wgtypes.AWG20
	if err := d.CheckSavedAmnezia(saved); err != nil {
		t.Fatalf("netlink version 2 rejected equal lengths: %v", err)
	}
}

func TestSavedAmneziaChecksOmittedLegacyHeaderDefaults(t *testing.T) {
	live := &wgtypes.Device{Type: wgtypes.Userspace, IsAmnezia: true, AmneziaVersion: wgtypes.AWG20}
	_, err := (AmneziaSettings{H1: new("2")}).savedChanges(&wgtypes.Config{}, live, PacketSyntaxUnknown)
	if err == nil || !strings.Contains(err.Error(), "H1 and H2 overlap") {
		t.Fatalf("header collided with H2 default: %v", err)
	}
}

func TestLegacyKernelReservedHeaders(t *testing.T) {
	d := &Device{Device: &wgtypes.Device{Type: wgtypes.LinuxKernel, IsAmnezia: true, AmneziaVersion: wgtypes.AWG15}}
	for _, h1 := range []string{"0", "2"} {
		// Moving H2 avoids an overlap, but v1 still ignores the reserved H1.
		saved := AmneziaSettings{H1: &h1, H2: new("5")}
		if err := d.CheckSavedAmnezia(saved); !errors.Is(err, ErrAmneziaSettings) {
			t.Errorf("v1 accepted H1=%s: %v", h1, err)
		}
	}
	for _, h1 := range []string{"1", "5"} {
		if err := d.CheckSavedAmnezia(AmneziaSettings{H1: &h1}); err != nil {
			t.Errorf("v1 rejected H1=%s: %v", h1, err)
		}
	}
}

func TestSavedAmneziaRejectsZeroHeaderProtectionKey(t *testing.T) {
	s := AmneziaSettings{HeaderProtectionKey: new((wgtypes.Key{}).String()),
		S1: new(12), S2: new(12), S3: new(12), S4: new(12)}
	for _, backend := range []wgtypes.DeviceType{wgtypes.Userspace, wgtypes.LinuxKernel} {
		live := &wgtypes.Device{Type: backend, IsAmnezia: true, AmneziaVersion: wgtypes.AWG31}
		if _, err := s.savedChanges(&wgtypes.Config{}, live, PacketSyntaxUnknown); err == nil || !strings.Contains(err.Error(), "must be nonzero") {
			t.Fatalf("%s accepted or misreported a saved zero key: %v", backend, err)
		}
	}
}

func TestAmneziaOnlyWritesChangedSettings(t *testing.T) {
	live := &wgtypes.Device{
		IsAmnezia: true, AmneziaVersion: wgtypes.AWG31, RandomTrailers: true, Jmax: 100,
		H1: wgtypes.UintRange{Lo: 5, Hi: 5}, H2: wgtypes.UintRange{Lo: 2, Hi: 2},
		H3: wgtypes.UintRange{Lo: 3, Hi: 3}, H4: wgtypes.UintRange{Lo: 4, Hi: 4},
		RekeyTimeout: &wgtypes.UintRange{Lo: 4, Hi: 6},
	}
	input := AmneziaSettings{H1: new("5-5"), Jmax: new(100), RekeyTimeout: new("4-6"), RandomTrailers: new(true)}
	var cfg wgtypes.Config
	if _, err := input.savedChanges(&cfg, live, PacketSyntaxUnknown); err != nil || !reflect.ValueOf(cfg).IsZero() {
		t.Fatal("reapplying equivalent values should leave the device untouched")
	}
	input.RandomTrailers = new(false)
	if _, err := input.savedChanges(&cfg, live, PacketSyntaxUnknown); err != nil || cfg.RandomTrailers == nil || *cfg.RandomTrailers {
		t.Fatal("explicit false should disable a running setting")
	}
}

func TestSavedAmneziaRequiresFreshKernelForUnresettableSettings(t *testing.T) {
	live := &wgtypes.Device{Type: wgtypes.LinuxKernel, IsAmnezia: true,
		H1: wgtypes.UintRange{Lo: 100, Hi: 100}, H2: wgtypes.UintRange{Lo: 2, Hi: 2},
		H3: wgtypes.UintRange{Lo: 3, Hi: 3}, H4: wgtypes.UintRange{Lo: 4, Hi: 4}}
	for _, version := range []wgtypes.AmneziaVersion{wgtypes.AWG15, wgtypes.AWG31} {
		live.AmneziaVersion = version
		if version == wgtypes.AWG31 {
			live.HeaderProtectionKey = &[32]byte{1}
		}
		var cfg wgtypes.Config
		restart, err := (AmneziaSettings{}).savedChanges(&cfg, live, PacketSyntaxUnknown)
		if err != nil || !restart || !reflect.ValueOf(cfg).IsZero() {
			t.Fatalf("version %v: restart %v, config empty %v, err %v", version, restart, reflect.ValueOf(cfg).IsZero(), err)
		}
		if version == wgtypes.AWG15 {
			restart, err = (AmneziaSettings{H1: new("1-1")}).savedChanges(&cfg, live, PacketSyntaxUnknown)
			if err != nil || !restart {
				t.Fatalf("explicit default header requires the same reset: restart %v, err %v", restart, err)
			}
		}
	}
}

func TestFreshUserspaceAmnezia30CanAcceptItsFirstSetting(t *testing.T) {
	live := &wgtypes.Device{Type: wgtypes.Userspace, IsAmnezia: true, AmneziaVersion: wgtypes.AWG20}
	settings := AmneziaSettings{RekeyTimeout: new("4-6"), HeaderProtectionKey: new(wgtypes.Key{1}.String()),
		S1: new(12), S2: new(12), S3: new(12), S4: new(12)}
	var cfg wgtypes.Config
	if _, err := settings.savedChanges(&cfg, live, PacketSyntaxUnknown); err != nil || cfg.HeaderProtectionKey == nil || cfg.RekeyTimeout == nil {
		t.Fatalf("3.0 fields did not reach the userspace backend: %v", err)
	}
	settings = AmneziaSettings{RekeyTimeout: new("0")}
	cfg = wgtypes.Config{}
	if _, err := settings.savedChanges(&cfg, live, PacketSyntaxUnknown); err != nil || cfg.RekeyTimeout == nil {
		t.Fatalf("daemon must validate an explicit 3.0 field even at its default: %v", err)
	}
}

func TestEmptyPacketOnLegacyKernel(t *testing.T) {
	live := &wgtypes.Device{Type: wgtypes.LinuxKernel, IsAmnezia: true, AmneziaVersion: wgtypes.AWG15}
	var cfg wgtypes.Config
	settings := AmneziaSettings{I5: new("")}
	if _, err := settings.savedChanges(&cfg, live, PacketSyntaxUnknown); err != nil || cfg.I5 != nil {
		t.Fatalf("empty packet on legacy kernel: I5 = %v, err = %v", cfg.I5, err)
	}
}

func TestAmneziaPacketDescriptions(t *testing.T) {
	for _, tc := range []struct {
		spec              string
		kernel, userspace bool
	}{
		{"<b 0x0102><r 4><t><rc 2><rd 3>", true, true},
		{"<b 0102>", false, true},
		{"<c>", true, false},
		{"<d><ds><dz 2>", false, true},
		{"plain text", false, false},
		{"<>", false, false},
		{"<t extra>", false, true},
		{"<r  2>", false, true},
		{"<r 2 extra>", false, true},
		{"<r 65535><ds><d>", false, true},
		{"<b 0x1>", false, false},
		{"<r -1>", false, false},
		{"<r 65535><t>", false, false},
		{"<unknown>", false, false},
		{"<b 0x01", false, false},
	} {
		s := AmneziaSettings{I5: &tc.spec}
		for _, backend := range []wgtypes.DeviceType{wgtypes.LinuxKernel, wgtypes.Userspace} {
			err := s.checkPackets(&wgtypes.Device{Type: backend, AmneziaVersion: wgtypes.AWG31}, PacketSyntaxUnknown, false)
			want := tc.userspace
			if backend == wgtypes.LinuxKernel {
				want = tc.kernel
			}
			if (err == nil) != want || err != nil && !strings.Contains(err.Error(), "I5") {
				t.Errorf("%s on %v: %v", tc.spec, backend, err)
			}
		}
	}
}

func TestAmbiguousUserspacePacketSupport(t *testing.T) {
	for _, spec := range []string{"<c>", "<wt 100>", "<b 0x1>", "<rc 8>", "<d>"} {
		s := AmneziaSettings{I1: &spec}
		d := &Device{Device: &wgtypes.Device{Type: wgtypes.Userspace, IsAmnezia: true, AmneziaVersion: wgtypes.AWG20}}
		if err := d.CheckSavedAmnezia(s); !errors.Is(err, ErrPacketDescription) || errors.Is(err, ErrAmneziaSettings) {
			t.Fatalf("preflight for unconfirmed signature %q: %v", spec, err)
		}
		// Clearing a different packet can require rebuilding an older daemon.
		d.I2 = "<r 12>"
		if _, err := d.savedAmneziaChanges(s, &wgtypes.Config{}); !errors.Is(err, ErrPacketDescription) || !errors.Is(err, ErrAmneziaSettings) {
			t.Fatalf("automatic restart with unconfirmed signature %q: %v", spec, err)
		}
		d.I2 = ""
		if restart, err := d.savedAmneziaChanges(s, &wgtypes.Config{}); err != nil || restart {
			t.Fatalf("restoring %q through a fresh daemon: %v", spec, err)
		}
		d.I1 = spec
		if err := d.CheckSavedAmnezia(s); err != nil {
			t.Fatalf("cannot keep an installed legacy signature %q: %v", spec, err)
		}
	}
}

func TestDetectPacketSyntax(t *testing.T) {
	const upstream = "github.com/amnezia-vpn/amneziawg-go"
	for _, tc := range []struct {
		header  bool
		path    string
		version string
		want    UserspacePacketSyntax
	}{
		{true, "", "", PacketSyntaxModern},
		{false, upstream, "v0.2.13-beta-awg-1.5-fix6", PacketSyntaxLegacy15},
		{false, upstream, "v0.2.14-beta-awg-1.5-1", PacketSyntaxLegacy15},
		{false, upstream, "v0.2.15", PacketSyntaxLegacy20},
		{false, upstream, "(devel)", PacketSyntaxUnknown},
		{false, "example.com/custom-daemon", "v0.2.15", PacketSyntaxUnknown},
		{false, "", "", PacketSyntaxUnknown},
	} {
		var info *debug.BuildInfo
		if tc.path != "" {
			info = &debug.BuildInfo{Main: debug.Module{Path: tc.path, Version: tc.version}}
		}
		if got := DetectPacketSyntax(tc.header, info); got != tc.want {
			t.Errorf("H1=%t, module %q %q: syntax = %d, want %d", tc.header, tc.path, tc.version, got, tc.want)
		}
	}
}

func TestUserspacePacketGrammars(t *testing.T) {
	live := &wgtypes.Device{Type: wgtypes.Userspace, IsAmnezia: true, AmneziaVersion: wgtypes.AWG20}
	for _, tc := range []struct {
		spec                                     string
		legacy15, legacy20, modern, unidentified bool
	}{
		{"<b 0x01><r 1000><t>", true, true, true, true},
		{"<r\t3>", true, true, true, true},
		{"<b 0x>", true, true, false, false},
		{"<rc 8><rd 2>", false, true, true, false},
		{"<d><ds><dz 2>", false, false, true, false},
		{"<r 1001>", false, false, true, false},
		{"<t><t>", false, false, true, false},
		{"<b 0102>", false, false, true, false},
		{"<r 8 ignored>", false, false, true, false},
		{"<c><wt 30>", true, false, false, false},
		{"<c><c>", false, false, false, false},
	} {
		s := AmneziaSettings{I2: &tc.spec}
		for syntax, accepts := range map[UserspacePacketSyntax]bool{
			PacketSyntaxLegacy15: tc.legacy15, PacketSyntaxLegacy20: tc.legacy20,
			PacketSyntaxModern: tc.modern, PacketSyntaxUnknown: tc.unidentified,
		} {
			err := s.checkPackets(live, syntax, false)
			if (err == nil) != accepts || (err != nil && !errors.Is(err, ErrPacketDescription)) {
				t.Errorf("syntax %d, %q: %v", syntax, tc.spec, err)
			}
		}
	}
}
