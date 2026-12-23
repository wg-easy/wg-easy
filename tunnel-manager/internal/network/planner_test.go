package network

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Check the reconciliation wire schema, including the structs a save passes
// through as a group. Adding a field requires choosing how the planner handles
// it and exercising that behavior through reconciliation.
func TestClassifiedTunnelSettings(t *testing.T) {
	check := func(settings any, known string) {
		t.Helper()
		typ := reflect.TypeOf(settings)
		fields := strings.Fields(known)
		for i := range typ.NumField() {
			f := typ.Field(i)
			if f.Tag.Get("json") != "-" && !slices.Contains(fields, f.Name) {
				t.Errorf("classify %s.%s in the save planner", typ, f.Name)
			}
		}
	}

	check(ReconcileRequest{}, "Name Intent RevokedKeys Unchanged Resume")
	check(restartProposal{}, "coldProposal AddressChanges")
	check(AddressChange{}, "ID IPv4Address IPv6Address")
	check(coldProposal{}, "savedSettings activationSnapshot")
	check(activationSnapshot{}, "Fingerprint PublishedFingerprint")
	check(Settings{}, "Clients Network Device Firewall MTU RoutingTable Hooks DisableIPv6")
	check(savedSettings{}, "Settings Kind")
	check(NetworkSettings{}, "Uplink IPv4CIDR IPv6CIDR UIPort")
	check(hooks.Commands{}, "PreUp PostUp PreDown PostDown")
	check(vpn.DeviceSettings{}, "PrivateKey ListenPort Amnezia")
	check(vpn.AmneziaSettings{}, `
		PacketFormats Jc Jmin Jmax S1 S2 S3 S4 H1 H2 H3 H4 I1 I2 I3 I4 I5
		HeaderProtectionKey ContentPaddingAddition RekeyAfterTime RekeyTimeout
		RejectAfterTime KeepaliveTimeout MaxHandshakeAttempts RandomTrailers DisableCookies`)
	check(ClientSettings{}, "Client ServerAllowedIPs PreSharedKey ServerEndpoint GrantExpiresAt PreviousPublicKeys")
	check(firewall.Client{}, "PublicKey ID Name IPv4Address IPv6Address FirewallIPs AllowedIPs")
	check(firewall.Config{}, "Enabled DefaultAllowedIPs")
}
