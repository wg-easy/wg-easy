package vpn

import (
	"errors"
	"reflect"
	"strings"
	"syscall"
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
			_, err := tt.settings.savedChanges(&cfg, live)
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
	if _, err := (AmneziaSettings{S3: new(0), S4: new(0)}).savedChanges(&cfg, d.Device); err != nil || cfg.S3 != nil || cfg.S4 != nil {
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
	if _, err := input.savedChanges(&cfg, live); err != nil || !reflect.ValueOf(cfg).IsZero() {
		t.Fatal("reapplying equivalent values should leave the device untouched")
	}
	input.RandomTrailers = new(false)
	if _, err := input.savedChanges(&cfg, live); err != nil || cfg.RandomTrailers == nil || *cfg.RandomTrailers {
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
		restart, err := (AmneziaSettings{}).savedChanges(&cfg, live)
		if err != nil || !restart || !reflect.ValueOf(cfg).IsZero() {
			t.Fatalf("version %v: restart %v, config empty %v, err %v", version, restart, reflect.ValueOf(cfg).IsZero(), err)
		}
		if version == wgtypes.AWG15 {
			restart, err = (AmneziaSettings{H1: new("1-1")}).savedChanges(&cfg, live)
			if err != nil || !restart {
				t.Fatalf("explicit default header requires the same reset: restart %v, err %v", restart, err)
			}
		}
	}
}

func TestFreshUserspaceAmnezia30CanAcceptItsFirstSetting(t *testing.T) {
	live := &wgtypes.Device{Type: wgtypes.Userspace, IsAmnezia: true, AmneziaVersion: wgtypes.AWG30}
	settings := AmneziaSettings{RekeyTimeout: new("4-6"), HeaderProtectionKey: new(wgtypes.Key{1}.String()),
		S1: new(12), S2: new(12), S3: new(12), S4: new(12)}
	var cfg wgtypes.Config
	if _, err := settings.savedChanges(&cfg, live); err != nil || cfg.HeaderProtectionKey == nil || cfg.RekeyTimeout == nil {
		t.Fatalf("3.0 fields did not reach the userspace backend: %v", err)
	}
}

func TestEmptyPacketOnLegacyKernel(t *testing.T) {
	live := &wgtypes.Device{Type: wgtypes.LinuxKernel, IsAmnezia: true, AmneziaVersion: wgtypes.AWG15}
	var cfg wgtypes.Config
	settings := AmneziaSettings{I5: new("")}
	if _, err := settings.savedChanges(&cfg, live); err != nil || cfg.I5 != nil {
		t.Fatalf("empty packet on legacy kernel: I5 = %v, err = %v", cfg.I5, err)
	}
}

func TestSaveAmneziaUserspace(t *testing.T) {
	dump := newUserspaceDump(Control{Kind: AmneziaWG, Userspace: true}, true)
	if err := readUserspaceReply(strings.NewReader("h1=1\nh2=2\nh3=3\nh4=4\nerrno=0\n\n"), dump.field); err != nil {
		t.Fatal(err)
	}
	d := &Device{Device: &dump.device}
	settings := AmneziaSettings{
		H1: new("10-12"), I3: new("<dz 2>"), PacketFormats: map[string][]string{"I3": {"modern"}},
		S1: new(10), S2: new(66), Jc: new(4), Jmin: new(30), Jmax: new(30),
	}
	if err := d.CheckSavedAmnezia(settings); err != nil {
		t.Errorf("userspace signature with header range and equal lengths: %v", err)
	}
	settings.I3 = new("<c>")
	settings.PacketFormats["I3"] = []string{"kernel"}
	if err := d.CheckSavedAmnezia(settings); !errors.Is(err, ErrPacketDescription) || !strings.Contains(err.Error(), "I3") {
		t.Fatalf("expected kernel-only signature rejection: %v", err)
	}
	d.Type = wgtypes.LinuxKernel
	if err := d.CheckSavedAmnezia(settings); err != nil {
		t.Fatalf("kernel signature: %v", err)
	}
}

func TestUnsupportedAmneziaSwitch(t *testing.T) {
	d := &Device{Device: &wgtypes.Device{Type: wgtypes.Userspace, IsAmnezia: true, AmneziaVersion: wgtypes.AWG30}}
	settings := AmneziaSettings{RandomTrailers: new(true)}
	if err := d.CheckSavedAmnezia(settings); !errors.Is(err, ErrAmneziaSettings) || !strings.Contains(err.Error(), "upgrade") || !strings.Contains(err.Error(), "amneziawg-go") {
		t.Errorf("expected a daemon upgrade instruction: %v", err)
	}
	d.Type = wgtypes.LinuxKernel
	if err := d.CheckSavedAmnezia(settings); !errors.Is(err, ErrAmneziaSettings) || strings.Contains(err.Error(), "daemon") || !strings.Contains(err.Error(), "3.1") {
		t.Fatalf("expected a kernel capability error: %v", err)
	}
}

func TestSavedAmneziaEqualJunkSizes(t *testing.T) {
	for _, size := range []*int{nil, new(0), new(30)} {
		minSize := effective(size, 0)
		live := &wgtypes.Device{Type: wgtypes.Userspace, IsAmnezia: true, AmneziaVersion: wgtypes.AWG30,
			Jc: 4, Jmin: minSize, Jmax: minSize + 1}
		settings := AmneziaSettings{Jc: new(4), Jmin: size, Jmax: size}
		var cfg wgtypes.Config
		restart, err := settings.savedChanges(&cfg, live)
		if err != nil || restart || cfg.Jmax == nil || *cfg.Jmax != minSize {
			t.Errorf("userspace failed to preserve equal bounds %d: restart %t, error %v", minSize, restart, err)
		}
	}
}

func TestProbeAmnezia(t *testing.T) {
	d := &Device{Device: &wgtypes.Device{IsAmnezia: true, Type: wgtypes.Userspace, AmneziaVersion: wgtypes.AWG30}}
	settings := AmneziaSettings{H1: new("10-12")}
	d.configure = func(wgtypes.Config) error { return errUserspaceRejected }
	if err := d.ProbeAmnezia(settings); !errors.Is(err, errUserspaceRejected) || !strings.Contains(err.Error(), "upgrade") {
		t.Errorf("rejected settings need an upgrade instruction: %v", err)
	}
	saved := DeviceSettings{PrivateKey: wgtypes.Key{1}.String(), ListenPort: 51820, Amnezia: &settings}
	if _, err := d.applySaved(t.Context(), saved, []Peer{}, nil); !errors.Is(err, errUserspaceRejected) || !strings.Contains(err.Error(), "upgrade") {
		t.Errorf("driver rejection during startup needs an upgrade instruction: %v", err)
	}
	d.configure = func(wgtypes.Config) error { return errors.Join(errUserspaceRejected, syscall.EADDRINUSE) }
	if _, err := d.applySaved(t.Context(), saved, []Peer{}, nil); !errors.Is(err, syscall.EADDRINUSE) || strings.Contains(err.Error(), "upgrade") {
		t.Errorf("a port conflict should not suggest an upgrade: %v", err)
	}
	d.configure = func(wgtypes.Config) error { return nil }
	if err := d.ProbeAmnezia(settings); err != nil {
		t.Fatal(err)
	}
}
