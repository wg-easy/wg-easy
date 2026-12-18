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
		{"legacy cookie padding", wgtypes.AWG15, AmneziaSettings{S3: new(1)}, "2.0"},
		{"legacy transport padding", wgtypes.AWG15, AmneziaSettings{S4: new(1)}, "2.0"},
		{"unsupported timing", wgtypes.AWG20, AmneziaSettings{RekeyTimeout: new("5")}, "3.0"},
		{"unsupported toggle", wgtypes.AWG30, AmneziaSettings{RandomTrailers: new(false)}, "3.1"},
		{"range overflow", wgtypes.AWG31, AmneziaSettings{RekeyTimeout: new("65535-65536")}, "invalid RekeyTimeout"},
		{"invalid key", wgtypes.AWG31, AmneziaSettings{HeaderProtectionKey: new("secret-material")}, "invalid AmneziaWG header protection key"},
		{"zero key", wgtypes.AWG31, AmneziaSettings{HeaderProtectionKey: new(wgtypes.Key{}.String())}, "invalid AmneziaWG header protection key"},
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
	var cfg wgtypes.Config
	if _, err := (AmneziaSettings{S3: new(0), S4: new(0)}).savedChanges(&cfg, d.Device, PacketSyntaxUnknown); err != nil || cfg.S3 != nil || cfg.S4 != nil {
		t.Fatalf("zero S3 and S4 on a legacy kernel should be omitted: %v", err)
	}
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

func TestLegacyDaemonPacketPreflight(t *testing.T) {
	d := &Device{Device: &wgtypes.Device{Type: wgtypes.Userspace, IsAmnezia: true, AmneziaVersion: wgtypes.AWG20, I1: "<r 12>", I2: "<r 12>"}}
	for _, syntax := range []UserspacePacketSyntax{PacketSyntaxLegacy15, PacketSyntaxLegacy20} {
		d.control.PacketSyntax = syntax
		for _, s := range []AmneziaSettings{{}, {I1: &d.I1}, {I1: &d.I1, I2: &d.I2}} {
			if err := d.CheckSavedAmnezia(s); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.CheckSavedAmnezia(AmneziaSettings{I2: &d.I2}); !errors.Is(err, ErrPacketDescription) {
			t.Fatalf("accepted a gap in the packet slots: %v", err)
		}
		for _, s := range []AmneziaSettings{{S1: new(10), S2: new(66)}, {S3: new(28)}, {S4: new(32)}} {
			if err := d.CheckSavedAmnezia(s); !errors.Is(err, ErrAmneziaSettings) {
				t.Fatalf("accepted a duplicate packet length: %v", err)
			}
		}
	}
}

type timingProbe struct{ err error }

func (p timingProbe) configure(cfg wgtypes.Config) error {
	if !reflect.DeepEqual(cfg, wgtypes.Config{RekeyTimeout: &wgtypes.UintRange{}}) {
		return errors.New("expected only the default timing probe")
	}
	return p.err
}

func TestUnidentifiedDaemonCompatibility(t *testing.T) {
	for _, modern := range []bool{false, true} {
		probe := timingProbe{}
		if !modern {
			probe.err = errUserspaceRejected
		}
		d := &Device{configure: probe.configure, Device: &wgtypes.Device{Type: wgtypes.Userspace, IsAmnezia: true, AmneziaVersion: wgtypes.AWG20, Jc: 4, Jmax: 1, I1: "<r 12>", I2: "<r 12>"}}
		s := AmneziaSettings{Jc: new(4), I1: &d.I1, I2: &d.I2}
		var cfg wgtypes.Config
		restart, err := d.savedAmneziaChanges(s, &cfg)
		if err != nil || restart || (cfg.Jmax != nil) != modern {
			t.Fatalf("modern=%t: equal bounds restart=%t cfg.Jmax=%v err=%v", modern, restart, cfg.Jmax, err)
		}
		s.I1 = nil
		if err := d.CheckSavedAmnezia(s); (err == nil) != modern {
			t.Fatalf("modern=%t: gap returned %v", modern, err)
		}
		s.I1 = &d.I1
		s.S1, s.S2 = new(10), new(66)
		if err := d.CheckSavedAmnezia(s); (err == nil) != modern {
			t.Fatalf("modern=%t: duplicate lengths returned %v", modern, err)
		}
	}
}

func TestDefaultOnlyDaemonLiveReset(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		probe := timingProbe{}
		if rejected {
			probe.err = errUserspaceRejected
		}
		d := &Device{configure: probe.configure, Device: &wgtypes.Device{Type: wgtypes.Userspace, IsAmnezia: true, AmneziaVersion: wgtypes.AWG20, Jc: 4}}
		var cfg wgtypes.Config
		restart, err := d.savedAmneziaChanges(AmneziaSettings{}, &cfg)
		if err != nil || restart != rejected || (!restart && (cfg.Jc == nil || *cfg.Jc != 0)) {
			t.Fatalf("rejected %t: restart %t, Jc %v, error %v", rejected, restart, cfg.Jc, err)
		}
	}
}

