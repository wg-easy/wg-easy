package vpn

import (
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

// AmneziaSettings uses the field names and range notation of an AWG configuration.
// A nil field leaves the kernel default in place on a newly started device.
type AmneziaSettings struct {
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

var ErrAmneziaSettings = errors.New("invalid AmneziaWG settings")
var errPlainWireGuard = errors.New("AmneziaWG settings require an amneziawg interface")

// CheckSavedAmnezia validates the same complete snapshot as ApplySaved before
// a database commit or teardown. An unidentified daemon can retain signatures
// that it already reports in its running configuration.
func (d *Device) CheckSavedAmnezia(s AmneziaSettings) error {
	if err := s.checkPackets(d.Device, d.control.PacketSyntax, false); err != nil {
		return err
	}
	_, err := d.savedAmneziaChanges(s, nil)
	return err
}

func (d *Device) savedAmneziaChanges(s AmneziaSettings, cfg *wgtypes.Config) (bool, error) {
	restart, err := s.savedChanges(cfg, d.Device, d.control.PacketSyntax)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrAmneziaSettings, err)
	}
	if d.Type == wgtypes.Userspace && d.AmneziaVersion == wgtypes.AWG20 &&
		(s.HeaderProtectionKey != nil || s.ContentPaddingAddition != nil || s.RekeyAfterTime != nil ||
			s.RekeyTimeout != nil || s.RejectAfterTime != nil || s.KeepaliveTimeout != nil || s.MaxHandshakeAttempts != nil) {
		// A 3.0 daemon omits its timing fields only at their zero defaults.
		// Reassert that default to identify it without applying the proposal.
		err = d.configure(wgtypes.Config{RekeyTimeout: &wgtypes.UintRange{}})
		if errors.Is(err, errUserspaceRejected) {
			return false, fmt.Errorf("%w: header protection, content padding and timing settings require AmneziaWG 3.0 or newer", ErrAmneziaSettings)
		}
	}
	return restart, err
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
// CheckSavedAmnezia passes a nil cfg after checking packets with the save grammar.
func (s AmneziaSettings) savedChanges(cfg *wgtypes.Config, live *wgtypes.Device, syntax UserspacePacketSyntax) (bool, error) {
	if !live.IsAmnezia {
		return false, errPlainWireGuard
	}
	version := live.AmneziaVersion
	if version < wgtypes.AWG15 {
		return false, errors.New("unsupported AmneziaWG netlink version")
	}
	if version < wgtypes.AWG20 && (s.S3 != nil || s.S4 != nil) {
		return false, errors.New("S3 and S4 require AmneziaWG 2.0 or newer")
	}
	if version < wgtypes.AWG31 && (s.RandomTrailers != nil || s.DisableCookies != nil) {
		return false, errors.New("RandomTrailers and DisableCookies require AmneziaWG 3.1 or newer")
	}
	if err := s.checkSavedHeaders(); err != nil {
		return false, err
	}
	restart := s.fillDefaults(live)
	if cfg != nil {
		if err := s.checkPackets(live, syntax, !restart); err != nil {
			return false, err
		}
	}
	if cfg == nil || restart {
		cfg = &wgtypes.Config{} // Validate the settings without patching the serving device.
	}
	cfg.I1, cfg.I2, cfg.I3 = changed(s.I1, live.I1), changed(s.I2, live.I2), changed(s.I3, live.I3)
	cfg.I4, cfg.I5 = changed(s.I4, live.I4), changed(s.I5, live.I5)
	if err := s.packetChanges(cfg, live); err != nil {
		return false, err
	}

	if s.HeaderProtectionKey != nil {
		// A fresh 3.0 daemon looks like 2.0 until its first 3.0 setting.
		// UAPI rejects unknown fields itself. Netlink needs a version check.
		if version < wgtypes.AWG30 && live.Type != wgtypes.Userspace {
			return false, errors.New("HeaderProtectionKey requires AmneziaWG 3.0 or newer")
		}
		key, err := wgtypes.ParseKey(*s.HeaderProtectionKey)
		if err != nil {
			return false, errors.New("invalid AmneziaWG header protection key")
		}
		if key == (wgtypes.Key{}) {
			return false, errors.New("saved AmneziaWG header protection key must be nonzero")
		}
		if min(effective(s.S1, 0), effective(s.S2, 0), effective(s.S3, 0), effective(s.S4, 0)) < 12 {
			return false, errors.New("header protection requires S1 through S4 to be at least 12")
		}
		if live.HeaderProtectionKey == nil || *live.HeaderProtectionKey != key {
			cfg.HeaderProtectionKey = (*[32]byte)(&key)
		}
	} else if live.Type == wgtypes.Userspace && live.HeaderProtectionKey != nil && *live.HeaderProtectionKey != ([32]byte{}) {
		cfg.HeaderProtectionKey = new([32]byte)
	}
	cfg.RandomTrailers = changed(s.RandomTrailers, live.RandomTrailers)
	cfg.DisableCookies = changed(s.DisableCookies, live.DisableCookies)
	return restart, s.timingChanges(cfg, live)
}

// fillDefaults supplies omitted settings for this backend and reports whether
// restoring any of them requires a fresh interface.
func (s *AmneziaSettings) fillDefaults(live *wgtypes.Device) (restart bool) {
	olderDaemon := live.Type == wgtypes.Userspace && live.AmneziaVersion == wgtypes.AWG20
	// Older UAPI implementations reject zero junk sizes or silently keep a
	// custom packet on an empty value. Some replace the entire padding/header
	// group. A fresh link is the common reset supported by these daemons.
	type number struct {
		want **int
		live int
	}
	numbers := []number{{&s.Jc, live.Jc}, {&s.Jmin, live.Jmin}, {&s.Jmax, live.Jmax}, {&s.S1, live.S1}, {&s.S2, live.S2}}
	if live.AmneziaVersion >= wgtypes.AWG20 {
		numbers = append(numbers, number{&s.S3, live.S3}, number{&s.S4, live.S4})
		packets := [...]string{live.I1, live.I2, live.I3, live.I4, live.I5}
		for i, p := range []**string{&s.I1, &s.I2, &s.I3, &s.I4, &s.I5} {
			if *p == nil {
				*p = new("")
			}
			if olderDaemon && **p == "" && packets[i] != "" {
				restart = true
			}
		}
	}
	for _, field := range numbers {
		if *field.want == nil {
			*field.want = new(0)
		}
		if olderDaemon && **field.want == 0 && field.live != 0 {
			restart = true
		}
	}
	headers := [...]wgtypes.UintRange{live.H1, live.H2, live.H3, live.H4}
	for i, p := range []**string{&s.H1, &s.H2, &s.H3, &s.H4} {
		defaultHeader := strconv.Itoa(i + 1)
		if *p == nil {
			if olderDaemon && headers[i].IsZero() {
				continue // Older daemons omit headers that use the default.
			}
			*p = &defaultHeader
		}
		// The v1 kernel accepts only custom header numbers above four.
		// An explicit default has the same meaning as an omitted header.
		if (live.AmneziaVersion == wgtypes.AWG15 || olderDaemon) && !headers[i].IsZero() {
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
		if live.AmneziaVersion < wgtypes.AWG30 && live.Type != wgtypes.Userspace {
			return fmt.Errorf("%s requires AmneziaWG 3.0 or newer", field.name)
		}
		r, err := wgtypes.ParseUintRange(*field.want)
		if err != nil || r.Hi > math.MaxUint16 {
			return fmt.Errorf("invalid %s range", field.name)
		}
		if live.AmneziaVersion < wgtypes.AWG30 || effective(field.live, wgtypes.UintRange{}) != r {
			*field.dst = &r
		}
	}
	return nil
}

// headerRanges applies the supplied fields over the backend's active headers.
func (s AmneziaSettings) headerRanges(ranges [4]wgtypes.UintRange) ([4]wgtypes.UintRange, error) {
	headers := [...]*string{s.H1, s.H2, s.H3, s.H4}
	for i, want := range headers {
		if want == nil {
			continue
		}
		r, err := wgtypes.ParseUintRange(*want)
		if err != nil {
			return ranges, fmt.Errorf("invalid H%d range", i+1)
		}
		ranges[i] = r
	}
	for i, r := range ranges {
		for j := i + 1; j < len(ranges); j++ {
			other := ranges[j]
			if (headers[i] != nil || headers[j] != nil) && r.Lo <= other.Hi && other.Lo <= r.Hi {
				return ranges, fmt.Errorf("header ranges H%d and H%d overlap", i+1, j+1)
			}
		}
	}
	return ranges, nil
}

// Check the headers a fresh device would use on restart.
func (s AmneziaSettings) checkSavedHeaders() error {
	var defaults [4]wgtypes.UintRange
	for i := range defaults {
		v := uint32(i + 1)
		defaults[i] = wgtypes.UintRange{Lo: v, Hi: v}
	}
	_, err := s.headerRanges(defaults)
	return err
}

func (s *AmneziaSettings) packetChanges(cfg *wgtypes.Config, live *wgtypes.Device) error {
	count, minSize, maxSize := *s.Jc, *s.Jmin, *s.Jmax
	legacy := live.AmneziaVersion == wgtypes.AWG15
	if minSize > maxSize {
		return errors.New("invalid junk packet sizes: Jmin exceeds Jmax")
	}
	// Version 1 widens an equal pair of bounds by one when junk is enabled.
	jmax := s.Jmax
	if legacy && count > 0 && minSize == maxSize {
		maxSize++
		jmax = &maxSize
	}
	numbers := []struct {
		name      string
		want      *int
		live, max int
		dst       **int
	}{
		{"Jc", s.Jc, live.Jc, 128, &cfg.Jc},
		{"Jmin", s.Jmin, live.Jmin, 1279, &cfg.Jmin},
		{"Jmax", jmax, live.Jmax, 1280, &cfg.Jmax},
		{"S1", s.S1, live.S1, 1132, &cfg.S1},
		{"S2", s.S2, live.S2, 1132, &cfg.S2},
		{"S3", s.S3, live.S3, 1132, &cfg.S3},
		{"S4", s.S4, live.S4, 1132, &cfg.S4},
	}
	packetChanged := cfg.I1 != nil || cfg.I2 != nil || cfg.I3 != nil || cfg.I4 != nil || cfg.I5 != nil
	for _, field := range numbers {
		if field.want != nil && (*field.want < 0 || *field.want > field.max) {
			return fmt.Errorf("%s must be between 0 and %d", field.name, field.max)
		}
		*field.dst = changed(field.want, field.live)
		packetChanged = packetChanged || *field.dst != nil
	}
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
	ranges, err := s.headerRanges([4]wgtypes.UintRange{live.H1, live.H2, live.H3, live.H4})
	if err != nil {
		return err
	}
	for i, header := range headers {
		if header.want == nil {
			continue
		}
		r := ranges[i]
		if live.AmneziaVersion < wgtypes.AWG20 && r.Lo != r.Hi {
			return fmt.Errorf("header H%d ranges require AmneziaWG 2.0 or newer", i+1)
		}
		if legacy && live.Type == wgtypes.LinuxKernel && r.Lo <= 4 && r.Lo != uint32(i+1) {
			return fmt.Errorf("header H%d must be its default %d or greater than 4 on AmneziaWG v1", i+1, i+1)
		}
		if r != header.live {
			packetChanged = true
			*header.dst = header.want
		}
	}
	// Netlink version 1 replaces the entire junk/padding configuration when
	// any one of these attributes is sent. Keep the other active values.
	if legacy && packetChanged {
		cfg.Jc, cfg.Jmin, cfg.Jmax = &count, &minSize, &maxSize
		cfg.S1, cfg.S2 = s.S1, s.S2
		for _, header := range headers {
			*header.dst = header.want
		}
	}
	if live.Type == wgtypes.Userspace && live.AmneziaVersion == wgtypes.AWG20 && packetChanged {
		// Some 2.0 daemons replace the entire packet configuration on each
		// edit. Preserve its active values. Later binaries reject explicit
		// zero junk counts/sizes even though zero is their initial state.
		for _, field := range numbers {
			if *field.want != 0 {
				*field.dst = field.want
			}
		}
		for i, header := range headers {
			if !ranges[i].IsZero() {
				*header.dst = new(ranges[i].String())
			}
		}
		values := [...]string{live.I1, live.I2, live.I3, live.I4, live.I5}
		for i, dst := range []**string{&cfg.I1, &cfg.I2, &cfg.I3, &cfg.I4, &cfg.I5} {
			if *dst == nil && values[i] != "" {
				*dst = &values[i]
			}
		}
	}
	return nil
}
