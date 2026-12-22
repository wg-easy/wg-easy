package vpn

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"syscall"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

// AmneziaSettings uses the field names and range notation of an AWG configuration.
// A nil field leaves the kernel default in place on a newly started device.
type AmneziaSettings struct {
	PacketFormats          map[string][]string `json:"packetFormats,omitempty"`
	Jc, Jmin, Jmax         *int
	S1, S2, S3, S4         *int
	H1, H2, H3, H4         *string
	I1, I2, I3, I4, I5     *string
	HeaderProtectionKey    *string
	ContentPaddingAddition *string
	RekeyAfterTime         *string
	RekeyTimeout           *string
	RejectAfterTime        *string
	KeepaliveTimeout       *string
	MaxHandshakeAttempts   *string
	RandomTrailers         *bool
	DisableCookies         *bool
}

const upgradeAmnezia = "upgrade the userspace daemon or use the bundled amneziawg-go"

var ErrAmneziaSettings = errors.New("invalid AmneziaWG settings")
var errPlainWireGuard = errors.New("AmneziaWG settings require an amneziawg interface")

// CheckSavedAmnezia validates against the serving driver without writing to it.
func (d *Device) CheckSavedAmnezia(s AmneziaSettings) error {
	_, err := d.savedAmneziaChanges(s, nil)
	return err
}

// ProbeAmnezia applies the proposed transport to a disposable, unconfigured
// userspace device before a restart can disturb a serving tunnel.
func (d *Device) ProbeAmnezia(s AmneziaSettings) error {
	var cfg wgtypes.Config
	restart, err := d.savedAmneziaChanges(s, &cfg)
	if err != nil {
		return err
	}
	if restart {
		return fmt.Errorf("%w: replacement daemon cannot apply settings to a fresh interface", ErrAmneziaSettings)
	}
	return d.writeSettings(cfg)
}

// A rejected AmneziaWG setting on a custom daemon needs an upgrade.
// Keep ordinary bind failures distinct from capability failures.
func (d *Device) writeSettings(cfg wgtypes.Config) error {
	err := d.configure(cfg)
	if d.IsAmnezia && errors.Is(err, errUserspaceRejected) && !errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("%w: %w, %s", ErrAmneziaSettings, err, upgradeAmnezia)
	}
	return err
}

func (d *Device) savedAmneziaChanges(s AmneziaSettings, cfg *wgtypes.Config) (bool, error) {
	restart, err := s.savedChanges(cfg, d.Device)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrAmneziaSettings, err)
	}
	return restart, nil
}

// Settings captures the serving interface for a down hook after a partial write.
func (d *Device) Settings() DeviceSettings {
	settings := DeviceSettings{PrivateKey: d.PrivateKey.String(), ListenPort: uint16(d.ListenPort)}
	if d.IsAmnezia {
		settings.Amnezia = new(d.transportSettings())
	}
	return settings
}

// transportSettings snapshots the live transport independently of keys and peers.
func (d *Device) transportSettings() AmneziaSettings {
	s := AmneziaSettings{S1: new(d.S1), S2: new(d.S2), S3: new(d.S3), S4: new(d.S4)}
	if d.HeaderProtectionKey != nil && *d.HeaderProtectionKey != ([32]byte{}) {
		s.HeaderProtectionKey = new(wgtypes.Key(*d.HeaderProtectionKey).String())
	}
	s.Jc, s.Jmin, s.Jmax = new(d.Jc), new(d.Jmin), new(d.Jmax)
	s.I1, s.I2, s.I3, s.I4, s.I5 = new(d.I1), new(d.I2), new(d.I3), new(d.I4), new(d.I5)
	headers := [...]**string{&s.H1, &s.H2, &s.H3, &s.H4}
	for i, r := range [...]wgtypes.UintRange{d.H1, d.H2, d.H3, d.H4} {
		*headers[i] = new(r.String())
	}
	rangeText := func(r *wgtypes.UintRange) *string {
		if r == nil {
			return nil
		}
		return new(r.String())
	}
	s.ContentPaddingAddition = rangeText(d.ContentPaddingAddition)
	s.RekeyAfterTime, s.RekeyTimeout = rangeText(d.RekeyAfterTime), rangeText(d.RekeyTimeout)
	s.RejectAfterTime, s.KeepaliveTimeout = rangeText(d.RejectAfterTime), rangeText(d.KeepaliveTimeout)
	s.MaxHandshakeAttempts = rangeText(d.MaxHandshakeAttempts)
	if d.AmneziaVersion >= wgtypes.AWG31 {
		s.RandomTrailers, s.DisableCookies = new(d.RandomTrailers), new(d.DisableCookies)
	}
	return s
}

