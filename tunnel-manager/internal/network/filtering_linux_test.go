//go:build !simhost

package network_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// Removing a narrower site lets the other key authenticate its sources.
// Neither family can use the departed peer's policy during that handoff.
func TestExpiredPeerSiteHandoff(t *testing.T) {
	for _, kind := range []string{vpn.WireGuard, vpn.AmneziaWG} {
		t.Run(kind, func(t *testing.T) {
			enterNetworkNamespace(t)
			m := testManager(t, t.TempDir())
			name := "wg" + rand.Text()[:10]
			s := testStartup(t)
			s.Firewall.Enabled = new(true)
			s.Clients = testClients(testKey(t), "192.0.2.0/24", "2001:db8::/64")
			second := testClients(testKey(t), "192.0.2.1/32", "2001:db8::1/128")[0]
			second.ID, second.IPv4Address, second.IPv6Address = 2, "10.8.0.3", "fd08::3"
			second.FirewallIPs = []string{"0.0.0.0/0", "::/0"}
			s.Clients = append(s.Clients, second)
			network.StartPublishedForTest(t, m, name, kind, s)
			s.Clients[1].GrantExpiresAt = time.Now().UnixMilli()
			if err := m.ReconcileAccess(name, s, nil); !errors.Is(err, network.ErrStaleSnapshot) {
				t.Fatalf("expected expired access snapshot: %v", err)
			}
			peers, err := m.PeerStats(t.Context(), name)
			if err != nil || len(peers) != 1 || peers[0].PublicKey.String() != s.Clients[0].PublicKey || m.Ready(t.Context(), name) {
				t.Fatalf("expected only the guarded broader peer: %v", err)
			}
			guard := "wg-easy rebuild " + name
			for _, tool := range []string{"iptables", "ip6tables"} {
				runCommand(t, tool, "-C", "FORWARD", "-i", name, "-m", "comment", "--comment", guard, "-j", "DROP")
			}
			s.Clients = s.Clients[:1]
			if err := m.ApplySettings(name, s); err != nil || !m.Ready(t.Context(), name) {
				t.Fatalf("fresh policy did not reopen traffic: %v", err)
			}
			for _, tool := range []string{"iptables", "ip6tables"} {
				if strings.Contains(runCommand(t, tool, "-S"), guard) {
					t.Fatalf("%s still guarded after fresh policy", tool)
				}
			}
		})
	}
}

func TestRevocationChecksEarlierKeyBytes(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-key-history"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, vpn.WireGuard, s); err != nil {
		t.Fatal(err)
	}
	// A partial rotation and an ambiguous reassignment left the earlier
	// identity on the device. Its saved spelling has nonzero padding bits.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	old := s.Clients[0].PublicKey
	last := strings.IndexByte(alphabet, old[len(old)-2])
	legacy := old[:len(old)-2] + string(alphabet[last+1]) + "="
	keys := []string{testKey(t).PublicKey().String(), legacy}
	s.Clients[0].ID = 2
	if err := m.ReconcileAccess(name, s, nil, keys...); !errors.Is(err, network.ErrAccessPending) {
		t.Fatalf("ambiguous key reuse: %v", err)
	}
	if o := m.Outcome(name); o.AccessConfirmed || o.Ready || !o.SyncPending || o.Next != network.Rebuild {
		t.Fatalf("active retired key: %+v", o)
	}
	if link, err := m.Status(name); err != nil || link == nil || link.Up {
		t.Fatalf("unverified generation was not suspended: %+v (%v)", link, err)
	}
	s.Clients[0].PublicKey = testKey(t).PublicKey().String()
	if err := m.RecoverServing(name, s, keys...); err != nil {
		t.Fatal(err)
	}
	if o := m.Outcome(name); !o.AccessConfirmed || !o.Ready || o.Generation != network.Restored {
		t.Fatalf("corrected retry: %+v", o)
	}
	if got := runCommand(t, "wg", "show", name, "peers"); got != s.Clients[0].PublicKey {
		t.Fatal("expected only the reassigned peer's corrected key")
	}
}

func TestRevocationNeedsFreshDeviceRead(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	name := "wgr" + rand.Text()[:10]
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	s.Clients = testClients(testKey(t))
	if _, err := m.StartTunnel(name, vpn.AmneziaWG, s); err != nil {
		t.Fatal(err)
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	if !control.Userspace {
		t.Skip("requires a userspace control socket")
	}
	if peers, err := m.PeerStats(t.Context(), name); err != nil || len(peers) != 1 {
		t.Fatal("expected a peer before revocation")
	}
	// The public interface still exists but the private control is unavailable.
	private := vpn.UserspaceSocketPath(control.Kind, control.Name)
	if err := os.Rename(private, private+".owned"); err != nil {
		t.Fatal(err)
	}
	keys := []string{s.Clients[0].PublicKey}
	s.Clients = []network.ClientSettings{}
	err = m.ApplySettings(name, s, keys...)
	if renameErr := os.Rename(private+".owned", private); renameErr != nil {
		t.Fatal(renameErr)
	}
	if !errors.Is(err, network.ErrAccessPending) {
		t.Fatalf("revocation with unavailable peer read: %v", err)
	}
	if o := m.Outcome(name); o.AccessConfirmed || o.Ready || !o.SyncPending || o.Generation != network.Unknown {
		t.Fatalf("unverified revocation: %+v", o)
	}
	if link, err := m.Status(name); err != nil || link == nil || link.Up {
		t.Fatalf("unverified generation was not suspended: %+v (%v)", link, err)
	}
	if err := m.RecoverServing(name, s, keys...); err != nil {
		t.Fatal(err)
	}
	if o := m.Outcome(name); !o.AccessConfirmed || !o.Ready || o.Generation != network.Restored {
		t.Fatalf("corrected retry: %+v", o)
	}
	if peers, err := m.PeerStats(t.Context(), name); err != nil || len(peers) != 0 {
		t.Fatal("retired key survived recovery")
	}
}

func TestPartialUnfilteredPeerWriteSuspendsUnreachableDevice(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	name := "wgp" + rand.Text()[:10]
	s := testStartup(t) // Table=off with no per-client firewall.
	s.MTU = 1400
	s.Clients = testClients(testKey(t), "192.0.2.0/24")
	if _, err := m.StartTunnel(name, vpn.AmneziaWG, s); err != nil {
		t.Fatal(err)
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	if !control.Userspace {
		t.Skip("requires a userspace control socket")
	}
	// Disconnect the control socket during endpoint resolution, after the
	// manager has read the live peers but before the daemon receives its write.
	socket := vpn.UserspaceSocketPath(control.Kind, control.Name)
	var disconnect sync.Once
	resolver := net.DefaultResolver
	defer func() { net.DefaultResolver = resolver }()
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		disconnect.Do(func() {
			if err := os.Remove(socket); err != nil {
				t.Error(err)
			}
		})
		return nil, errors.New("DNS unavailable")
	}}
	s.Clients[0].ServerEndpoint = new("unreachable.invalid.:51820")
	s.Clients[0].PreSharedKey = new(testKey(t).String())
	s.Clients[0].ServerAllowedIPs = []string{"192.0.2.0/25"}
	err = m.ApplySettings(name, s)
	if !errors.Is(err, vpn.ErrPartialPeerUpdate) || !errors.Is(err, network.ErrRebuildRequired) {
		t.Fatalf("partial peer write with inaccessible control socket: %v", err)
	}
	if link, err := m.Status(name); err != nil || (link != nil && link.Up) {
		t.Fatalf("old peer access remained live after a failed write: %+v (%v)", link, err)
	}
}

