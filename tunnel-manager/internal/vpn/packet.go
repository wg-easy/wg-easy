package vpn

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"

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

func (s AmneziaSettings) checkPackets(live *wgtypes.Device, syntax UserspacePacketSyntax, applying bool) error {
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
		spec := *field.want
		if len(spec) > math.MaxUint16-5 || strings.ContainsAny(spec, "\x00\r\n") {
			return fmt.Errorf("%s: %w", field.name, ErrPacketDescription)
		}
		if field.live == spec {
			continue
		}
		kernel := live.Type == wgtypes.LinuxKernel
		var valid bool
		switch {
		case kernel, live.AmneziaVersion >= wgtypes.AWG30, syntax == PacketSyntaxModern:
			valid = validPacket(spec, kernel)
		case syntax == PacketSyntaxUnknown && applying:
			// Restoring a saved signature on a fresh, unidentified daemon lets
			// the daemon confirm extensions it may have accepted previously.
			valid = validPacket(spec, false) || validLegacyPacket(spec, PacketSyntaxLegacy15) ||
				validLegacyPacket(spec, PacketSyntaxLegacy20)
		default:
			valid = validLegacyPacket(spec, syntax)
		}
		if !valid {
			return fmt.Errorf("%s: %w for this backend", field.name, ErrPacketDescription)
		}
	}
	return nil
}

func validPacket(spec string, kernel bool) bool {
	size := 0
	hasTag := false
	// Both parsers skip text outside tags, including in existing saved files.
	for {
		_, rest, found := strings.Cut(spec, "<")
		if !found {
			return hasTag
		}
		hasTag = true
		tag, after, closed := strings.Cut(rest, ">")
		if !closed {
			return false
		}
		spec = after
		name, arg, _ := strings.Cut(tag, " ")
		if !kernel {
			parts := strings.Fields(tag)
			if len(parts) == 0 {
				return false
			}
			name, arg = parts[0], ""
			if len(parts) > 1 {
				arg = parts[1]
			}
		}
		switch name {
		case "b":
			value, prefixed := strings.CutPrefix(arg, "0x")
			if kernel && !prefixed || value == "" {
				return false
			}
			data, err := hex.DecodeString(value)
			if err != nil {
				return false
			}
			size += len(data)
		case "t", "c":
			if kernel && tag != name || name == "c" && !kernel {
				return false
			}
			size += 4
		case "d", "ds":
			// Signatures encode an empty source payload, so both add zero bytes.
			if kernel {
				return false
			}
		case "r", "rc", "rd", "dz":
			if name == "dz" && kernel {
				return false
			}
			n, err := strconv.ParseUint(strings.TrimPrefix(arg, "+"), 10, 16)
			if err != nil {
				return false
			}
			size += int(n)
		default:
			return false
		}
		if size > math.MaxUint16 {
			return false
		}
	}
}

var legacyPacketTag = regexp.MustCompile(`^\s*([A-Za-z]+)(?:\s+([^>]+))?$`)

// The 1.5 and v0.2.15 parsers take the whole tag argument and allow each
// timestamp and counter only once. Unidentified daemons get signatures
// accepted by both these implementations and the modern parser on new saves.
func validLegacyPacket(spec string, syntax UserspacePacketSyntax) bool {
	_, rest, found := strings.Cut(spec, "<")
	if !found {
		return false
	}
	const maxRandomSize = 1000
	var timestamp, counter bool
	size := 0
	for part := range strings.SplitSeq(rest, "<") {
		tag, trailing, closed := strings.Cut(part, ">")
		if !closed || strings.Contains(trailing, ">") {
			return false
		}
		parts := legacyPacketTag.FindStringSubmatch(tag)
		if parts == nil {
			return false
		}
		name, arg := parts[1], strings.TrimSpace(parts[2])
		switch name {
		case "b":
			value, prefixed := strings.CutPrefix(arg, "0x")
			if !prefixed && syntax != PacketSyntaxUnknown {
				value, prefixed = strings.CutPrefix(arg, "0X")
			}
			if !prefixed || value == "" && syntax == PacketSyntaxUnknown {
				return false
			}
			if len(value)%2 != 0 && syntax != PacketSyntaxUnknown {
				value = "0" + value
			}
			data, err := hex.DecodeString(value)
			if err != nil {
				return false
			}
			size += len(data)
		case "t":
			if arg != "" || timestamp {
				return false
			}
			timestamp = true
			size += 8
		case "c":
			if syntax == PacketSyntaxUnknown || arg != "" || counter {
				return false
			}
			counter = true
			size += 8
		case "r", "rc", "rd", "wt":
			n, err := strconv.ParseUint(strings.TrimPrefix(arg, "+"), 10, 16)
			if err != nil {
				return false
			}
			if name == "wt" {
				if syntax != PacketSyntaxLegacy15 || n > 5000 {
					return false
				}
			} else {
				if n > maxRandomSize || (name != "r" && syntax != PacketSyntaxLegacy20) {
					return false
				}
				size += int(n)
			}
		default:
			return false
		}
		if size > math.MaxUint16 {
			return false
		}
	}
	return true
}