func changed[T comparable](want *T, live T) *T {
	if want == nil || *want == live {
		return nil
	}
	return want
}

func effective[T any](want *T, live T) T {
	if want == nil {
		return live
	}
	return *want
}

// A saved snapshot omits settings to restore their fresh-device defaults.
func (s AmneziaSettings) savedChanges(cfg *wgtypes.Config, live *wgtypes.Device) (bool, error) {
	if !live.IsAmnezia {
		return false, errPlainWireGuard
	}
	version := live.AmneziaVersion
	if version < wgtypes.AWG15 {
		return false, errors.New("unsupported AmneziaWG netlink version")
	}
	if version < wgtypes.AWG20 {
		if effective(s.S3, 0) != 0 || effective(s.S4, 0) != 0 {
			return false, errors.New("S3 and S4 require AmneziaWG 2.0 or newer")
		}
		// Older exports omitted these fields when their saved value was zero.
		s.S3, s.S4 = nil, nil
	}
	if version < wgtypes.AWG31 && (s.RandomTrailers != nil || s.DisableCookies != nil) {
		if live.Type == wgtypes.Userspace {
			return false, fmt.Errorf("RandomTrailers and DisableCookies require AmneziaWG 3.1 or newer, %s", upgradeAmnezia)
		}
		return false, errors.New("RandomTrailers and DisableCookies require AmneziaWG 3.1 or newer")
	}
	// The v1 kernel widens equal bounds when junk is enabled.
	if version == wgtypes.AWG15 {
		minSize := effective(s.Jmin, 0)
		if effective(s.Jc, 0) > 0 && minSize == effective(s.Jmax, 0) {
			s.Jmax = new(minSize + 1)
		}
	}
	if err := s.checkPackets(live); err != nil {
		return false, err
	}
	restart := s.fillDefaults(live)
	if cfg == nil || restart {
		cfg = &wgtypes.Config{} // Validate the settings without patching the serving device.
	}
	cfg.I1, cfg.I2, cfg.I3 = changed(s.I1, live.I1), changed(s.I2, live.I2), changed(s.I3, live.I3)
	cfg.I4, cfg.I5 = changed(s.I4, live.I4), changed(s.I5, live.I5)
	cfg.Jc = changed(s.Jc, live.Jc)
	cfg.Jmin, cfg.Jmax = changed(s.Jmin, live.Jmin), changed(s.Jmax, live.Jmax)
	if err := s.sharedChanges(cfg, live); err != nil {
		return false, err
	}
	// Netlink version 1 replaces the entire packet configuration on any change.
	if version == wgtypes.AWG15 && (cfg.Jc != nil || cfg.Jmin != nil || cfg.Jmax != nil ||
		cfg.S1 != nil || cfg.S2 != nil || cfg.H1 != nil || cfg.H2 != nil || cfg.H3 != nil || cfg.H4 != nil) {
		cfg.Jc, cfg.Jmin, cfg.Jmax = s.Jc, s.Jmin, s.Jmax
		cfg.S1, cfg.S2 = s.S1, s.S2
		cfg.H1, cfg.H2, cfg.H3, cfg.H4 = s.H1, s.H2, s.H3, s.H4
	}
	cfg.DisableCookies = changed(s.DisableCookies, live.DisableCookies)
	return restart, s.timingChanges(cfg, live)
}