func TestFilteredRestartChecksRestoreTool(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-filter-check"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	s.Clients = testClients(testKey(t))
	link, err := m.StartTunnel(name, vpn.WireGuard, s)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the serving IPv6 filter readable while its restore binary is missing.
	dir := t.TempDir()
	for _, tool := range []string{"iptables", "iptables-restore", "ip6tables"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, firewall.ErrMissingTool) {
		t.Fatalf("preparing restart without ip6tables-restore: %v", err)
	}
	if serving, err := m.Status(name); err != nil || serving == nil || serving.Index != link.Index || !m.Ready(t.Context(), name) {
		t.Fatalf("restart preparation disrupted the serving interface: %+v (%v)", serving, err)
	}
	if peers, err := m.PeerStats(t.Context(), name); err != nil || len(peers) != 1 || peers[0].PublicKey.String() != s.Clients[0].PublicKey {
		t.Fatalf("restart preparation disrupted the serving peer: %+v (%v)", peers, err)
	}
}

func TestFilterPolicyAfterPreparation(t *testing.T) {
	for _, fault := range []string{"outbound guard", "client jump"} {
		t.Run(fault, func(t *testing.T) {
			testFilterPolicyAfterPreparation(t, fault)
		})
	}
}

func testFilterPolicyAfterPreparation(t *testing.T, fault string) {
	enterNetworkNamespace(t)
	const name = "wg-filter-late"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	s.Clients = testClients(testKey(t))
	dir := t.TempDir()
	log := filepath.Join(dir, "hook")
	command := "echo ran >> " + hookPath(t, "HOOK_LOG", log)
	if fault == "outbound guard" {
		s.Hooks.PreUp = command
	} else {
		s.Hooks.PostUp = command
	}
	runCommand(t, "ip6tables", "-A", "FORWARD", "-i", "other0", "-j", "RETURN")
	ticket, err := m.PrepareStart(name, vpn.WireGuard, false, false, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	// A host policy reload removes one IPv6 rule after the transaction.
	// A successful command cannot authorize the next hook.
	tool, err := exec.LookPath("ip6tables-restore")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_RESTORE", tool)
	t.Setenv("REMOVE_RULE", fault)
	const script = `#!/bin/sh
set -e
rules=$(cat)
echo "$rules" | "$REAL_RESTORE" "$@"
for arg do
    if [ "$arg" = --test ]; then exit 0; fi
done
case "$REMOVE_RULE:$rules" in
    "outbound guard:"*"-I OUTPUT -o wg-filter-late"*)
        ip6tables -D OUTPUT -o wg-filter-late -m comment --comment "wg-easy rebuild wg-filter-late" -j DROP ;;
    "client jump:"*"-I FORWARD -i wg-filter-late -j WG_CLIENTS_wg-filter-late"*)
        ip6tables -D FORWARD -i wg-filter-late -j WG_CLIENTS_wg-filter-late ;;
    *) exit 0 ;;
esac
: > "$0.removed"
`
	if err := os.WriteFile(filepath.Join(dir, "ip6tables-restore"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", dir+":"+path)
	if _, err := m.Activate(name, vpn.WireGuard, ticket); err == nil || !strings.Contains(err.Error(), "ip6tables") {
		t.Fatalf("activation with missing IPv6 policy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ip6tables-restore.removed")); err != nil {
		t.Fatal("failed to remove the committed IPv6 rule:", err)
	}
	if _, err := os.Stat(log); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("hook ran with incomplete policy")
	}
	if link, err := m.Status(name); err != nil || link != nil || m.Ready(t.Context(), name) {
		t.Fatalf("failed activation left a serving link: %+v (%v)", link, err)
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		if got := runCommand(t, tool, "-S"); strings.Contains(got, "WG_OWNER_") || strings.Contains(got, name) {
			t.Fatalf("partial %s policy survived: %s", tool, got)
		}
	}
	runCommand(t, "ip6tables", "-C", "FORWARD", "-i", "other0", "-j", "RETURN")
	t.Setenv("PATH", path)
	if err := replace(m, name, vpn.WireGuard, s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "cat", log); got != "ran" {
		t.Fatal("hook effects:", got)
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		for _, parent := range []string{"INPUT", "FORWARD"} {
			runCommand(t, tool, "-C", parent, "-i", name, "-j", "WG_CLIENTS_"+name)
		}
	}
}

func TestFilterReferencesAfterPreDown(t *testing.T) {
	for _, action := range []string{"add", "remove"} {
		t.Run(action, func(t *testing.T) {
			enterNetworkNamespace(t)
			m := testManager(t, t.TempDir())
			const name = "wg-filter-ref"
			const chain = "WG_CLIENTS_" + name
			runCommand(t, "iptables", "-N", "host_filter")
			s := testStartup(t)
			s.DisableIPv6 = true
			s.Firewall.Enabled = new(true)
			s.Clients = testClients(testKey(t))
			if action == "add" {
				s.Hooks.PreDown = "iptables -A host_filter -j " + chain
			} else {
				s.Hooks.PreDown = "iptables -D host_filter -j " + chain
			}
			original, err := m.StartTunnel(name, vpn.WireGuard, s)
			if err != nil {
				t.Fatal(err)
			}
			if action == "remove" {
				runCommand(t, "iptables", "-A", "host_filter", "-j", chain)
			}
			s.Hooks.PreDown = ""
			if _, err := m.PrepareRestart(name, nil, s); err != nil {
				t.Fatal(err)
			}
			err = m.Recover(name, true)
			if action == "add" {
				if !errors.Is(err, network.ErrRestartRejected) {
					t.Fatalf("recovery with referenced filter: %v", err)
				}
				if link, err := m.Status(name); err != nil || link == nil || link.Index != original.Index {
					t.Fatalf("serving generation after rejection: %+v (%v)", link, err)
				}
				runCommand(t, "iptables", "-D", "host_filter", "-j", chain)
				if _, err := m.PrepareRestart(name, nil, s); err != nil {
					t.Fatal(err)
				}
				err = m.Recover(name, true)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.StartTunnel(name, vpn.WireGuard, s); err != nil {
				t.Fatal(err)
			}
			if peers := runCommand(t, "wg", "show", name, "peers"); peers != s.Clients[0].PublicKey {
				t.Fatalf("replacement peers: %s", peers)
			}
		})
	}
}

func TestPreflightChecksFilterRulesBeforeTheirFirstUse(t *testing.T) {
	for _, extension := range []string{"tcp", "comment"} {
		t.Run(extension, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-filter-rules"
			private, module := privateXtablesModule(t, "libxt_"+extension+".so")
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.Firewall.Enabled = new(true)
			s.Clients = testClients(testKey(t))
			s.Clients[0].FirewallIPs = []string{"[fd08::1]:443/tcp"}
			// A dry run must preserve the operator's rules on success and failure.
			before := make(map[string]string)
			for _, tool := range []string{"iptables", "ip6tables"} {
				runCommand(t, tool, "-A", "FORWARD", "-i", "other0", "-j", "DROP")
				before[tool] = runCommand(t, tool, "-S")
			}
			if err := m.CheckStart(name, vpn.WireGuard, nil, s); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(private); err != nil {
				t.Fatal(err)
			}
			if err := m.CheckStart(name, vpn.WireGuard, nil, s); err == nil || !strings.Contains(err.Error(), "-restore") {
				t.Fatalf("preflight without %s: %v", extension, err)
			}
			s.Hooks.PreUp = "ln -s " + hookPath(t, "MODULE", module) + " " + hookPath(t, "LINK", private)
			err := m.CheckStart(name, vpn.WireGuard, nil, s)
			if (err != nil) != (extension == "comment") {
				t.Fatalf("preflight with PreUp restoring %s: %v", extension, err)
			}
			for tool, rules := range before {
				if got := runCommand(t, tool, "-S"); got != rules {
					t.Fatalf("%s changed during preflight:\n%s", tool, got)
				}
			}
			if extension == "comment" {
				return
			}
			if _, err := m.StartTunnel(name, vpn.WireGuard, s); err != nil {
				t.Fatal(err)
			}
			if rules := runCommand(t, "ip6tables", "-S", "WG_CLIENTS_"+name); !strings.Contains(rules, "--dport 443") {
				t.Fatalf("PreUp did not restore the TCP filter: %s", rules)
			}
		})
	}
}

func TestRejectedRestartRetriesGuardedAccess(t *testing.T) {
	enterNetworkNamespace(t)
	name := "wgg" + rand.Text()[:10]
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	s.DisableIPv6 = true
	s.Clients = testClients(testKey(t))
	link, err := m.StartTunnel(name, vpn.AmneziaWG, s)
	if err != nil {
		t.Fatal(err)
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	if !control.Userspace {
		t.Skip("requires a userspace daemon")
	}
	// Temporarily make the private control socket unavailable to both the
	// restart checks and the access reconciliation following their rejection.
	socket := vpn.UserspaceSocketPath(control.Kind, control.Name)
	if err := os.Rename(socket, socket+".offline"); err != nil {
		t.Fatal(err)
	}
	servingPort := s.Device.ListenPort
	s.Device.ListenPort++
	_, preflightErr := m.PrepareRestart(name, nil, s)
	if err := os.Rename(socket+".offline", socket); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(preflightErr, network.ErrAccessPending) || errors.Is(preflightErr, network.ErrRebuildRequired) {
		t.Fatalf("rejected preflight with guarded access: %v", preflightErr)
	}
	guard := "wg-easy rebuild " + name
	if !strings.Contains(runCommand(t, "iptables", "-S", "INPUT"), guard) {
		t.Fatal("unverified access left unguarded")
	}
	for _, chain := range []string{"FORWARD", "OUTPUT"} {
		runCommand(t, "iptables", "-C", chain, "-o", name, "-m", "comment", "--comment", guard, "-j", "DROP")
	}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(runCommand(t, "iptables", "-S"), guard) {
		t.Fatal("guard remained after live reconciliation")
	}
	if current, err := m.Status(name); err != nil || current == nil || current.Index != link.Index {
		t.Fatalf("live reconciliation replaced the serving link: %+v (%v)", current, err)
	}
	device, err := control.Open(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	defer device.Release()
	if device.ListenPort != int(servingPort) {
		t.Fatalf("live reconciliation changed the serving port to %d", device.ListenPort)
	}
}

func TestAccessFailureRequiresServingRecovery(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-access"
	dir := t.TempDir()
	m := testManager(t, dir)
	s := testStartup(t)
	key := testKey(t)
	s.Clients = testClients(key)
	// Peer drift can move CONFIG_FILE into the private directory. Inject
	// the same cleanup fault regardless of the path selected for the hook.
	t.Setenv("WG_TEST_ROOT", dir)
	s.Hooks.PostDown = `if test -e "$WG_TEST_ROOT/$INTERFACE.conf.interrupt-cleanup"; then
umask 077
target="$WG_TEST_ROOT/.wg-easy/down-configs/$INTERFACE.conf"
rm -f "$target" && mkdir -p "$target/obstacle"
fi`
	if err := os.WriteFile(filepath.Join(dir, name+".conf.interrupt-cleanup"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	s.MTU = 1400
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	// Drift in the live device key makes the requested peer impossible to
	// configure on this unfiltered generation. The next start restores its key.
	path := filepath.Join(dir, "test-key")
	if err := os.WriteFile(path, []byte(key.String()), 0600); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "wg", "set", name, "private-key", path)
	if err := m.ReconcileAccess(name, s, nil); !errors.Is(err, syscall.ENOTEMPTY) || !errors.Is(err, network.ErrRebuildRequired) {
		t.Fatalf("expected unfinished teardown after peer access failure: %v", err)
	}
	if link, err := m.Status(name); err != nil || link != nil {
		t.Fatalf("unfiltered link after access failure: %+v (%v)", link, err)
	}
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrRebuildRequired) || errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("live apply must leave unfinished teardown to recovery: %v", err)
	}
	if got := m.Outcome(name); got.Next != network.Rebuild || !got.SyncPending || got.Ready {
		t.Fatalf("lost serving recovery after a save: %+v", got)
	}
	if err := m.RecoverServing(name, s); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("recovery did not retry unfinished teardown: %v", err)
	}
	if _, err := m.PrepareStart(name, "wireguard", true, true, nil, s); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("restart bypassed unfinished teardown: %v", err)
	}
	if got := m.Outcome(name); got.Next != network.Rebuild || !got.SyncPending || got.Ready {
		t.Fatalf("rejected restart lost serving recovery: %+v", got)
	}
	for _, path := range []string{filepath.Join(dir, name+".conf.interrupt-cleanup"), filepath.Join(dir, ".wg-easy", "down-configs", name+".conf", "obstacle")} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	// The next recovery must use the latest grants but the previous network
	// and transport. A staged table without a default is a later live edit.
	s.Network.IPv4CIDR = "10.91.0.0/24"
	s.AddressPlan = "must-not-confirm"
	s.ReplacementClients = testClients(testKey(t))
	s.ReplacementClients[0].IPv4Address = "10.91.0.2"
	s.Device.ListenPort, s.MTU, s.RoutingTable = 51901, 1300, "100"
	s.Clients[0].IPv4Address = "10.8.0.42"
	s.Clients[0].ServerAllowedIPs = []string{"192.0.2.0/24"}
	if err := m.RecoverServing(name, s); err != nil {
		t.Fatal("retry after correcting the settings:", err)
	}
	if got := runCommand(t, "wg", "show", name, "peers"); got != key.PublicKey().String() {
		t.Fatal("missing peer after rebuild")
	}
	if got := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(got, "10.8.0.42/32") || strings.Contains(got, "10.91.") {
		t.Fatal("incorrect serving addresses:", got)
	}
	if got := runCommand(t, "wg", "show", name, "listen-port"); got != "51820" {
		t.Fatal("unexpected serving port:", got)
	}
	if link, err := m.Status(name); err != nil || link == nil || link.MTU != 1400 {
		t.Fatalf("recovery applied pending transport: %+v (%v)", link, err)
	}
	if plan, err := m.StartedPlan(name); err != nil || plan != nil {
		t.Fatalf("recovery confirmed a renumber: %+v (%v)", plan, err)
	}
	if got := m.Outcome(name); got.Generation != network.Restored || !got.Ready || !got.RestartRequired || !got.SyncPending || got.Next != network.Sync {
		t.Fatalf("missing live retry after recovery: %+v", got)
	}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	if link, err := m.Status(name); err != nil || link == nil || link.MTU != 1300 {
		t.Fatalf("live retry did not apply pending MTU: %+v (%v)", link, err)
	}
	if got := m.Outcome(name); !got.RestartRequired || got.SyncPending || got.Next != network.Maintain {
		t.Fatalf("live retry left the wrong work pending: %+v", got)
	}

	// Explicit restart rejects the occupied staged port. Losing access control
	// during that rejection must request the same rebuild on the original port.
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, listener)
	servingPort := runCommand(t, "wg", "show", name, "listen-port")
	s.Device.ListenPort = listener.LocalAddr().(*net.UDPAddr).AddrPort().Port()
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, network.ErrRebuildRequired) || errors.Is(err, network.ErrAccessPending) {
		t.Fatalf("ordinary preflight rejection: %v", err)
	}
	runCommand(t, "wg", "set", name, "private-key", path)
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, syscall.EADDRINUSE) || !errors.Is(err, network.ErrRebuildRequired) {
		t.Fatalf("rejected preflight with failed access reconciliation: %v", err)
	}
	if err := m.RecoverServing(name, s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "wg", "show", name, "listen-port"); got != servingPort {
		t.Fatalf("rebuilt on port %s, want %s", got, servingPort)
	}
}

