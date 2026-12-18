package vpn

import (
	"errors"
	"fmt"
	"runtime/debug"
	"slices"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

// ErrPacketDescription identifies an invalid saved AmneziaWG signature.
var ErrPacketDescription = errors.New("invalid AmneziaWG packet description")

// UserspacePacketSyntax identifies the packet grammar of a supervised AmneziaWG daemon.
type UserspacePacketSyntax uint8

const (
	PacketSyntaxUnknown UserspacePacketSyntax = iota
	PacketSyntaxModern
	PacketSyntaxLegacy15
	PacketSyntaxLegacy20 // v0.2.15 added random characters and digits to the legacy parser.
)

// DetectPacketSyntax identifies a fresh AmneziaWG daemon by its default H1
// setting. Older releases omit H1 and can only be identified by their build.
func DetectPacketSyntax(reportsDefaultHeader bool, info *debug.BuildInfo) UserspacePacketSyntax {
	if reportsDefaultHeader {
		return PacketSyntaxModern
	}
	if info != nil && info.Main.Path == "github.com/amnezia-vpn/amneziawg-go" {
		switch info.Main.Version {
		case "v0.2.15":
			return PacketSyntaxLegacy20
		case "v0.2.13-beta-awg-1.5-fix6", "v0.2.14-beta-awg-1.5-1":
			return PacketSyntaxLegacy15
		}
	}
	return PacketSyntaxUnknown
}

// The two legacy 1.5 daemons share a packet grammar, but only v0.2.14 accepts ranges.
func SupportsHeaderRanges(syntax UserspacePacketSyntax, info *debug.BuildInfo) bool {
	return syntax == PacketSyntaxModern || syntax == PacketSyntaxLegacy20 ||
		(syntax == PacketSyntaxLegacy15 && info != nil && info.Main.Version == "v0.2.14-beta-awg-1.5-1")
}

func (syntax UserspacePacketSyntax) legacy() bool {
	return syntax == PacketSyntaxLegacy15 || syntax == PacketSyntaxLegacy20
}

func (s AmneziaSettings) checkPackets(live *wgtypes.Device, syntax UserspacePacketSyntax, applying bool) error {
	var emptySlot string
	for i, field := range [...]struct {
		name string
		want *string
		live string
	}{
		{"I1", s.I1, live.I1}, {"I2", s.I2, live.I2}, {"I3", s.I3, live.I3},
		{"I4", s.I4, live.I4}, {"I5", s.I5, live.I5},
	} {
		if field.want == nil || *field.want == "" {
			if emptySlot == "" {
				emptySlot = field.name
			}
			continue
		}
		if emptySlot != "" && live.Type == wgtypes.Userspace && syntax.legacy() {
			return fmt.Errorf("%s requires %s on this daemon: %w", field.name, emptySlot, ErrPacketDescription)
		}
		if live.AmneziaVersion < wgtypes.AWG20 {
			return fmt.Errorf("%s requires AmneziaWG 2.0 or newer: %w", field.name, ErrPacketDescription)
		}
		if field.live == *field.want || s.observedPackets[i] == *field.want {
			continue
		}
		// The application parses the signature. Here we only know which
		// driver is running and whether it already accepted this signature.
		formats := s.PacketFormats[field.name]
		has := func(format string) bool { return slices.Contains(formats, format) }
		var valid bool
		switch {
		case live.Type == wgtypes.LinuxKernel:
			valid = has("kernel")
		case live.AmneziaVersion >= wgtypes.AWG30 || syntax == PacketSyntaxModern:
			valid = has("modern")
		case syntax == PacketSyntaxLegacy15:
			valid = has("legacy15")
		case syntax == PacketSyntaxLegacy20:
			valid = has("legacy20")
		case applying:
			valid = has("modern") || has("legacy15") || has("legacy20")
		default:
			valid = has("modern") && has("legacy15") && has("legacy20")
		}
		if !valid {
			return fmt.Errorf("%s: %w for this backend", field.name, ErrPacketDescription)
		}
	}
	return nil
}