// fillDefaults supplies omitted settings for this backend and reports whether
// restoring any of them requires a fresh interface.
func (s *AmneziaSettings) fillDefaults(live *wgtypes.Device) (restart bool) {
	numbers := []**int{&s.Jc, &s.Jmin, &s.Jmax, &s.S1, &s.S2}
	if live.AmneziaVersion >= wgtypes.AWG20 {
		numbers = append(numbers, &s.S3, &s.S4)
		for _, p := range []**string{&s.I1, &s.I2, &s.I3, &s.I4, &s.I5} {
			if *p == nil {
				*p = new("")
			}
		}
	}
	for _, p := range numbers {
		if *p == nil {
			*p = new(0)
		}
	}
	headers := [...]wgtypes.UintRange{live.H1, live.H2, live.H3, live.H4}
	for i, p := range []**string{&s.H1, &s.H2, &s.H3, &s.H4} {
		defaultHeader := strconv.Itoa(i + 1)
		if *p == nil {
			*p = &defaultHeader
		}
		// The v1 kernel accepts only custom header numbers above four.
		// An explicit default has the same meaning as an omitted header.
		if live.AmneziaVersion == wgtypes.AWG15 && !headers[i].IsZero() {
			want, err := wgtypes.ParseUintRange(**p)
			if err == nil && want != headers[i] && want.String() == defaultHeader {
				restart = true
			}
		}
	}
	if live.AmneziaVersion >= wgtypes.AWG30 {
		for _, p := range []**string{&s.ContentPaddingAddition, &s.RekeyAfterTime, &s.RekeyTimeout, &s.RejectAfterTime, &s.KeepaliveTimeout, &s.MaxHandshakeAttempts} {
			if *p == nil {
				*p = new("0")
			}
		}
	}
	if live.AmneziaVersion >= wgtypes.AWG31 {
		if s.RandomTrailers == nil {
			s.RandomTrailers = new(false)
		}
		if s.DisableCookies == nil {
			s.DisableCookies = new(false)
		}
	}
	// Netlink treats even an all-zero key as enabled. Only a fresh link can
	// disable kernel header protection.
	if s.HeaderProtectionKey == nil && live.HeaderProtectionKey != nil && live.Type != wgtypes.Userspace {
		restart = true
	}
	return restart
}

func (s *AmneziaSettings) timingChanges(cfg *wgtypes.Config, live *wgtypes.Device) error {
	for _, field := range []struct {
		name string
		want *string
		live *wgtypes.UintRange
		dst  **wgtypes.UintRange
	}{
		{"ContentPaddingAddition", s.ContentPaddingAddition, live.ContentPaddingAddition, &cfg.ContentPaddingAddition},
		{"RekeyAfterTime", s.RekeyAfterTime, live.RekeyAfterTime, &cfg.RekeyAfterTime},
		{"RekeyTimeout", s.RekeyTimeout, live.RekeyTimeout, &cfg.RekeyTimeout},
		{"RejectAfterTime", s.RejectAfterTime, live.RejectAfterTime, &cfg.RejectAfterTime},
		{"KeepaliveTimeout", s.KeepaliveTimeout, live.KeepaliveTimeout, &cfg.KeepaliveTimeout},
		{"MaxHandshakeAttempts", s.MaxHandshakeAttempts, live.MaxHandshakeAttempts, &cfg.MaxHandshakeAttempts},
	} {
		if field.want == nil {
			continue
		}
		if live.AmneziaVersion < wgtypes.AWG30 {
			return fmt.Errorf("%s requires AmneziaWG 3.0 or newer", field.name)
		}
		r, err := wgtypes.ParseUintRange(*field.want)
		if err != nil || r.Hi > math.MaxUint16 {
			return fmt.Errorf("invalid %s range", field.name)
		}
		if effective(field.live, wgtypes.UintRange{}) != r {
			*field.dst = &r
		}
	}
	return nil
}