func TestHookFreeTeardownProtectsRollbackUntilFirewallCleanup(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-rollback"
	s := testStartup(t)
	s.DisableIPv6 = true
	s.Firewall.Enabled = new(true)
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, ".wg-easy", "failed-post-up")
	if data, err := os.ReadFile(marker); err != nil || len(data) == 0 {
		t.Fatalf("hookless firewall startup left no rollback marker: %v", err)
	}
	const chain = "WG_CLIENTS_" + name
	runCommand(t, "iptables", "-N", "host_filter")
	runCommand(t, "iptables", "-A", "host_filter", "-j", chain)
	if err := m.Stop(name); err == nil {
		t.Fatal("expected pending firewall cleanup")
	}
	if got, err := m.Status(name); err != nil || got != nil {
		t.Fatalf("link survived teardown: %+v (%v)", got, err)
	}
	if data, err := os.ReadFile(marker); err != nil || len(data) == 0 {
		t.Fatalf("missing rollback marker: %v", err)
	}
	runCommand(t, "iptables", "-D", "host_filter", "-j", chain)
	if err := m.Recover(name, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup left marker: %v", err)
	}
}

func TestCleanupRetryPreservesPostDownConfig(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "down.log")
	output := hookPath(t, "DOWN_LOG", log)
	m := testManager(t, dir)
	const name = "wg-postdown"
	s := testStartup(t)
	s.DisableIPv6 = true
	s.Firewall = &firewall.Config{Enabled: new(true)}
	s.RoutingTable = "100"
	key := testKey(t)
	s.Clients = testClients(key, "192.0.2.0/24")
	s.Hooks.PostDown = `grep '^Table = ' "$CONFIG_FILE" >> ` + output
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	const chain = "WG_CLIENTS_" + name
	runCommand(t, "iptables", "-N", "host_filter")
	// The conflicting jump appears after preflight and link deletion. The
	// remaining cleanup must still be retryable with the original hook file.
	iptables, err := exec.LookPath("iptables")
	if err != nil {
		t.Fatal(err)
	}
	wrapper := t.TempDir()
	pending := filepath.Join(wrapper, "pending")
	if err := os.WriteFile(pending, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WG_TEST_PENDING", pending)
	t.Setenv("REAL_IPTABLES", iptables)
	script := fmt.Sprintf(`#!/bin/sh
if test -f "$WG_TEST_PENDING" && ! ip link show dev %s >/dev/null 2>&1; then
  "$REAL_IPTABLES" -A host_filter -j %s && rm "$WG_TEST_PENDING" || exit 1
fi
exec "$REAL_IPTABLES" "$@"
`, name, chain)
	if err := os.WriteFile(filepath.Join(wrapper, "iptables"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", wrapper+":"+os.Getenv("PATH"))
	s.RoutingTable = "200"
	s.Clients = testClients(key, "0.0.0.0/0")
	if err := m.ApplySettings(name, s); !errors.Is(err, network.ErrPendingDefaultRoutes) {
		t.Fatal(err)
	}
	for range 2 {
		if err := replace(m, name, "wireguard", s); err == nil {
			t.Fatal("foreign firewall reference did not block teardown")
		}
		if link, err := m.Status(name); err != nil || link != nil {
			t.Fatalf("expected the old link to be gone: %+v (%v)", link, err)
		}
		if got := runCommand(t, "cat", filepath.Join(dir, name+".conf")); !strings.Contains(got, "Table = 200\n") {
			t.Fatal("public export did not advance")
		}
	}
	runCommand(t, "iptables", "-D", "host_filter", "-j", chain)
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "cat", log); got != "Table = 100" {
		t.Fatal("PostDown read a different generation's table:", got)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "cat", log); got != "Table = 100\nTable = 200" {
		t.Fatal("replacement PostDown read a different table:", got)
	}
}

func TestBlockedRestartAppliesSavedAccess(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-blocked"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.DisableIPv6 = true
	s.Firewall = &firewall.Config{Enabled: new(true), DefaultAllowedIPs: []string{"192.0.2.0/24"}}
	key := testKey(t)
	s.Clients = testClients(key, "198.51.100.0/24")
	removed := testKey(t)
	s.Clients = append(s.Clients, network.ClientSettings{
		PublicKey: removed.PublicKey().String(), IPv4Address: "10.8.0.3", ID: 2,
	})
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, listener)
	s.Device.ListenPort = listener.LocalAddr().(*net.UDPAddr).AddrPort().Port()
	psk, err := wgtypes.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	s.Clients = s.Clients[:1]
	s.Clients[0].PreSharedKey = new(psk.String())
	s.Clients[0].ServerAllowedIPs = []string{"198.51.100.0/25"}
	s.Firewall.DefaultAllowedIPs = []string{"192.0.2.42"}
	if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), "listen port") {
		t.Fatalf("expected occupied port: %v", err)
	}
	if peers := runCommand(t, "wg", "show", name, "peers"); peers != key.PublicKey().String() {
		t.Fatal("peers after occupied-port rejection:", peers)
	}
	got := runCommand(t, "wg", "show", name, "preshared-keys")
	if !strings.Contains(got, key.PublicKey().String()+"\t"+psk.String()) {
		t.Fatal("blocked restart did not rotate the preshared key")
	}
	rules := runCommand(t, "iptables", "-S", "WG_CLIENTS_"+name)
	if strings.Contains(rules, "192.0.2.0/24") || !strings.Contains(rules, "192.0.2.42/32") ||
		strings.Contains(rules, "198.51.100.0/24") || !strings.Contains(rules, "198.51.100.0/25") {
		t.Fatal("blocked restart did not narrow the firewall:", rules)
	}
	s.Device.ListenPort = 51820
	s.Clients[0].ServerEndpoint = new("offline.invalid.:51820")
	resolver := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("DNS unavailable")
	}}
	defer func() { net.DefaultResolver = resolver }()
	s.Clients[0].PreSharedKey = nil
	if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), "resolve endpoint") {
		t.Fatalf("expected DNS failure: %v", err)
	}
	if got := runCommand(t, "wg", "show", name, "preshared-keys"); strings.Contains(got, psk.String()) {
		t.Fatal("endpoint lookup failure left the previous preshared key active")
	}
	// Fail only the conntrack capability probe; the current filter still works.
	s.Clients[0].ServerEndpoint = nil
	iptables, err := exec.LookPath("iptables")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("WG_TEST_IPTABLES", iptables)
	if err := os.WriteFile(filepath.Join(bin, "iptables"), []byte("#!/bin/sh\ncase \"$*\" in *WG_CT_*) echo 'probe unavailable' >&2; exit 1;; esac\nexec \"$WG_TEST_IPTABLES\" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	runCommand(t, "wg", "set", name, "peer", removed.PublicKey().String(), "allowed-ips", "10.8.0.3/32")
	for range 2 {
		if _, err := m.PrepareRestart(name, []string{"IPv4"}, s); err == nil || !strings.Contains(err.Error(), "probe unavailable") {
			t.Fatalf("expected reply probe failure: %v", err)
		}
		if peers := runCommand(t, "wg", "show", name, "peers"); peers != key.PublicKey().String() {
			t.Fatalf("unexpected serving peers after failed probe: %s", peers)
		}
	}
}

func TestFilteredPeerUpdates(t *testing.T) {
	enterNetworkNamespace(t)
	tools := []string{"iptables", "ip6tables"}
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s required: %v", tool, err)
		}
	}
	const name = "wg-filter"
	cfg := firewall.Config{Enabled: new(true), IPv4CIDR: "10.8.0.1/24", IPv6CIDR: "fd00::1/64"}
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Firewall = &cfg
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	check := func(guarded bool) {
		t.Helper()
		for _, tool := range tools {
			for _, parent := range []string{"INPUT", "FORWARD"} {
				out := runCommand(t, tool, "-S", parent)
				lines := strings.Split(out, "\n")
				first := "-A " + parent + " -i " + name + " -j WG_CLIENTS_" + name
				if guarded {
					first = "-A " + parent + " -i " + name + " -m comment --comment \"wg-easy rebuild " + name + "\" -j DROP"
				}
				if len(lines) < 2 || lines[1] != first || (!guarded && len(lines) != 2) {
					t.Fatalf("unexpected %s rules: %s", tool, out)
				}
			}
		}
		if got := m.Ready(t.Context(), name); got == guarded {
			t.Errorf("readiness with packet guards installed=%t: got %t", guarded, got)
		}
	}
	check(false)
	if err := m.UpdatePeers(name, &cfg, func(beforePeers func(bool) error) error {
		if err := beforePeers(true); err != nil {
			return err
		}
		check(false)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	apply := func(beforePeers func(bool) error) error {
		if err := beforePeers(false); err != nil {
			return err
		}
		check(true)
		return nil
	}
	if err := m.UpdatePeers(name, nil, func(func(bool) error) error { t.Fatal("unguarded peer update"); return nil }); err == nil {
		t.Fatal("accepted a missing firewall snapshot")
	}
	peerErr := errors.New("peer update failed")
	if err := m.UpdatePeers(name, &cfg, func(beforePeers func(bool) error) error {
		return errors.Join(apply(beforePeers), peerErr)
	}); !errors.Is(err, peerErr) {
		t.Fatal(err)
	}
	check(true)
	// A rebuild must remove every old jump and guard before releasing traffic.
	for _, tool := range tools {
		for _, parent := range []string{"INPUT", "FORWARD"} {
			runCommand(t, tool, "-A", parent, "-i", name, "-j", "WG_CLIENTS_"+name)
			runCommand(t, tool, "-A", parent, "-i", name, "-m", "comment", "--comment", "wg-easy rebuild "+name, "-j", "DROP")
		}
	}
	// Fail after the IPv4 chain has already been replaced.
	bad := cfg
	bad.Clients = []firewall.Client{{ID: 1, Name: "changed", IPv4Address: "10.8.0.2", FirewallIPs: []string{"192.0.2.7"}}}
	bad.IPv6CIDR = "invalid"
	if err := m.UpdatePeers(name, &bad, apply); err == nil {
		t.Fatal("accepted invalid IPv6 filtering")
	}
	const permission = "-s 10.8.0.2/32 -d 192.0.2.7/32"
	if got := runCommand(t, "iptables", "-S", "WG_CLIENTS_"+name); !strings.Contains(got, permission) {
		t.Fatalf("IPv4 policy unchanged before IPv6 failed: %s", got)
	}
	check(true)
	if err := m.UpdatePeers(name, &cfg, func(beforePeers func(bool) error) error {
		// Retry with matching peers after the interrupted update. The
		// outstanding guards still require the complete filter to be published.
		if err := beforePeers(true); err != nil {
			return err
		}
		check(true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(false)
	if got := runCommand(t, "iptables", "-S", "WG_CLIENTS_"+name); strings.Contains(got, permission) {
		t.Fatalf("retry retained the interrupted IPv4 policy: %s", got)
	}
	if err := m.UpdatePeers(name, &firewall.Config{Enabled: new(false)}, apply); err != nil {
		t.Fatal(err)
	}
	if !m.Ready(t.Context(), name) {
		t.Error("disabling the firewall left the tunnel unready")
	}
	for _, tool := range tools {
		out, err := exec.Command(tool, "-S").CombinedOutput()
		if err != nil || strings.Contains(string(out), name) {
			t.Fatalf("incomplete %s cleanup: %s (%v)", tool, out, err)
		}
	}
}

func TestFilterGuardStaysAheadOfJumpUntilBothFamiliesAreReady(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-filter"
	ctx := t.Context()
	if err := firewall.Guard(ctx, name, true); err != nil {
		t.Fatal(err)
	}
	for _, parent := range []string{"INPUT", "FORWARD"} {
		runCommand(t, "iptables", "-I", parent, "-i", "other0", "-j", "RETURN")
	}
	cfg := firewall.Config{IPv4CIDR: "10.8.0.1/24"}
	if err := firewall.Apply(ctx, name, true, 1, &cfg); err == nil || !strings.Contains(err.Error(), "address pool") {
		t.Fatalf("expected the incomplete IPv6 configuration to fail: %v", err)
	}
	for _, parent := range []string{"INPUT", "FORWARD"} {
		lines := strings.Split(runCommand(t, "iptables", "-S", parent), "\n")
		want := []string{
			"-A " + parent + " -i wg-filter -m comment --comment \"wg-easy rebuild wg-filter\" -j DROP",
			"-A " + parent + " -i wg-filter -j WG_CLIENTS_wg-filter",
			"-A " + parent + " -i other0 -j RETURN",
		}
		if parent == "FORWARD" {
			want = slices.Insert(want, 1, "-A FORWARD -o wg-filter -m comment --comment \"wg-easy rebuild wg-filter\" -j DROP")
		}
		if !slices.Equal(lines[1:], want) {
			t.Errorf("%s after the IPv4 transaction = %q, want %q", parent, lines, want)
		}
	}
	cfg.IPv6CIDR = "fd08::1/64"
	if err := firewall.Apply(ctx, name, true, 1, &cfg); err != nil || !firewall.Matches(ctx, name, true, 1, &cfg) {
		t.Fatalf("retry failed to publish both families: %v", err)
	}
}

func TestFilterCleanupRequiresOwnershipOfAttachedChain(t *testing.T) {
	enterNetworkNamespace(t)
	const name, chain, owner = "wg-filter", "WG_CLIENTS_wg-filter", "WG_OWNER_0000000000000001"
	ctx := t.Context()
	cfg := firewall.Config{IPv4CIDR: "10.8.0.1/24"}
	if err := firewall.Guard(ctx, name, false); err != nil {
		t.Fatal(err)
	}
	if err := firewall.Apply(ctx, name, false, 1, &cfg); err != nil {
		t.Fatal(err)
	}
	if err := firewall.Guard(ctx, name, false); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "iptables", "-D", owner, "-j", chain)
	before := runCommand(t, "iptables", "-S")
	if err := firewall.Remove(ctx, name, false, 1); err == nil || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("expected an ownership error for the attached chain: %v", err)
	}
	if after := runCommand(t, "iptables", "-S"); after != before {
		t.Errorf("cleanup changed an unverified filter: %s", after)
	}
	runCommand(t, "iptables", "-A", owner, "-j", chain)
	if err := firewall.Remove(ctx, name, false, 1); err != nil {
		t.Fatal("retry after restoring ownership:", err)
	}
	if got := runCommand(t, "iptables", "-S"); strings.Contains(got, name) || strings.Contains(got, owner) {
		t.Errorf("filter survived cleanup: %s", got)
	}
}

func TestFilteredApplyKeepsCountersAndRepairsDrift(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-filter"
	s := testStartup(t)
	key := testKey(t)
	s.Clients = testClients(key, "192.0.2.0/24", "2001:db8::/64")
	s.Clients[0].Name = "Test peer"
	s.Firewall = &firewall.Config{Enabled: new(true), DefaultAllowedIPs: []string{"0.0.0.0/0", "10.8.0.1:443/tcp", "[fd08::1]:53", "::/0"}}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	tools := []string{"iptables", "ip6tables"}
	mark := func() {
		t.Helper()
		for _, tool := range tools {
			runCommand(t, tool, "-R", "INPUT", "1", "-i", name, "-c", "7", "42", "-j", "WG_CLIENTS_"+name)
		}
	}
	check := func(preserved bool) {
		t.Helper()
		for _, tool := range tools {
			out := runCommand(t, tool, "-S", "INPUT", "-v")
			if got := strings.Contains(out, "-c 7 42 -j WG_CLIENTS_"+name); got != preserved {
				t.Fatalf("%s counters preserved = %t, want %t: %s", tool, got, preserved, out)
			}
		}
	}
	mark()
	// Another interface can install a higher-priority rule in the same
	// network namespace without changing this tunnel's effective policy.
	runCommand(t, "iptables", "-I", "FORWARD", "1", "-i", "other0", "-j", "RETURN")
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	check(true)
	s.Clients[0].ServerEndpoint = new("missing.invalid.:51280")
	if err := m.ApplySettings(name, s); err == nil || !strings.Contains(err.Error(), "resolve endpoint") {
		t.Fatalf("expected lookup failure: %v", err)
	}
	check(true)
	s.Clients[0].ServerEndpoint = nil

	// Ownership changed on the device while the saved policy stayed identical.
	runCommand(t, "wg", "set", name, "peer", key.PublicKey().String(), "allowed-ips", "10.8.0.9/32")
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	check(false)
	if got := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(got, "10.8.0.2/32") || strings.Contains(got, "10.8.0.9/32") {
		t.Fatalf("unexpected peer AllowedIPs: %s", got)
	}

	// A changed chain must also be repaired when every peer still matches.
	mark()
	runCommand(t, "ip6tables", "-A", "WG_CLIENTS_"+name, "-j", "DROP")
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal(err)
	}
	check(false)
	if got := runCommand(t, "ip6tables", "-S", "WG_CLIENTS_"+name); strings.Count(got, "-j DROP") != 1 {
		t.Fatalf("unexpected filtered chain: %s", got)
	}
	if got := runCommand(t, "iptables", "-S", "FORWARD"); !strings.Contains(got, "-i other0 -j RETURN") {
		t.Fatalf("missing unrelated interface rule: %s", got)
	}
}

func TestPostUpRechecksFilteredSources(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-post-filter"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	key := testKey(t)
	s.Clients = testClients(key)
	s.Firewall = &firewall.Config{Enabled: new(true), DefaultAllowedIPs: []string{"10.8.0.1"}}
	s.Hooks.PostUp = "wg set %i peer " + key.PublicKey().String() + " remove"
	if _, err := m.StartTunnel(name, "wireguard", s); err == nil || !strings.Contains(err.Error(), "source ownership") {
		t.Fatalf("startup after hook removed the source owner: %v", err)
	}
	if link, err := m.Status(name); err != nil || link != nil {
		t.Fatalf("filtered link survived failed ownership check: %+v (%v)", link, err)
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		if rules := runCommand(t, tool, "-t", "raw", "-S", "PREROUTING"); strings.Contains(rules, name) {
			t.Fatalf("%s left a startup guard after failed verification: %s", tool, rules)
		}
	}
}

func TestPostUpKeepsFilterGuards(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-post-guard"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	s.Hooks.PostUp = `set -e
	for tool in iptables ip6tables; do
		for chain in INPUT FORWARD; do
			"$tool" -S "$chain" 1 | grep -F -- "wg-easy rebuild $INTERFACE" | grep -F -- "-j DROP"
			"$tool" -C "$chain" -i "$INTERFACE" -j "WG_CLIENTS_$INTERFACE"
			"$tool" -I "$chain" 1 -i "$INTERFACE" -j ACCEPT
		done
		"$tool" -t raw -S PREROUTING 1 | grep -F -- "-i $INTERFACE " | grep -F -- "-j DROP"
	done`
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		if rules := runCommand(t, tool, "-t", "raw", "-S", "PREROUTING"); strings.Contains(rules, name) {
			t.Fatalf("%s left a startup guard after successful PostUp: %s", tool, rules)
		}
		for _, chain := range []string{"INPUT", "FORWARD"} {
			rules := runCommand(t, tool, "-S", chain)
			first := runCommand(t, tool, "-S", chain, "1")
			if first != "-A "+chain+" -i "+name+" -j WG_CLIENTS_"+name || strings.Contains(rules, "wg-easy rebuild") || !strings.Contains(rules, "-i "+name+" -j ACCEPT") {
				t.Fatalf("%s %s after successful PostUp: %s", tool, chain, rules)
			}
		}
	}
}

func TestPostUpKeepsUnpublishedGrantsBlocked(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-staged"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.AddressPlan = strings.Repeat("a", 64)
	s.Hooks.PostUp = `set -e
    for tool in iptables ip6tables; do
        "$tool" -I FORWARD -i "$INTERFACE" -j ACCEPT
        "$tool" -I FORWARD -o "$INTERFACE" -j ACCEPT
        "$tool" -t raw -S PREROUTING 1 | grep -F -- "-i $INTERFACE " | grep -F -- "-j DROP"
        "$tool" -t mangle -S POSTROUTING 1 | grep -F -- "-o $INTERFACE " | grep -F -- "-j DROP"
    done`
	ticket, err := m.PrepareStart(name, vpn.WireGuard, false, false, nil, s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Activate(name, vpn.WireGuard, ticket); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		for _, n := range []string{"1", "2"} {
			first := runCommand(t, tool, "-S", "FORWARD", n)
			if !strings.Contains(first, "wg-easy rebuild "+name) || !strings.HasSuffix(first, "-j DROP") {
				t.Fatalf("unpublished grant exposed in %s: %s", tool, first)
			}
		}
		for _, table := range []string{"raw", "mangle"} {
			if rules := runCommand(t, tool, "-t", table, "-S"); strings.Contains(rules, "wg-easy-post-up") {
				t.Fatalf("left temporary guard in %s: %s", tool, rules)
			}
		}
	}
}

func TestPostUpGuardChecksRawTableBeforeRestart(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-post-check"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	binary, err := exec.LookPath("ip6tables")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := `#!/bin/sh
if [ "$3 $4" = "-t raw" ] && [ "$5" != "$WG_TEST_ALLOWED_RAW" ]; then exit 3; fi
exec "$REAL_IP6TABLES" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "ip6tables"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_IP6TABLES", binary)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	s.Hooks.PostUp = "true"
	if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), "-t raw") {
		t.Fatalf("preflight with missing IPv6 raw table: %v", err)
	}
	// A readable raw table still may not accept the generated DROP.
	t.Setenv("WG_TEST_ALLOWED_RAW", "-S")
	if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), "-t raw -C") {
		t.Fatalf("preflight with unreadable IPv6 guard selector: %v", err)
	}
	if serving, err := m.Status(name); err != nil || serving == nil || serving.Index != link.Index || !serving.Up {
		t.Fatalf("preflight no longer serves the previous generation: %+v (%v)", serving, err)
	}
	// Release the serving generation's journal before a cold userspace
	// probe creates and removes its own temporary link on this volume.
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	// A cold filtered generation checks raw before PreUp. Auto MTU expands
	// to an empty command, so the same raw guard is unnecessary in that case.
	const cold = "wg-post-cold"
	s.Hooks.PreUp = "true"
	if err := m.CheckStart(cold, "wireguard", nil, s); err == nil || !strings.Contains(err.Error(), "-t raw") {
		t.Fatalf("cold preflight with missing IPv6 raw table: %v", err)
	}
	s.Hooks.PostUp = "{{mtu}}"
	if err := m.CheckStart(cold, "wireguard", nil, s); err != nil {
		t.Fatalf("cold preflight with empty expanded PostUp: %v", err)
	}
	s.Firewall.Enabled = new(false)
	s.Hooks.PostUp = "true"
	if err := m.CheckStart(cold, "wireguard", nil, s); err != nil {
		t.Fatalf("unfiltered PostUp: %v", err)
	}
}

