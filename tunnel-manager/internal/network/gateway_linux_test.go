package network_test

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
)

func TestAutomaticDefaultConflictAfterPostUp(t *testing.T) {
	enterNetworkNamespace(t)
	runCommand(t, "ip", "link", "set", "lo", "up")
	const name = "wg-conflict"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.RoutingTable = "auto"
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	key := testKey(t)
	s.Clients = testClients(key, "::/0", "192.0.2.0/24")
	s.Hooks.PreUp = "ip route add 192.0.2.0/24 dev lo"
	s.Hooks.PostUp = "ip -6 route replace default dev lo table 51820 metric 1024"

	err := m.ApplySettings(name, s)
	if !errors.Is(err, network.ErrRouteConflict) || !strings.Contains(err.Error(), "::/0") {
		t.Fatalf("expected a fatal automatic default conflict after PostUp, got %v", err)
	}
	if link, err := m.Status(name); err != nil || link != nil {
		t.Fatalf("incomplete tunnel survived: %+v (%v)", link, err)
	}
	if got := runCommand(t, "ip", "-6", "rule"); strings.Contains(got, "51820") || strings.Contains(got, "suppress_prefixlength") {
		t.Fatal("gateway rules survived teardown:", got)
	}
	if got := runCommand(t, "ip", "-6", "route", "show", "table", "51820"); !strings.Contains(got, "default dev lo") {
		t.Fatal("teardown disturbed the host default:", got)
	}

	s.Hooks = hooks.Commands{}
	s.Clients[0].ServerAllowedIPs = []string{"::/0"}
	if err := m.ApplySettings(name, s); err != nil {
		t.Fatal("retry with corrected settings:", err)
	}
	if got := runCommand(t, "ip", "-6", "route", "get", "2001:db8::1"); !strings.Contains(got, "dev "+name) {
		t.Fatal("missing automatic default after retry:", got)
	}
}

func TestAutomaticGatewayRecovery(t *testing.T) {
	const name = "wg-gateway"
	if dir := os.Getenv("WG_TEST_GATEWAY_DIR"); dir != "" {
		runtime.LockOSThread()
		m := network.NewManager(dir)
		s := testStartup(t)
		s.RoutingTable = "auto"
		key := testKey(t)
		s.Clients = testClients(key, "::/0")
		s.Hooks = hooks.Commands{PreUp: "wg set %i fwmark 600"}
		link, err := m.StartTunnel(name, "wireguard", s)
		if err != nil {
			t.Fatal(err)
		}
		s.Clients[0].ServerAllowedIPs = append(s.Clients[0].ServerAllowedIPs, "0.0.0.0/0")
		if err := m.Check(name, false, nil, s); err == nil || !strings.Contains(err.Error(), "priorities") {
			t.Fatalf("expected a priority conflict: %v", err)
		}
		if current, err := m.Status(name); err != nil || current == nil || current.Index != link.Index {
			t.Fatalf("restart disturbed the working link: %+v (%v)", current, err)
		}
		if got := runCommand(t, "ip", "-6", "route", "show", "table", "602"); !strings.Contains(got, "default dev "+name) {
			t.Fatal("missing gateway default:", got)
		}
		t.Fatal(syscall.Kill(os.Getpid(), syscall.SIGKILL))
	}

	enterNetworkNamespace(t)
	for _, bin := range []string{"ip", "wg", "ip6tables", "bash"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("requires %s", bin)
		}
	}
	runCommand(t, "ip", "link", "set", "lo", "up")
	runCommand(t, "ip", "-4", "rule", "add", "pref", "32765", "lookup", "600")
	runCommand(t, "ip", "-6", "route", "add", "2001:db8:1::/64", "dev", "lo", "table", "601")
	dir := t.TempDir()
	child := exec.Command(os.Args[0], "-test.run=^TestAutomaticGatewayRecovery$")
	child.Env = append(os.Environ(), "WG_TEST_GATEWAY_DIR="+dir)
	out, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected manager SIGKILL: %s (%v)", out, err)
	}
	for _, table := range []string{"raw", "mangle"} {
		if got := runCommand(t, "ip6tables", "-t", table, "-S"); !strings.Contains(got, "wg-easy-") {
			t.Fatal("missing gateway filter:", got)
		}
	}
	// An older journal identifies the original UDP-wide restore by its kind.
	// Recover that exact rule alongside the current generation's narrower one.
	withTestJournal(t, dir, func(journal *state.HookJournal) {
		record, err := journal.Read(name)
		if err != nil {
			t.Fatal(err)
		}
		runCommand(t, "ip6tables", "-t", "mangle", "-A", "PREROUTING", "-p", "udp", "-m", "comment", "--comment", record.Gateway.Tag, "-j", "CONNMARK", "--restore-mark")
		record.Gateway.Filters = append(record.Gateway.Filters, firewall.GatewayRule{Kind: "restore-mark", IPv6: true})
		if err := journal.Save(record, record.Phase); err != nil {
			t.Fatal(err)
		}
	})
	// Keep protocol, table, mark, priority and inversion. Adding just one
	// selector makes this a host rule that must survive recovery.
	selector := []string{"pref", "32765", "not", "fwmark", "600", "lookup", "602", "protocol", "242"}
	runCommand(t, "ip", append([]string{"-6", "rule", "del"}, selector...)...)
	runCommand(t, "ip", append(append([]string{"-6", "rule", "add"}, selector...), "ipproto", "tcp")...)
	// A userspace daemon can already have dropped its TUN on parent death.
	if link, err := netlink.LinkByName(name); err == nil {
		if err := netlink.LinkDel(link); err != nil {
			t.Fatal(err)
		}
	} else if _, missing := errors.AsType[netlink.LinkNotFoundError](err); !missing {
		t.Fatal(err)
	}
	m := testManager(t, dir)
	if err := m.Recover("wg-new", false); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "ip", "-6", "rule", "list"); strings.Contains(got, "suppress_prefixlength") || !strings.Contains(got, "ipproto tcp") {
		t.Fatal("incorrect routing rules after recovery:", got)
	}
	for _, table := range []string{"raw", "mangle"} {
		if got := runCommand(t, "ip6tables", "-t", table, "-S"); strings.Contains(got, "wg-easy-") {
			t.Fatal("gateway filter survived recovery:", got)
		}
	}
}

