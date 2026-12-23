package network

import (
	"fmt"
	"strings"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// writeAmneziaConfig emits the saved AWG fields in wg-easy's server file order.
// Numeric zero is omitted. String ranges, including "0", are explicit.
func writeAmneziaConfig(b *strings.Builder, s *vpn.AmneziaSettings) {
	for _, field := range []struct {
		key   string
		value *int
	}{
		{"Jc", s.Jc}, {"Jmin", s.Jmin}, {"Jmax", s.Jmax},
		{"S1", s.S1}, {"S2", s.S2}, {"S3", s.S3}, {"S4", s.S4},
	} {
		if field.value != nil && *field.value != 0 {
			fmt.Fprintf(b, "%s = %d\n", field.key, *field.value)
		}
	}
	for _, field := range []struct {
		key   string
		value *string
	}{
		{"H1", s.H1}, {"H2", s.H2}, {"H3", s.H3}, {"H4", s.H4},
		{"I1", s.I1}, {"I2", s.I2}, {"I3", s.I3}, {"I4", s.I4}, {"I5", s.I5},
		{"HeaderProtectionKey", s.HeaderProtectionKey}, {"ContentPaddingAddition", s.ContentPaddingAddition},
		{"RekeyAfterTime", s.RekeyAfterTime}, {"RekeyTimeout", s.RekeyTimeout},
		{"RejectAfterTime", s.RejectAfterTime}, {"KeepaliveTimeout", s.KeepaliveTimeout},
		{"MaxHandshakeAttempts", s.MaxHandshakeAttempts},
	} {
		if field.value != nil && *field.value != "" {
			writeConfigLine(b, field.key, *field.value)
		}
	}
	for _, field := range []struct {
		key   string
		value *bool
	}{{"RandomTrailers", s.RandomTrailers}, {"DisableCookies", s.DisableCookies}} {
		if field.value != nil {
			value := "off"
			if *field.value {
				value = "on"
			}
			fmt.Fprintf(b, "%s = %s\n", field.key, value)
		}
	}
}