func TestFilteringUpgradeFrom15_5(t *testing.T) {
	enterNetworkNamespace(t)
	const name, chain = "wg-old", "WG_CLIENTS_wg-old"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	for _, tool := range []string{"iptables", "ip6tables"} {
		runCommand(t, tool, "-N", chain)
		runCommand(t, tool, "-I", "FORWARD", "-i", name, "-j", chain)
		runCommand(t, tool, "-A", chain, "-j", "DROP")
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		before := runCommand(t, tool, "-S")
		if err := m.CheckStart(name, "wireguard", nil, s); err == nil || !strings.Contains(err.Error(), tool+" filter chain") {
			t.Fatalf("cold preflight with 15.5 %s rules: %v", tool, err)
		}
		if _, err := m.StartTunnel(name, "wireguard", s); err == nil || !strings.Contains(err.Error(), tool+" filter chain") || !strings.Contains(err.Error(), "15.5 to 15.6 upgrade guide") {
			t.Fatalf("start with 15.5 %s rules: %v", tool, err)
		}
		if got := runCommand(t, tool, "-S"); got != before {
			t.Fatalf("changed unmarked %s rules: %s", tool, got)
		}
		// Follow the documented cleanup for this family.
		cmd := exec.Command(tool+"-restore", "--noflush")
		cmd.Stdin = strings.NewReader("*filter\n-D FORWARD -i wg-old -j WG_CLIENTS_wg-old\n-F WG_CLIENTS_wg-old\n-X WG_CLIENTS_wg-old\nCOMMIT\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("manual %s cleanup: %s: %v", tool, out, err)
		}
	}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
}