func TestRestartPreflightsAutomaticMark(t *testing.T) {
	for _, tc := range []struct{ name, table, preUp string }{
		{"manager mark", "auto", "true"},
		{"changed hook table", "100", `if [[ $TABLE == 100 ]]; then wg set %i fwmark 700; fi`},
		{"hook mark", "auto", "true # comment\n" + `if [[ $TABLE == auto && -z $MTU ]] && grep -q "AllowedIPs = .*::/0$" "$CONFIG_FILE"; then wg set %i fwmark 700; fi`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enterNetworkNamespace(t)
			m := testManager(t, t.TempDir())
			const name = "wg-mark-check"
			s := testStartup(t)
			s.RoutingTable, s.Hooks.PreUp = tc.table, tc.preUp
			key := testKey(t)
			s.Clients = testClients(key)
			if tc.name == "hook mark" {
				s.Clients[0].ServerAllowedIPs = []string{"::/0"}
			}
			link, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			// An IPv6 gateway needs a socket mark compatible with IPv4 rules too.
			runCommand(t, "ip", "rule", "add", "pref", "100", "fwmark", "0/1", "table", "600")
			runCommand(t, "ip", "rule", "add", "pref", "101", "fwmark", "1/1", "table", "601")
			s.RoutingTable = "auto"
			s.Clients[0].ServerAllowedIPs = []string{"::/0"}
			if tc.name != "hook mark" {
				if err := m.Check(name, false, nil, s); !errors.Is(err, policy.ErrMark) {
					t.Fatalf("restart check = %v, want mark conflict", err)
				}
				if err := m.ApplySettings(name, s); !errors.Is(err, policy.ErrMark) {
					t.Fatalf("apply = %v, want mark conflict", err)
				}
				if live, err := m.Status(name); err != nil || live == nil || !live.Up || live.Index != link.Index {
					t.Fatalf("blocked restart disrupted the serving interface: %+v (%v)", live, err)
				}
				runCommand(t, "ip", "rule", "del", "pref", "101")
			} else {
				changed := s
				changed.Hooks.PreUp = strings.ReplaceAll(s.Hooks.PreUp, "\n", " ")
				if err := m.Check(name, false, nil, changed); !errors.Is(err, policy.ErrMark) {
					t.Fatalf("reused old PreUp mark after a command became a comment: %v", err)
				}
				changed = s
				changed.MTU = 1400
				if err := m.Check(name, false, nil, changed); !errors.Is(err, policy.ErrMark) {
					t.Fatalf("reused old PreUp mark with different MTU: %v", err)
				}
				// The same hook text and environment can choose a different mark
				// after reading a changed peer list in $CONFIG_FILE.
				changed = s
				changed.Clients = testClients(key, "::/0", "2001:db8:9::/64")
				if err := m.Check(name, false, nil, changed); !errors.Is(err, policy.ErrMark) {
					t.Fatalf("reused old PreUp mark with different config file: %v", err)
				}
			}
			if err := m.Check(name, false, nil, s); err != nil {
				t.Fatal(err)
			}
			if err := m.ApplySettings(name, s); err != nil {
				t.Fatal(err)
			}
			mark := runCommand(t, "wg", "show", name, "fwmark")
			n, err := strconv.ParseUint(mark, 0, 32)
			if err != nil || (tc.name != "hook mark" && n&1 != 1) || (tc.name == "hook mark" && n != 700) {
				t.Fatalf("unexpected socket mark %s (%v)", mark, err)
			}
			// An old, manager-installed 'not fwmark' rule must not pin the
			// next generation to a mark a new host rule now occupies.
			runCommand(t, "ip", "rule", "add", "pref", "99", "fwmark", mark, "table", "602")
			if err := m.Check(name, false, nil, s); err != nil {
				t.Fatalf("check against the old generation's rules: %v", err)
			}
		})
	}
}
