//go:build simhost

package vpn

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func TestSimulatedAmneziaTransport(t *testing.T) {
	previous := simhost.Dir
	simhost.Dir = t.TempDir()
	t.Cleanup(func() { simhost.Dir = previous })
	control := Control{Name: "awg0", Kind: AmneziaWG, Index: 2, Group: 1}
	link := simhost.Link{Protocol: control.Kind, Index: control.Index, Group: control.Group, Device: wgtypes.Device{
		Name: control.Name, Type: wgtypes.LinuxKernel, IsAmnezia: true, AmneziaVersion: wgtypes.AWG31,
	}}
	if err := link.Create(); err != nil {
		t.Fatal(err)
	}
	open := func() *Device {
		t.Helper()
		d, err := control.Open(t.Context(), control.Name)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.Release)
		return d
	}
	save := func(want AmneziaSettings) {
		t.Helper()
		settings := DeviceSettings{PrivateKey: wgtypes.Key{1}.String(), ListenPort: 51820, Amnezia: &want}
		if restart, err := open().applySaved(t.Context(), settings, []Peer{}, nil); err != nil || restart {
			t.Fatalf("save: restart %v, err %v", restart, err)
		}
		fault := filepath.Join(simhost.Dir, "fault")
		if err := os.WriteFile(fault, []byte("before:configure"), 0600); err != nil {
			t.Fatal(err)
		}
		if restart, err := open().applySaved(t.Context(), settings, []Peer{}, nil); err != nil || restart {
			t.Fatalf("reapplying saved transport should be a no-op: restart %v, err %v", restart, err)
		}
		if err := os.Remove(fault); err != nil {
			t.Fatal(err)
		}
	}
	s := AmneziaSettings{
		I1: new("<b 0x01>"), I2: new("<b 0x02>"), I3: new("<b 0x03>"), I4: new("<b 0x04>"), I5: new("<b 0x05>"),
		PacketFormats: map[string][]string{
			"I1": {"kernel"}, "I2": {"kernel"}, "I3": {"kernel"}, "I4": {"kernel"}, "I5": {"kernel"},
		},
		ContentPaddingAddition: new("8-16"), RekeyAfterTime: new("110-120"), RekeyTimeout: new("4-6"),
		RejectAfterTime: new("170-180"), KeepaliveTimeout: new("10-12"), MaxHandshakeAttempts: new("18-20"),
		RandomTrailers: new(true), DisableCookies: new(true),
	}
	save(s)
	// A partial patch must leave the other fields intact.
	s.I3, s.RekeyTimeout, s.DisableCookies = new("<t>"), new("7"), new(false)
	save(s)
	save(AmneziaSettings{})
}