func TestFilteringPreservesForeignChain(t *testing.T) {
	for _, phase := range []string{"existing", "created-by-hook"} {
		t.Run(phase, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name, chain = "wg-owned", "WG_CLIENTS_wg-owned"
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.Firewall.Enabled = new(true)
			if phase == "created-by-hook" {
				s.Hooks.PreUp = "ip6tables -N " + chain + " && ip6tables -A " + chain + " -j RETURN"
			} else {
				runCommand(t, "ip6tables", "-N", chain)
				runCommand(t, "ip6tables", "-A", chain, "-j", "RETURN")
			}
			if _, err := m.StartTunnel(name, "wireguard", s); err == nil || !strings.Contains(err.Error(), "ownership") || strings.Contains(err.Error(), "15.5 to 15.6 upgrade guide") {
				t.Fatalf("start with an existing chain: %v", err)
			}
			if got := runCommand(t, "ip6tables", "-S", chain); !strings.Contains(got, "-A "+chain+" -j RETURN") {
				t.Fatalf("foreign chain was changed: %s", got)
			}
			if got := runCommand(t, "iptables", "-S"); strings.Contains(got, name) || strings.Contains(got, "WG_OWNER_") {
				t.Fatalf("IPv4 filter generation survived cleanup: %s", got)
			}
		})
	}
}