func TestSavedAmneziaEqualJunkSizes(t *testing.T) {
	for _, syntax := range []UserspacePacketSyntax{PacketSyntaxLegacy15, PacketSyntaxLegacy20, PacketSyntaxModern} {
		for _, size := range []*int{nil, new(0), new(30)} {
			minSize := effective(size, 0)
			live := &wgtypes.Device{Type: wgtypes.Userspace, IsAmnezia: true, AmneziaVersion: wgtypes.AWG20,
				Jc: 4, Jmin: minSize, Jmax: minSize + 1}
			if syntax == PacketSyntaxModern {
				live.AmneziaVersion = wgtypes.AWG31
			}
			settings := AmneziaSettings{Jc: new(4), Jmin: size, Jmax: size}
			var cfg wgtypes.Config
			restart, err := settings.savedChanges(&cfg, live, syntax)
			if err != nil || restart {
				t.Fatalf("syntax %v, equal bounds %d: restart %t, error %v", syntax, minSize, restart, err)
			}
			if syntax.legacy() {
				if !reflect.ValueOf(cfg).IsZero() {
					t.Errorf("legacy syntax %v, equal bounds %d: unexpected device change", syntax, minSize)
				}
			} else if cfg.Jmax == nil || *cfg.Jmax != minSize {
				t.Errorf("modern syntax, equal bounds %d: lost the requested change", minSize)
			}
		}
	}
}

func TestAmbiguousUserspacePacketSupport(t *testing.T) {
	for _, spec := range []string{"<c>", "<wt 100>", "<b 0x1>", "<rc 8>", "<d>"} {
		s := AmneziaSettings{I1: &spec, PacketFormats: map[string][]string{"I1": {"legacy15"}}}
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

func TestLegacyUserspaceHeaderRangesBeforeRebuild(t *testing.T) {
	for _, version := range []string{"(devel)", "v0.2.13-beta-awg-1.5-fix6", "v0.2.14-beta-awg-1.5-1"} {
		info := &debug.BuildInfo{Main: debug.Module{Path: "github.com/amnezia-vpn/amneziawg-go", Version: version}}
		syntax := DetectPacketSyntax(false, info)
		d := &Device{configure: timingProbe{}.configure, Device: &wgtypes.Device{IsAmnezia: true, Type: wgtypes.Userspace, AmneziaVersion: wgtypes.AWG20, Jc: 4},
			control: Control{PacketSyntax: syntax, HeaderRanges: SupportsHeaderRanges(syntax, info)}}
		for _, h := range []string{"10", "10-12"} {
			err := d.CheckSavedAmnezia(AmneziaSettings{H1: &h})
			reject := version != "v0.2.14-beta-awg-1.5-1" && h == "10-12"
			if reject && !errors.Is(err, ErrAmneziaSettings) || !reject && err != nil {
				t.Errorf("%s H1=%s: %v", version, h, err)
			}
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

func TestDisposableHeaderRange(t *testing.T) {
	for _, reject := range []bool{false, true} {
		called := false
		d := &Device{Device: &wgtypes.Device{IsAmnezia: true, Type: wgtypes.Userspace, AmneziaVersion: wgtypes.AWG20}, configure: func(c wgtypes.Config) error {
			if c.H1 == nil || *c.H1 != "10-12" {
				t.Fatal("missing header range")
			}
			called = true
			if reject {
				return errUserspaceRejected
			}
			return nil
		}}
		s := AmneziaSettings{H1: new("10-12")}
		if err := d.ProbeAmnezia(s); !called || errors.Is(err, errUserspaceRejected) != reject || !reject && err != nil {
			t.Fatalf("probe reject=%t: %v", reject, err)
		}
		if err := d.CheckSavedAmnezia(s); !errors.Is(err, ErrAmneziaSettings) {
			t.Fatalf("probe relaxed serving check: %v", err)
		}
	}
}

func TestRollbackUsesObservedPacket(t *testing.T) {
	for _, typ := range []wgtypes.DeviceType{wgtypes.LinuxKernel, wgtypes.Userspace} {
		d := &Device{Device: &wgtypes.Device{IsAmnezia: true, Type: typ, AmneziaVersion: wgtypes.AWG20, I1: "<b 0x11>"}}
		saved := d.TransportSettings()
		d.I1 = "<b 0x22>"
		cfg, err := d.transportChanges(saved)
		if err != nil || cfg == nil || cfg.I1 == nil || *cfg.I1 != "<b 0x11>" {
			t.Fatalf("lost observed packet for %s: %v", typ, err)
		}
	}
}