// sharedChanges compares only the settings clients must share with the server.
func (s *AmneziaSettings) sharedChanges(cfg *wgtypes.Config, live *wgtypes.Device) error {
	cfg.S1, cfg.S2 = changed(s.S1, live.S1), changed(s.S2, live.S2)
	cfg.S3, cfg.S4 = changed(s.S3, live.S3), changed(s.S4, live.S4)
	legacy := live.AmneziaVersion == wgtypes.AWG15
	if legacy && live.Type == wgtypes.LinuxKernel {
		const initiationSize, responseSize = 148, 92
		initiation := initiationSize + *s.S1
		if initiation == responseSize+*s.S2 {
			return fmt.Errorf("S1 and S2 give both AmneziaWG v1 handshake messages a length of %d bytes", initiation)
		}
	}
	headers := []struct {
		want *string
		live wgtypes.UintRange
		dst  **string
	}{
		{s.H1, live.H1, &cfg.H1},
		{s.H2, live.H2, &cfg.H2},
		{s.H3, live.H3, &cfg.H3},
		{s.H4, live.H4, &cfg.H4},
	}
	for i, header := range headers {
		r, err := wgtypes.ParseUintRange(*header.want)
		if err != nil {
			return fmt.Errorf("invalid H%d range", i+1)
		}
		if live.AmneziaVersion < wgtypes.AWG20 && r.Lo != r.Hi {
			return fmt.Errorf("header H%d ranges require AmneziaWG 2.0 or newer", i+1)
		}
		if legacy && live.Type == wgtypes.LinuxKernel && r.Lo <= 4 && r.Lo != uint32(i+1) {
			return fmt.Errorf("header H%d must be its default %d or greater than 4 on AmneziaWG v1", i+1, i+1)
		}
		if r != header.live {
			*header.dst = header.want
		}
	}
	if s.HeaderProtectionKey != nil {
		if live.AmneziaVersion < wgtypes.AWG30 {
			return errors.New("HeaderProtectionKey requires AmneziaWG 3.0 or newer")
		}
		key, err := wgtypes.ParseKey(*s.HeaderProtectionKey)
		if err != nil || key == (wgtypes.Key{}) {
			return errors.New("invalid AmneziaWG header protection key")
		}
		if live.HeaderProtectionKey == nil || *live.HeaderProtectionKey != key {
			cfg.HeaderProtectionKey = (*[32]byte)(&key)
		}
	} else if live.HeaderProtectionKey != nil && (live.Type != wgtypes.Userspace || *live.HeaderProtectionKey != ([32]byte{})) {
		cfg.HeaderProtectionKey = new([32]byte)
	}
	cfg.RandomTrailers = changed(s.RandomTrailers, live.RandomTrailers)
	return nil
}

func (s AmneziaSettings) verifyShared(live *wgtypes.Device) error {
	s.fillDefaults(live)
	var diff wgtypes.Config
	if err := s.sharedChanges(&diff, live); err != nil {
		return err
	}
	for i, padding := range [...]*int{diff.S1, diff.S2, diff.S3, diff.S4} {
		if padding != nil {
			return fmt.Errorf("replacement transport padding differs from the requested S%d", i+1)
		}
	}
	for i, header := range [...]*string{diff.H1, diff.H2, diff.H3, diff.H4} {
		if header != nil {
			return fmt.Errorf("replacement header differs from the requested H%d", i+1)
		}
	}
	if diff.HeaderProtectionKey != nil {
		return errors.New("replacement HeaderProtectionKey differs from the requested key")
	}
	if diff.RandomTrailers != nil {
		return errors.New("replacement RandomTrailers differs from the requested setting")
	}
	return nil
}
