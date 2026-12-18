package vpn

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

// AmneziaSettings uses the field names and range notation of an AWG configuration.
// A nil field leaves the kernel default in place on a newly started device.
type AmneziaSettings struct {
	observedPackets        [5]string           `json:"-"`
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

var ErrAmneziaSettings = errors.New("invalid AmneziaWG settings")
var errLegacyPacketLayout = errors.New("unsupported legacy AmneziaWG packet layout")
var errPlainWireGuard = errors.New("AmneziaWG settings require an amneziawg interface")

// CheckSavedAmnezia checks the running driver’s capabilities before
// a database commit or teardown. An unidentified daemon can retain signatures
// that it already reports in its running configuration.
func (d *Device) CheckSavedAmnezia(s AmneziaSettings) error {
	if err := s.checkPackets(d.Device, d.control.PacketSyntax, false); err != nil {
		return err
	}
	_, err := d.savedAmneziaChanges(s, nil)
	return err
}

// ProbeAmnezia applies the proposed transport to a disposable, unconfigured
// userspace device. A custom build can accept a grammar its metadata omits.
func (d *Device) ProbeAmnezia(s AmneziaSettings) error {
	// A disposable control can test the actual write. Never promote
	// this assumption to the serving control.
	probe := *d
	probe.control.HeaderRanges = true
	var cfg wgtypes.Config
	restart, err := probe.savedAmneziaChanges(s, &cfg)
	if err != nil {
		return err
	}
	if restart {
		return fmt.Errorf("%w: replacement daemon cannot apply settings to a fresh interface", ErrAmneziaSettings)
	}
	return d.configure(cfg)
}

func (d *Device) savedAmneziaChanges(s AmneziaSettings, cfg *wgtypes.Config) (bool, error) {
	// A range in the live dump also confirms support on a custom daemon.
	if d.Type == wgtypes.Userspace && !d.control.HeaderRanges && d.AmneziaVersion < wgtypes.AWG30 &&
		d.H1.Lo == d.H1.Hi && d.H2.Lo == d.H2.Hi && d.H3.Lo == d.H3.Hi && d.H4.Lo == d.H4.Hi {
		for i, header := range [...]*string{s.H1, s.H2, s.H3, s.H4} {
			if header != nil {
				r, err := wgtypes.ParseUintRange(*header)
				if err == nil && r.Lo != r.Hi {
					return false, fmt.Errorf("%w: H%d requires a single integer on this daemon", ErrAmneziaSettings, i+1)
				}
			}
		}
	}
	syntax := d.control.PacketSyntax
	live := d.Device
	// A 3.0 daemon at its timing defaults reports 2.0. Probe only when
	// choosing the wrong behavior could reject a save or mutate a legacy device.
	needs30 := s.HeaderProtectionKey != nil || s.ContentPaddingAddition != nil || s.RekeyAfterTime != nil ||
		s.RekeyTimeout != nil || s.RejectAfterTime != nil || s.KeepaliveTimeout != nil || s.MaxHandshakeAttempts != nil
	var initial wgtypes.Config
	if cfg != nil {
		initial = *cfg
	}
	restart, err := s.savedChanges(cfg, live, syntax)
	equalJunk := effective(s.Jc, 0) > 0 && effective(s.Jmin, 0) == effective(s.Jmax, 0)
	probe := needs30 || restart && !syntax.legacy() || syntax == PacketSyntaxUnknown && (equalJunk || errors.Is(err, errLegacyPacketLayout))
	if live.Type == wgtypes.Userspace && live.AmneziaVersion == wgtypes.AWG20 && probe && (err == nil || errors.Is(err, errLegacyPacketLayout)) {
		probeErr := d.configure(wgtypes.Config{RekeyTimeout: &wgtypes.UintRange{}})
		switch {
		case probeErr == nil:
			confirmed := *live
			confirmed.AmneziaVersion = wgtypes.AWG30
			if cfg != nil {
				*cfg = initial
			}
			restart, err = s.savedChanges(cfg, &confirmed, syntax)
		case !errors.Is(probeErr, errUserspaceRejected):
			return false, probeErr
		case needs30:
			return false, fmt.Errorf("%w: header protection, content padding and timing settings require AmneziaWG 3.0 or newer", ErrAmneziaSettings)
		}
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrAmneziaSettings, err)
	}
	return restart, nil
}

