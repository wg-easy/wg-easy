package vpn

import (
	"errors"
	"fmt"
	"slices"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

// ErrPacketDescription identifies an invalid saved AmneziaWG signature.
var ErrPacketDescription = errors.New("invalid AmneziaWG packet description")

// The application parses the signature. The manager selects the running
// driver so a userspace-only signature cannot reach a kernel replacement.
func (s AmneziaSettings) checkPackets(live *wgtypes.Device) error {
	format := "kernel"
	if live.Type == wgtypes.Userspace {
		format = "modern"
	}
	for _, field := range [...]struct {
		name string
		want *string
		live string
	}{
		{"I1", s.I1, live.I1}, {"I2", s.I2, live.I2}, {"I3", s.I3, live.I3},
		{"I4", s.I4, live.I4}, {"I5", s.I5, live.I5},
	} {
		if field.want == nil || *field.want == "" {
			continue
		}
		if live.AmneziaVersion < wgtypes.AWG20 {
			return fmt.Errorf("%s requires AmneziaWG 2.0 or newer: %w", field.name, ErrPacketDescription)
		}
		if field.live == *field.want {
			continue
		}
		if !slices.Contains(s.PacketFormats[field.name], format) {
			return fmt.Errorf("%s: %w for this backend", field.name, ErrPacketDescription)
		}
	}
	return nil
}