func TestFilterCleanupPreservesReferencedRules(t *testing.T) {
	enterNetworkNamespace(t)
	const name, chain = "wg-keep", "WG_CLIENTS_wg-keep"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "iptables", "-N", "host_filter")
	runCommand(t, "iptables", "-A", "host_filter", "-j", chain)
	before := runCommand(t, "iptables", "-S", chain)
	if err := m.Stop(name); err == nil {
		t.Fatal("cleanup accepted a foreign reference")
	}
	if got := runCommand(t, "iptables", "-S", chain); got != before {
		t.Fatalf("referenced chain changed: %s", got)
	}
	runCommand(t, "iptables", "-D", "host_filter", "-j", chain)
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "iptables", "-S"); strings.Contains(got, chain) || strings.Contains(got, "WG_OWNER_") {
		t.Fatalf("cleanup retry left the filter behind: %s", got)
	}
}

func TestIncomingFilterChainHandoff(t *testing.T) {
	for _, phase := range []string{"PreDown", "PostDown", "PreUp"} {
		t.Run(phase, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-chain"
			const chain = "WG_CLIENTS_" + name
			const release = "ip6tables -X " + chain
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			s.DisableIPv6 = true
			s.Firewall.Enabled = new(true)
			s.Clients = testClients(testKey(t))
			switch phase {
			case "PreDown":
				s.Hooks.PreDown = release
			case "PostDown":
				s.Hooks.PostDown = release
			}
			original, err := m.StartTunnel(name, vpn.WireGuard, s)
			if err != nil {
				t.Fatal(err)
			}
			runCommand(t, "ip6tables", "-N", chain)
			s.DisableIPv6 = false
			s.Hooks.PreDown, s.Hooks.PostDown = "", ""
			if phase == "PreUp" {
				s.Hooks.PreUp = release
				if err := replace(m, name, vpn.WireGuard, s); err == nil || !strings.Contains(err.Error(), chain) {
					t.Fatalf("PreUp was allowed to take the chain: %v", err)
				}
				if live, err := m.Status(name); err != nil || live == nil || live.Index != original.Index || !m.Ready(t.Context(), name) {
					t.Fatalf("original IPv4 generation: %+v (%v)", live, err)
				}
				runCommand(t, "ip6tables", "-X", chain)
				s.Hooks.PreUp = ""
			}
			if err := replace(m, name, vpn.WireGuard, s); err != nil {
				t.Fatal(err)
			}
			for _, tool := range []string{"iptables", "ip6tables"} {
				for _, parent := range []string{"INPUT", "FORWARD"} {
					runCommand(t, tool, "-C", parent, "-i", name, "-j", chain)
				}
			}
		})
	}
}

func TestGuardChecksGenerationAfterFailedRead(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-guard"
	s := testStartup(t)
	s.Firewall.Enabled = new(true)
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	cfg := *s.Firewall
	cfg.IPv4CIDR, cfg.IPv6CIDR = s.Network.IPv4CIDR, s.Network.IPv6CIDR
	before := runCommand(t, "iptables", "-S")
	err := m.UpdatePeers(name, &cfg, func(func(bool) error) error {
		runCommand(t, "ip", "link", "set", name, "down")
		runCommand(t, "ip", "link", "set", name, "name", "wg-moved")
		t.Cleanup(func() { runCommand(t, "ip", "link", "set", "wg-moved", "name", name) })
		runCommand(t, "ip", "link", "add", name, "type", "dummy")
		t.Cleanup(func() { runCommand(t, "ip", "link", "del", name) })
		return errors.New("failed peer inspection")
	})
	if !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("missing ownership error: %v", err)
	}
	if got := runCommand(t, "iptables", "-S"); got != before {
		t.Fatalf("changed guards for the replacement: %s", got)
	}
}