// Settings captures the serving interface for a down hook after a partial write.
func (d *Device) Settings() DeviceSettings {
	settings := DeviceSettings{PrivateKey: d.PrivateKey.String(), ListenPort: uint16(d.ListenPort)}
	if d.IsAmnezia {
		settings.Amnezia = new(d.TransportSettings())
	}
	return settings
}

// TransportSettings snapshots the live transport independently of keys and peers.
func (d *Device) TransportSettings() AmneziaSettings {
	s := AmneziaSettings{S1: new(d.S1), S2: new(d.S2), S3: new(d.S3), S4: new(d.S4)}
	if d.HeaderProtectionKey != nil && *d.HeaderProtectionKey != ([32]byte{}) {
		s.HeaderProtectionKey = new(wgtypes.Key(*d.HeaderProtectionKey).String())
	}
	s.Jc, s.Jmin, s.Jmax = new(d.Jc), new(d.Jmin), new(d.Jmax)
	s.I1, s.I2, s.I3, s.I4, s.I5 = new(d.I1), new(d.I2), new(d.I3), new(d.I4), new(d.I5)
	// A hook can install signatures that differ from the saved snapshot.
	// The device itself is evidence for rollback on this same backend.
	s.observedPackets = [5]string{d.I1, d.I2, d.I3, d.I4, d.I5}
	headers := [...]**string{&s.H1, &s.H2, &s.H3, &s.H4}
	for i, r := range [...]wgtypes.UintRange{d.H1, d.H2, d.H3, d.H4} {
		// Modern daemons report their defaults and omit an explicit zero.
		// Older daemons omit a header that still uses its default.
		if d.Type == wgtypes.Userspace && d.control.PacketSyntax != PacketSyntaxModern && !d.userspaceHeaders[i] {
			continue
		}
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

// WithPadding keeps the recorded transport and driver rollback in sync.
func (s AmneziaSettings) WithPadding(previous AmneziaSettings) AmneziaSettings {
	s.S1, s.S2, s.S3, s.S4 = previous.S1, previous.S2, previous.S3, previous.S4
	s.HeaderProtectionKey = previous.HeaderProtectionKey
	return s
}

func (d *Device) transportChanges(settings AmneziaSettings) (*wgtypes.Config, error) {
	var cfg wgtypes.Config
	restart, err := d.savedAmneziaChanges(settings, &cfg)
	if err != nil {
		return nil, err
	}
	if restart {
		return nil, errors.New("restoring transport padding requires a fresh device")
	}
	if reflect.ValueOf(cfg).IsZero() {
		return nil, nil
	}
	return &cfg, nil
}

// RestoreTransport leaves completed peer changes in place. The rollback
// acknowledgement can be lost too, so verify every effective transport field.
func (d *Device) RestoreTransport(ctx context.Context, settings AmneziaSettings) error {
	cfg, err := d.transportChanges(settings)
	if err != nil || cfg == nil {
		return err
	}
	writeErr := d.configure(*cfg)
	live, err := d.control.Open(ctx, d.Name)
	if err != nil {
		return errors.Join(writeErr, err)
	}
	defer live.Release()
	remaining, err := live.transportChanges(settings)
	if err != nil {
		return errors.Join(writeErr, err)
	}
	if remaining != nil {
		return errors.Join(writeErr, errors.New("restored transport differs from the serving settings"))
	}
	return nil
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
	if version < wgtypes.AWG20 {
		if effective(s.S3, 0) != 0 || effective(s.S4, 0) != 0 {
			return false, errors.New("S3 and S4 require AmneziaWG 2.0 or newer")
		}
		// Older exports omitted these fields when their saved value was zero.
		s.S3, s.S4 = nil, nil
	}
	if version < wgtypes.AWG31 && (s.RandomTrailers != nil || s.DisableCookies != nil) {
		return false, errors.New("RandomTrailers and DisableCookies require AmneziaWG 3.1 or newer")
	}
	// The v1 kernel and legacy daemons widen equal junk-size bounds when
	// junk is enabled. Compare their effective maximum before testing for resets.
	if version == wgtypes.AWG15 || (live.Type == wgtypes.Userspace && version == wgtypes.AWG20 && syntax != PacketSyntaxModern) {
		minSize := effective(s.Jmin, 0)
		if effective(s.Jc, 0) > 0 && minSize == effective(s.Jmax, 0) {
			s.Jmax = new(minSize + 1)
		}
	}
	if live.Type == wgtypes.Userspace && version == wgtypes.AWG20 && syntax == PacketSyntaxUnknown {
		empty := false
		for _, slot := range [...]*string{s.I1, s.I2, s.I3, s.I4, s.I5} {
			if effective(slot, "") == "" {
				empty = true
			} else if empty {
				return false, fmt.Errorf("%w: packet slots must be consecutive: %w", ErrPacketDescription, errLegacyPacketLayout)
			}
		}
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
	if err := s.packetChanges(cfg, live, syntax); err != nil {
		return false, err
	}

	if s.HeaderProtectionKey != nil {
		// A fresh 3.0 daemon looks like 2.0 until its first 3.0 setting.
		// UAPI rejects unknown fields itself. Netlink needs a version check.
		if version < wgtypes.AWG30 && live.Type != wgtypes.Userspace {
			return false, errors.New("HeaderProtectionKey requires AmneziaWG 3.0 or newer")
		}
		key, err := wgtypes.ParseKey(*s.HeaderProtectionKey)
		if err != nil || key == (wgtypes.Key{}) {
			return false, errors.New("invalid AmneziaWG header protection key")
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
	return ranges, nil
}

func (s *AmneziaSettings) packetChanges(cfg *wgtypes.Config, live *wgtypes.Device, syntax UserspacePacketSyntax) error {
	legacy := live.AmneziaVersion == wgtypes.AWG15
	numbers := []struct {
		want *int
		live int
		dst  **int
	}{
		{s.Jc, live.Jc, &cfg.Jc},
		{s.Jmin, live.Jmin, &cfg.Jmin},
		{s.Jmax, live.Jmax, &cfg.Jmax},
		{s.S1, live.S1, &cfg.S1},
		{s.S2, live.S2, &cfg.S2},
		{s.S3, live.S3, &cfg.S3},
		{s.S4, live.S4, &cfg.S4},
	}
	packetChanged := cfg.I1 != nil || cfg.I2 != nil || cfg.I3 != nil || cfg.I4 != nil || cfg.I5 != nil
	for _, field := range numbers {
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
	if live.Type == wgtypes.Userspace && live.AmneziaVersion == wgtypes.AWG20 && syntax != PacketSyntaxModern {
		// The legacy daemon indexes initiation, response, cookie and empty
		// transport packets by padded length, and mutates padding before validation.
		sizes := [...]int{148 + *s.S1, 92 + *s.S2, 64 + effective(s.S3, 0), 32 + effective(s.S4, 0)}
		for i, size := range sizes {
			if slices.Contains(sizes[:i], size) {
				return fmt.Errorf("AmneziaWG packet lengths must differ on this daemon: two packets are %d bytes: %w", size, errLegacyPacketLayout)
			}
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
		cfg.Jc, cfg.Jmin, cfg.Jmax = s.Jc, s.Jmin, s.Jmax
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
