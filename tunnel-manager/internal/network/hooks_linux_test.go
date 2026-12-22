//go:build !simhost

package network_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/api"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"golang.org/x/sys/unix"
)

// Keep paths out of the hook source. Both hook placeholders and Bash would
// otherwise interpret parts of a temporary directory name. Bind down-hook
// paths before testManager so they remain available through manager cleanup.
func hookPath(t *testing.T, name, path string) string {
	t.Helper()
	key := "WG_TEST_" + name
	t.Setenv(key, path)
	return `"$` + key + `"`
}

func TestMain(m *testing.M) {
	hooks.MaybeRunSupervisor()
	if os.Getenv("WG_TEST_DENY_MOUNT") == "1" {
		denyTestMounts()
	}
	os.Exit(m.Run())
}

// Namespace creation needs CAP_SYS_ADMIN. Stack this filter on Docker's existing
// policy so tests cannot depend on mount(2) when the host lacks AppArmor.
// TSYNC covers every Go runtime thread and their future children.
func denyTestMounts() {
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}, // syscall number
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_MOUNT, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	tid, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&program)))
	if errno != 0 {
		fmt.Fprintln(os.Stderr, "deny mounts in network tests:", errno)
		os.Exit(1)
	}
	if tid != 0 {
		fmt.Fprintln(os.Stderr, "could not synchronize the mount filter on thread", tid)
		os.Exit(1)
	}
}

func TestRestoreWaitsForCurrentGrants(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-grants"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.Hooks.PostDown = "wg set wg-owner listen-port 51901"
	holder := testManager(t, t.TempDir())
	other := testStartup(t)
	other.Device.ListenPort = 51900
	other.Network.IPv4CIDR = "192.0.2.0/24"
	other.Network.IPv6CIDR = "fd90::/64"
	if _, err := holder.StartTunnel("wg-owner", "wireguard", other); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	s.Device.ListenPort = 51901
	s.Hooks.PostDown = ""
	if _, err := m.PrepareStart(name, "wireguard", true, true, nil, s); !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("PostDown did not block the replacement: %v", err)
	}
	if live, err := m.Status(name); err != nil || live != nil || m.Outcome(name).Next != network.Rebuild {
		t.Fatalf("restored stale grants before SQLite refresh: %+v (%v)", live, err)
	}
	s.Clients = []network.ClientSettings{}
	if err := m.RecoverServing(name, s); err != nil {
		t.Fatal(err)
	}
	if o := m.Outcome(name); o.Generation != network.Restored || !o.Ready || !o.AccessConfirmed || !o.RestartRequired {
		t.Fatalf("restoration with fresh grants = %+v", o)
	}
	if peers := runCommand(t, "wg", "show", name, "peers"); peers != "" {
		t.Fatalf("restored stale key: %s", peers)
	}
	if port := runCommand(t, "wg", "show", name, "listen-port"); port != "51820" {
		t.Fatalf("restored wrong port: %s", port)
	}
}

func TestReplacementAfterPreDownRemovesLink(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	t.Setenv("WG_TEST_DOWN_LOG", filepath.Join(dir, "post"))
	const name = "wg-self-delete"
	m := testManager(t, dir)
	s := testStartup(t)
	s.Hooks.PreDown = "ip link delete dev %i"
	s.Hooks.PostDown = `echo done >> "$WG_TEST_DOWN_LOG"`
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	s.Device.ListenPort++
	s.Hooks = hooks.Commands{}
	if err := replace(m, name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(os.Getenv("WG_TEST_DOWN_LOG")); err != nil || string(data) != "done\n" {
		t.Fatalf("PostDown after link removal: %q, %v", data, err)
	}
	if port := runCommand(t, "wg", "show", name, "listen-port"); port != "51821" {
		t.Fatalf("replacement port = %s", port)
	}
}

func TestReplacementPortOccupiedDuringDownHook(t *testing.T) {
	for _, tc := range []struct {
		phase string
		port  uint16
	}{{"PreDown", 51941}, {"PostDown", 51941}, {"PostDown", 51820}} {
		t.Run(fmt.Sprintf("%s/%d", tc.phase, tc.port), func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-stage-port"
			// A second service in the namespace acquires the proposed port
			// after preflight. Its socket stays bound when the hook exits.
			other := testManager(t, t.TempDir())
			otherConfig := testStartup(t)
			otherConfig.Device.ListenPort = 51940
			otherConfig.Network.IPv4CIDR = "192.0.2.0/24"
			otherConfig.Network.IPv6CIDR = "fd90::/64"
			if _, err := other.StartTunnel("wg-port-owner", "wireguard", otherConfig); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			log := filepath.Join(dir, "hook-runs")
			output := hookPath(t, "HOOK_LOG", log)
			m := testManager(t, dir)
			s := testStartup(t)
			s.Clients = testClients(testKey(t))
			command := fmt.Sprintf("wg set wg-port-owner listen-port %d && echo ran >> %s", tc.port, output)
			if tc.phase == "PreDown" {
				s.Hooks.PreDown = command
			} else {
				s.Hooks.PostDown = command
			}
			original, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			port := s.Device.ListenPort
			s.AddressPlan = strings.Repeat("a", 64)
			s.Network = &network.NetworkSettings{IPv4CIDR: "10.91.0.0/24", IPv6CIDR: "fd08::/64"}
			s.ReplacementClients = append([]network.ClientSettings(nil), s.Clients...)
			s.ReplacementClients[0].IPv4Address = "10.91.0.2"
			s.Device.ListenPort = tc.port
			s.Hooks.PreDown, s.Hooks.PostDown = "", ""
			_, err = m.PrepareStart(name, "wireguard", true, true, nil, s)
			generation, next := network.Retained, network.Maintain
			if tc.phase == "PostDown" {
				generation = network.Restored
				if port == tc.port {
					generation, next = network.Absent, network.Recover
				}
			}
			if !errors.Is(err, syscall.EADDRINUSE) {
				t.Fatalf("port acquired during %s: %v", tc.phase, err)
			}
			operation := network.Operation("prepare")
			if generation == network.Restored {
				if o := m.Outcome(name); !o.RestorePending || o.Generation != network.Absent || o.Next != network.Rebuild {
					t.Fatalf("unexpected recovery request: %+v", o)
				}
				if err := m.RecoverServing(name, s); err != nil {
					t.Fatal(err)
				}
				operation = "rebuild"
			}
			if o := m.Outcome(name); o.Operation != operation || o.Generation != generation ||
				o.Ready != (generation == network.Restored) || !o.AccessConfirmed || o.SyncPending || !o.RestartRequired || o.InspectionHold || o.Next != next {
				t.Fatalf("outcome after %s acquired %d = %+v", tc.phase, tc.port, o)
			}
			if plan, planErr := m.StartedPlan(name); planErr != nil || plan != nil {
				t.Fatalf("rejected restart confirmed proposed addresses: %+v (%v)", plan, planErr)
			}
			if port == tc.port {
				if errors.Is(err, network.ErrRestartRejected) {
					t.Fatal("reported that the old tunnel still served its occupied port")
				}
				if err := network.CheckListenPort(name, tc.port); !errors.Is(err, syscall.EADDRINUSE) {
					t.Fatalf("port before client renumbering: %v", err)
				}
				return
			}
			if generation == network.Retained && !errors.Is(err, network.ErrRestartRejected) {
				t.Fatalf("did not retain the previous settings: %v", err)
			}
			current, err := m.Status(name)
			if err != nil || current == nil || !current.Up || !current.Owned || (tc.phase == "PreDown") != (current.Index == original.Index) || m.Ready(t.Context(), name) != (tc.phase == "PostDown") {
				t.Fatalf("serving generation after rejected restart: %+v (%v)", current, err)
			}
			if got := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(got, "10.8.0.2/32") || strings.Contains(got, "10.91.0.2/32") {
				t.Fatalf("wrong serving addresses: %s", got)
			}
			if got := runCommand(t, "wg", "show", name, "listen-port"); got != strconv.Itoa(int(port)) {
				t.Fatalf("serving port = %s, want %d", got, port)
			}
			if got := runCommand(t, "wg", "show", name, "peers"); got != s.Clients[0].PublicKey {
				t.Fatal("serving peer was lost")
			}
			if data, err := os.ReadFile(log); err != nil || string(data) != "ran\n" {
				t.Fatalf("completed hook = %q (%v)", data, err)
			}
			if _, err := m.PrepareStart(name, "wireguard", true, true, nil, s); !errors.Is(err, syscall.EADDRINUSE) {
				t.Fatal("second rejection:", err)
			}
			if o := m.Outcome(name); o.Generation != network.Retained || o.Ready != (tc.phase == "PostDown") || o.Next != network.Maintain {
				t.Fatalf("second rejection = %+v", o)
			}
			runCommand(t, "wg", "set", "wg-port-owner", "listen-port", "0")
			if err := replace(m, name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			if o := m.Outcome(name); o.Operation != "activate" || o.Generation != network.Started ||
				!o.Ready || o.RestartRequired || o.SyncPending || o.Next != network.Maintain {
				t.Fatalf("corrected retry = %+v", o)
			}
			if data, err := os.ReadFile(log); err != nil || string(data) != "ran\n" {
				t.Fatalf("retry replayed %s: %q (%v)", tc.phase, data, err)
			}
			if plan, err := m.StartedPlan(name); err != nil || plan == nil || !plan.Managed || plan.AddressPlan != s.AddressPlan {
				t.Fatalf("retry plan: %+v (%v)", plan, err)
			}
			if got := runCommand(t, "wg", "show", name, "allowed-ips"); !strings.Contains(got, "10.91.0.2/32") {
				t.Fatalf("retry addresses: %s", got)
			}
			if got := runCommand(t, "wg", "show", name, "listen-port"); got != strconv.Itoa(int(tc.port)) {
				t.Fatalf("replacement port = %s, want %d", got, tc.port)
			}
		})
	}
}

func TestColdStartUsesExpandedUpHooks(t *testing.T) {
	enterNetworkNamespace(t)
	const name = "wg-cold-hooks"
	m := testManager(t, t.TempDir())
	s := testStartup(t)
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{Port: int(s.Device.ListenPort)})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, listener)
	s.Hooks.PreUp = "{{mtu}}"
	if err := m.CheckStart(name, "wireguard", nil, s); !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("occupied port with empty expanded PreUp: %v", err)
	}
	s.Hooks.PreUp = "true"
	if err := m.CheckStart(name, "wireguard", nil, s); err != nil {
		t.Fatalf("PreUp can free the port: %v", err)
	}
	s.Device.ListenPort++
	// Keep the selected userspace driver available while Bash is absent.
	if binary, err := exec.LookPath("wireguard-go"); err == nil {
		t.Setenv("WG_QUICK_USERSPACE_IMPLEMENTATION", binary)
	}
	t.Setenv("PATH", t.TempDir())
	for _, commands := range []hooks.Commands{{PreUp: "true"}, {PostUp: "true"}} {
		s.Hooks = commands
		if err := m.CheckStart(name, "wireguard", nil, s); err == nil || !strings.Contains(err.Error(), "bash") {
			t.Fatalf("startup hooks %+v with missing interpreter: %v", commands, err)
		}
	}
	s.Hooks = hooks.Commands{PreUp: "{{mtu}}", PostUp: "{{mtu}}", PreDown: "true", PostDown: "true"}
	if err := m.CheckStart(name, "wireguard", nil, s); err != nil {
		t.Fatalf("only down hooks require Bash: %v", err)
	}
}

func TestRestartRequiresHookShell(t *testing.T) {
	for _, currentHook := range []bool{false, true} {
		t.Run(fmt.Sprintf("servingPostDown=%t", currentHook), func(t *testing.T) {
			enterNetworkNamespace(t)
			m := testManager(t, t.TempDir())
			s := testStartup(t)
			if currentHook {
				s.Hooks.PostDown = "true"
			}
			const name = "wg-shell-check"
			link, err := m.StartTunnel(name, "wireguard", s)
			if err != nil {
				t.Fatal(err)
			}
			if !currentHook {
				s.Hooks.PreUp = "true"
			}
			if _, err := m.PrepareRestart(name, nil, s); err != nil {
				t.Fatal(err)
			}
			// Keep the daemon available on userspace-only hosts.
			dir := t.TempDir()
			if binary, err := exec.LookPath("wireguard-go"); err == nil {
				if err := os.Symlink(binary, filepath.Join(dir, "wireguard-go")); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", dir)
			if err := m.Recover(name, true); !errors.Is(err, network.ErrRestartRejected) || !strings.Contains(err.Error(), "bash") {
				t.Fatalf("recovery with missing hook interpreter: %v", err)
			}
			if _, err := m.PrepareRestart(name, nil, s); err == nil || !strings.Contains(err.Error(), "bash") {
				t.Fatalf("preparing restart with missing hook interpreter: %v", err)
			}
			if live, err := m.Status(name); err != nil || live == nil || live.Index != link.Index || !m.Ready(t.Context(), name) {
				t.Fatalf("serving link after refused restart: %+v (%v)", live, err)
			}
			if !currentHook {
				s.Hooks.PreUp = ""
				if _, err := m.PrepareRestart(name, nil, s); err != nil {
					t.Fatalf("restart with no hooks: %v", err)
				}
			}
		})
	}
}

func TestHookSupervisorReportsMissingShell(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	j, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	err = (hooks.Environment{}).Run(t.Context(), "PostDown", "echo private-hook-value", "wg0", dir, j)
	if !errors.Is(err, hooks.ErrNotStarted) || strings.Contains(err.Error(), "private-hook-value") {
		t.Fatalf("expected a safe-to-retry launch failure, got %v", err)
	}
}

func TestHookProcessArguments(t *testing.T) {
	dir := t.TempDir()
	journal, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()

	const marker = "wg-easy-private-hook-marker"
	script := `: ` + marker + `
[[ $0 == bash && $# == 0 && /dev/stdin -ef /dev/null ]] || exit 1
if read -r line; then exit 1; fi
cat "/proc/$$/cmdline" > "$CONFIG_FILE.shell"
cat "/proc/$PPID/cmdline" > "$CONFIG_FILE.supervisor"
exit 7`
	err = (hooks.Environment{}).Run(t.Context(), "PreUp", script, "wg0", dir, journal)
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 7 {
		t.Fatalf("hook exit status: %v", err)
	}
	for _, process := range []string{"shell", "supervisor"} {
		args, err := os.ReadFile(filepath.Join(dir, "wg0.conf."+process))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(args), marker) {
			t.Errorf("%s exposed the hook in its process arguments", process)
		}
	}
}

func TestInterruptedServerHook(t *testing.T) {
	if phase := os.Getenv("WG_TEST_CRASH_HOOK"); phase != "" {
		// Each child is a real manager generation. Bash kills it after writing
		// evidence of its side effect, before it can commit the hook outcome.
		runtime.LockOSThread()
		t.Setenv("WG_TEST_MANAGER", strconv.Itoa(os.Getpid()))
		cmd := func(hook string) string {
			body := "echo " + hook + ` >> "${CONFIG_FILE%/*}/effects"`
			if hook == phase {
				body += `; test -s "${CONFIG_FILE%/*}/.wg-easy/failed-post-up" || exit 1`
				// Leave Bash waiting on a separate foreground process when Go dies.
				body += `; set -m; sh -c 'echo $$ > "$WG_TEST_LOG.child"; kill -KILL "$WG_TEST_MANAGER"; exec sleep 60'; :`
			}
			return body
		}
		m := network.NewManager(filepath.Dir(os.Getenv("WG_TEST_LOG")))
		s := testStartup(t)
		s.Hooks = hooks.Commands{
			PreUp: cmd("PreUp"), PostUp: cmd("PostUp"), PreDown: cmd("PreDown"), PostDown: cmd("PostDown"),
		}
		if _, err := m.StartTunnel("wg-hook", "wireguard", s); err != nil {
			t.Fatal(err)
		}
		t.Fatal("expected hook to kill the manager during teardown:", m.Close())
	}
	for _, tc := range []struct{ phase, want string }{
		{"PreUp", "PreUp\n"},
		{"PostUp", "PreUp\nPostUp\n"},
		{"PreDown", "PreUp\nPostUp\nPreDown\nPostDown\n"},
		{"PostDown", "PreUp\nPostUp\nPreDown\nPostDown\n"},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			enterNetworkNamespace(t)
			dir := t.TempDir()
			log := filepath.Join(dir, "effects")
			// A supervisor still reaping children inherits stderr. A pipe
			// would make Wait depend on that supervisor exiting too.
			output, err := os.CreateTemp(dir, "manager-output-*")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInterruptedServerHook$")
			child.Env = append(os.Environ(), "WG_TEST_CRASH_HOOK="+tc.phase, "WG_TEST_LOG="+log)
			child.Stdout, child.Stderr = output, output
			err = child.Run()
			closeTestResource(t, output)
			var exit *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				data, _ := os.ReadFile(output.Name())
				t.Fatalf("expected hook to kill the manager, got %v (%v): %s", err, ctx.Err(), data)
			}
			m := testManager(t, dir)
			defer m.BeginSession(ctx)()
			// The parent-death signal also kills the userspace daemon.
			// Wait for its TUN descriptor to close before recovering the
			// journal. A kernel interface must be recovered by the manager.
			deadline := time.Now().Add(time.Second)
			for {
				link, err := m.Status("wg-hook")
				if err != nil {
					t.Fatal(err)
				}
				if link == nil || link.Kind != "tuntap" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("userspace daemon retained its TUN after manager death")
				}
				time.Sleep(5 * time.Millisecond)
			}
			// The saved name can also change between processes.
			for range 2 {
				if err := m.Recover("wg-new", false); !errors.Is(err, network.ErrHookHold) || !strings.Contains(err.Error(), tc.phase+" outcome unknown") {
					t.Fatalf("expected inspection hold for %s: %v", tc.phase, err)
				}
				if s, err := m.Status("wg-hook"); err != nil || s != nil {
					t.Fatalf("held interface is still present: %+v, %v", s, err)
				}
			}
			childPID, err := os.ReadFile(log + ".child")
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(childPID)))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(pid, 0); err != syscall.ESRCH || ctx.Err() != nil {
				t.Fatalf("interrupted hook child %d after recovery: %v (deadline: %v)", pid, err, ctx.Err())
			}
			if _, err := m.StartTunnel("wg-hook", "wireguard", testStartup(t)); err == nil {
				t.Fatal("startup bypassed the hold")
			}
			marker := filepath.Join(dir, ".wg-easy", "failed-post-up")
			data, err := os.ReadFile(marker)
			var legacy struct{ Name, Generation, FailedDownHook string }
			if err != nil || json.Unmarshal(data, &legacy) != nil || legacy.Name != "wg-hook" ||
				!regexp.MustCompile(`^wg-easy-[a-f0-9-]{36}$`).MatchString(legacy.Generation) {
				t.Fatalf("missing Node-compatible hold for %s: %s (%v)", tc.phase, data, err)
			}
			if strings.HasSuffix(tc.phase, "Down") && legacy.FailedDownHook != tc.phase {
				t.Fatalf("rollback would lose the failed down hook: %s", data)
			}
			if err := m.Recover("wg-new", true); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("acknowledged hold left a rollback marker: %v", err)
			}
			if _, err := m.StartTunnel("wg-hook", "wireguard", testStartup(t)); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(log)
			if err != nil || string(got) != tc.want {
				t.Fatalf("effects = %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}

func TestRetireForeignPostDownWithoutConfig(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	const name = "wg-old"
	const hook = `echo replayed >> "$CONFIG_FILE.log"`
	withTestJournal(t, dir, func(j *state.HookJournal) {
		r := &state.HookRecord{Name: name, Index: 42, LinkGroup: 17, Namespace: "previous namespace", PostDown: hook}
		if err := j.Save(r, state.HookPostDown); err != nil {
			t.Fatal(err)
		}
	})
	m := testManager(t, dir)
	// An unsafe export must never be treated as a missing one.
	export := filepath.Join(dir, name+".conf")
	if err := os.Symlink("missing", export); err != nil {
		t.Fatal(err)
	}
	if err := m.Recover(name, true); !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("unsafe export accepted for retirement: %v", err)
	}
	if err := os.Remove(export); err != nil {
		t.Fatal(err)
	}
	// The first attempt retires the instructions but preserves the hold
	// for the interrupted hook. Acknowledgement can then clear the hold.
	if err := m.Recover(name, true); !errors.Is(err, network.ErrHookHold) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retiring interrupted PostDown: %v", err)
	}
	archives, err := filepath.Glob(filepath.Join(dir, ".wg-easy", "retired-wg-easy-*"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("expected only the archived record, got %v (%v)", archives, err)
	}
	var record struct {
		state.HookRecord
		ConfigMissing bool
	}
	before, err := os.ReadFile(archives[0])
	if err != nil || json.Unmarshal(before, &record) != nil || record.Phase != state.HookPostDown || record.PostDown != hook || !record.ConfigMissing {
		t.Fatalf("retired instructions: %s (%v)", before, err)
	}
	if err := m.Recover(name, true); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(archives[0]); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("acknowledgement changed the retired instructions: %s (%v)", after, err)
	}
	if _, err := os.Stat(export + ".log"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected replay of foreign PostDown: %v", err)
	}
}

func TestRecoveryKeepsOtherNamespaceRecord(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(fmt.Sprintf("staged=%t", staged), func(t *testing.T) {
			enterNetworkNamespace(t)
			dir := t.TempDir()
			const name = "wg-old"
			const downConfig = "[Interface]\nListenPort = 51821\n"
			withTestJournal(t, dir, func(j *state.HookJournal) {
				r := &state.HookRecord{Name: name, Index: 42, LinkGroup: 17, Namespace: "previous namespace", Filtering: true, FilterID: 47, PostDown: "exit 1"}
				public := downConfig
				if staged {
					public = "replacement config"
					if err := j.WriteDownConfig(name, downConfig); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(dir, name+".conf"), []byte(public), 0600); err != nil {
					t.Fatal(err)
				}
				if err := j.Save(r, state.HookReady); err != nil {
					t.Fatal(err)
				}
			})
			record := filepath.Join(dir, ".wg-easy", "go-hooks-"+name)
			before, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			runCommand(t, "ip", "link", "add", name, "type", "dummy")
			dummy := runCommand(t, "ip", "-o", "link", "show", "dev", name)
			m := testManager(t, dir)
			if err := m.Recover("wg-new", false); err == nil || !strings.Contains(err.Error(), "previous namespace") {
				t.Fatalf("automatic recovery discarded the other namespace: %v", err)
			}
			if after, err := os.ReadFile(record); err != nil || string(after) != string(before) {
				t.Fatalf("automatic recovery changed pending teardown: %s (%v)", after, err)
			}
			if err := m.Recover(name, true); !errors.Is(err, network.ErrForeignLink) {
				t.Fatalf("manual restart accepted a collision on the requested name: %v", err)
			}
			if err := m.Recover("wg-new", true); err != nil {
				t.Fatal(err)
			}
			if after := runCommand(t, "ip", "-o", "link", "show", "dev", name); after != dummy {
				t.Fatalf("retirement changed the local interface: %s", after)
			}
			runCommand(t, "ip", "link", "del", name)
			if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("acknowledged recovery kept the record: %v", err)
			}
			archives, err := filepath.Glob(filepath.Join(dir, ".wg-easy", "retired-wg-easy-*.conf"))
			if err != nil || len(archives) != 1 {
				t.Fatalf("retired records: %v (%v)", archives, err)
			}
			if data, err := os.ReadFile(archives[0]); err != nil || string(data) != downConfig {
				t.Fatalf("original teardown config was lost: %s (%v)", data, err)
			}
			if data, err := os.ReadFile(strings.TrimSuffix(archives[0], ".conf")); err != nil || string(data) != string(before) {
				t.Fatalf("original teardown instructions were lost: %s (%v)", data, err)
			}
			marker := filepath.Join(dir, ".wg-easy", "failed-post-up")
			readMarker := func() (generation string, retired bool) {
				t.Helper()
				var r struct {
					Name, Generation string
					Retired          bool
				}
				data, err := os.ReadFile(marker)
				if err != nil || json.Unmarshal(data, &r) != nil || r.Name != name {
					t.Fatalf("unreadable rollback marker: %s (%v)", data, err)
				}
				return r.Generation, r.Retired
			}
			oldGeneration, retired := readMarker()
			if !retired || filepath.Base(archives[0]) != "retired-"+oldGeneration+".conf" {
				t.Fatal("retirement cleared the rollback hold")
			}
			// A volume from the preceding Go version can already have an
			// archive with no marker. Repair it even on a hookless recovery.
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			if err := m.Recover("wg-new", false); err != nil {
				t.Fatal(err)
			}
			if gen, retired := readMarker(); !retired || gen != oldGeneration {
				t.Fatal("existing archive did not regain its rollback hold")
			}
			// A new generation can use the same name. Node must see its marker
			// while it runs and the retired marker again after a clean stop.
			s := testStartup(t)
			s.Hooks.PreDown = "true"
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			if gen, retired := readMarker(); retired || gen == oldGeneration {
				t.Fatal("active generation did not publish its own marker")
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			if gen, retired := readMarker(); !retired || gen != oldGeneration {
				t.Fatal("clean stop lost the retired generation's rollback hold")
			}
			for _, file := range []string{archives[0], strings.TrimSuffix(archives[0], ".conf")} {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.Recover(name, true); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("cleaned archive still holds rollback: %v", err)
			}
		})
	}
}

func breakHookInterpreter(t *testing.T, dir string) func() {
	t.Helper()
	path := os.Getenv("PATH")
	if err := os.WriteFile(filepath.Join(dir, "bash"), []byte("invalid executable"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+path)
	return func() { t.Setenv("PATH", path) }
}

func TestUnstartedDownHooksRunInNextSession(t *testing.T) {
	for _, phase := range []string{"PreDown", "PostDown"} {
		t.Run(phase, func(t *testing.T) {
			enterNetworkNamespace(t)
			dir := t.TempDir()
			m := testManager(t, dir)
			const name = "wg-pending"
			s := testStartup(t)
			command := `echo cleanup >> "$CONFIG_FILE.log"`
			if phase == "PreDown" {
				s.Hooks.PreDown = command
			} else {
				s.Hooks.PostDown = command
			}
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			// Even PostDown's cleanup grace cannot launch a missing interpreter.
			restore := breakHookInterpreter(t, dir)
			if err := m.Recover(name, false); !errors.Is(err, hooks.ErrNotStarted) {
				t.Fatalf("expected pending %s: %v", phase, err)
			}
			data, err := os.ReadFile(filepath.Join(dir, ".wg-easy", "go-hooks-"+name))
			var record state.HookRecord
			if err != nil || json.Unmarshal(data, &record) != nil || record.Failed != "" ||
				(phase == "PreDown" && (record.Phase != state.HookReady || record.PreDown != command)) ||
				(phase == "PostDown" && (record.Phase != state.HookDeleting || record.PostDown != command)) {
				t.Fatalf("lost unstarted %s: %s (%v)", phase, data, err)
			}
			err = m.Close()
			if !errors.Is(err, hooks.ErrNotStarted) {
				t.Fatalf("close with pending %s: %v", phase, err)
			}
			restore()
			fresh := testManager(t, dir)
			for range 2 {
				if err := fresh.Recover(name, false); err != nil {
					t.Fatal(err)
				}
			}
			if data, err := os.ReadFile(filepath.Join(dir, name+".conf.log")); err != nil || string(data) != "cleanup\n" {
				t.Fatalf("%s effects: %q, %v", phase, data, err)
			}
		})
	}
}

type slowPollReply struct{ bytes.Buffer }

func (w *slowPollReply) Write(p []byte) (int, error) {
	time.Sleep(2 * time.Second)
	return w.Buffer.Write(p)
}

func TestCloseBoundsShutdownHooks(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-deadline"
	s := testStartup(t)
	s.Hooks.PostDown = `echo $$ > "$CONFIG_FILE.pid"; exec sleep 30`
	network.StartPublishedForTest(t, m, name, "wireguard", s)
	// Deliver a responsive final poll together with EOF. The time spent
	// draining its reply must come out of the same eight seconds as PostDown.
	input := io.NopCloser(strings.NewReader(`{"id":1,"method":"tunnel.ready","params":{"name":"wg-deadline"}}`))
	var reply slowPollReply
	start := time.Now()
	if err := api.Serve(input, &reply, m); err != nil {
		t.Fatal(err)
	}
	var poll struct{ Result bool }
	if err := json.Unmarshal(reply.Bytes(), &poll); err != nil || !poll.Result {
		t.Fatalf("final readiness poll: %s (%v)", reply.Bytes(), err)
	}
	if err := m.Close(); !errors.Is(err, network.ErrHookHold) || time.Since(start) > 9*time.Second {
		t.Fatalf("shutdown took %v; inspection hold: %v", time.Since(start), err)
	}
	data, err := os.ReadFile(filepath.Join(dir, name+".conf.pid"))
	if err != nil {
		t.Fatal(err)
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err != nil || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		t.Fatal("shutdown hook survived the deadline")
	}
	fresh := testManager(t, dir)
	if err := fresh.Recover(name, false); !errors.Is(err, network.ErrHookHold) {
		t.Fatalf("fresh manager did not acquire the lease and report the hold: %v", err)
	}
	if err := fresh.Recover(name, true); err != nil {
		t.Fatal(err)
	}
}

func TestSessionEndInterruptsActiveDownHook(t *testing.T) {
	for _, brokenOutput := range []bool{false, true} {
		t.Run(fmt.Sprintf("brokenOutput=%t", brokenOutput), func(t *testing.T) {
			enterNetworkNamespace(t)
			dir := t.TempDir()
			m := testManager(t, dir)
			s := testStartup(t)
			s.Hooks.PreDown = `echo $$ > "$CONFIG_FILE.pid"; exec sleep 15`
			const name = "wg-session"
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			input, sender := io.Pipe()
			defer sender.Close()
			var replies bytes.Buffer
			var output io.Writer = &replies
			if brokenOutput {
				reader, writer := io.Pipe()
				reader.Close()
				defer writer.Close()
				output = writer
			}
			pidFile := filepath.Join(dir, name+".conf.pid")
			sent := make(chan error, 1)
			go func() {
				if _, err := fmt.Fprintln(sender, `{"id":1,"method":"tunnel.reconcile","params":{"name":"wg-session","intent":"boot"}}`); err != nil {
					sent <- err
					return
				}
				deadline := time.Now().Add(5 * time.Second)
				for {
					if data, _ := os.ReadFile(pidFile); len(data) > 0 {
						break
					}
					if time.Now().After(deadline) {
						sender.Close()
						sent <- errors.New("down hook did not start")
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
				if brokenOutput {
					_, err := fmt.Fprintln(sender, `{"id":2,"method":"tunnel.peerStats","params":{"name":"wg-session"}}`)
					sent <- err
				} else {
					// Queue a manual acknowledgement behind the active command.
					// Disconnecting must not let it clear the resulting hold.
					_, err := fmt.Fprintln(sender, `{"id":2,"method":"tunnel.reconcile","params":{"name":"wg-session","intent":"restart"}}`)
					sent <- errors.Join(err, sender.Close())
				}
			}()
			start := time.Now()
			err := api.Serve(input, output, m)
			if sendErr := <-sent; sendErr != nil {
				t.Fatal(sendErr)
			}
			if brokenOutput && !errors.Is(err, io.ErrClosedPipe) || !brokenOutput && err != nil {
				t.Fatal("session exit:", err)
			}
			if time.Since(start) >= 12*time.Second {
				t.Fatal("waited for the blocked hook")
			}
			data, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				t.Fatalf("hook process %q survived", data)
			}
			if got, err := m.Status(name); err != nil || got != nil {
				t.Fatalf("tunnel survived session: %+v, %v", got, err)
			}
			if !brokenOutput {
				decoder := json.NewDecoder(&replies)
				// Closing admission and interrupting the active hook race.
				// Match each outcome by request ID in either completion order.
				pending := map[int]bool{1: true, 2: true}
				for len(pending) > 0 {
					var reply struct {
						ID      int
						Status  int
						Outcome *network.Outcome
					}
					if err := decoder.Decode(&reply); err != nil || !pending[reply.ID] || reply.Status != 503 || reply.Outcome == nil {
						t.Fatalf("unexpected shutdown reply: %+v, %v", reply, err)
					}
					delete(pending, reply.ID)
					o := reply.Outcome
					if reply.ID == 2 && (o.Intent != "restart" || o.Generation != network.Unknown || o.AccessConfirmed || o.Ready || o.Next != network.Recover) {
						t.Fatalf("queued recovery claimed effects: %+v", o)
					}
					if reply.ID == 1 && (o.Operation != "recover" || !o.InspectionHold || o.Next != network.Hold) {
						t.Fatalf("interrupted recovery lost the inspection hold: %+v", o)
					}
				}
				if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
					t.Fatalf("extra shutdown reply: %v", err)
				}
			}
			if err := m.Close(); !errors.Is(err, network.ErrHookHold) || !strings.Contains(err.Error(), "PreDown") {
				t.Fatalf("Close lost the interrupted PreDown hold: %v", err)
			}
			fresh := testManager(t, dir)
			if err := fresh.Recover(name, false); !errors.Is(err, network.ErrHookHold) {
				t.Fatalf("automatic recovery lost the interrupted command: %v", err)
			}
			if err := fresh.Recover(name, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestKilledHookShellReapsForegroundCommand(t *testing.T) {
	dir := t.TempDir()
	journal, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	script := `set -m; sh -c 'sleep 60 & echo $! > "$CONFIG_FILE.grandchild"; echo $$ > "$CONFIG_FILE.child"; kill -KILL "$PPID"; wait'; :`
	if err := (hooks.Environment{}).Run(t.Context(), "PreUp", script, "wg0", dir, journal); err == nil {
		t.Fatal("expected the killed shell to fail")
	}
	for _, name := range []string{"child", "grandchild"} {
		data, err := os.ReadFile(filepath.Join(dir, "wg0.conf."+name))
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
			t.Errorf("%s still exists after the journal was released: %v", name, err)
		}
	}
}

func TestHookBackgroundJobFollowsShellOutcome(t *testing.T) {
	for _, status := range []int{0, 7} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			dir := t.TempDir()
			journal, err := os.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer journal.Close()
			script := fmt.Sprintf(`set -m; sleep 60 & echo $! > "$CONFIG_FILE.pid"; exit %d`, status)
			env := hooks.Environment{}
			err = env.Run(t.Context(), "PostUp", script, "wg0", dir, journal)
			if status == 0 && err != nil {
				t.Fatal(err)
			}
			if status != 0 {
				if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != status {
					t.Fatalf("hook exit status: %v", err)
				}
			}
			data, err := os.ReadFile(filepath.Join(dir, "wg0.conf.pid"))
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal(err)
			}
			err = syscall.Kill(pid, 0)
			if err == nil {
				t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			}
			if status == 0 && err != nil || status != 0 && err != syscall.ESRCH {
				t.Fatalf("background process after exit %d: %v", status, err)
			}
			if err := env.Run(t.Context(), "PreDown", ":", "wg0", dir, journal); err != nil {
				t.Fatalf("run next hook: %v", err)
			}
		})
	}
}

func TestLostSupervisorBlocksTeardown(t *testing.T) {
	for _, kind := range []string{"wireguard", "amneziawg"} {
		t.Run(kind, func(t *testing.T) { testLostSupervisorBlocksTeardown(t, kind) })
	}
}

func testLostSupervisorBlocksTeardown(t *testing.T, kind string) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-orphan"
	s := testStartup(t)
	s.Clients = testClients(testKey(t))
	s.Hooks.PreDown = `echo $$ > "$CONFIG_FILE.pid"; kill -KILL "$PPID"; exec sleep 60`
	s.Hooks.PostDown = `echo cleaned >> "$CONFIG_FILE.log"`
	if _, err := m.StartTunnel(name, kind, s); err != nil {
		t.Fatal(err)
	}
	control, err := m.WireGuardControl(name)
	if err != nil {
		t.Fatal(err)
	}
	// The fixture deliberately outlives its supervisor. Clean it up even
	// when a containment assertion fails before the explicit kill.
	killOrphan := sync.OnceValue(func() error {
		data, err := os.ReadFile(filepath.Join(dir, name+".conf.pid"))
		if err != nil {
			return err
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || pid <= 1 {
			return fmt.Errorf("invalid orphan PID %q", data)
		}
		return syscall.Kill(pid, syscall.SIGKILL)
	})
	t.Cleanup(func() {
		if err := killOrphan(); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ESRCH) {
			t.Error(err)
		}
	})
	if err := m.Stop(name); !errors.Is(err, hooks.ErrUnconfirmedGroup) {
		t.Fatalf("expected supervisor inspection hold: %v", err)
	}
	if link, err := m.Status(name); err != nil {
		t.Fatal(err)
	} else if control.Userspace {
		if link != nil {
			t.Fatal("held userspace generation remained present")
		}
	} else {
		if link == nil || link.Up {
			t.Fatalf("expected a suspended kernel generation: %+v", link)
		}
		tool := "wg"
		if kind == "amneziawg" {
			tool = "awg"
		}
		if peers := strings.TrimSpace(runCommand(t, tool, "show", name, "peers")); peers != "" {
			t.Fatal("held kernel generation retained peer access")
		}
	}
	if err := m.Close(); !errors.Is(err, hooks.ErrUnconfirmedGroup) {
		t.Fatalf("close lost the hold: %v", err)
	}
	m = testManager(t, dir)
	for _, manual := range []bool{false, true} {
		// Model an old manager that died before it could suspend the link.
		if !control.Userspace {
			runCommand(t, "ip", "link", "set", name, "up")
		}
		if err := m.Recover(name, manual); !errors.Is(err, hooks.ErrUnconfirmedGroup) {
			t.Fatalf("expected supervisor inspection hold: %v", err)
		}
		if link, err := m.Status(name); err != nil || (link == nil) != control.Userspace || (link != nil && link.Up) {
			t.Fatalf("unexpected held generation after recovery: %v %v", link, err)
		}
		if _, err := os.Stat(filepath.Join(dir, name+".conf.log")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("PostDown ran: %v", err)
		}
	}
	if err := killOrphan(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err = m.Recover(name, true)
		if !errors.Is(err, hooks.ErrUnconfirmedGroup) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !errors.Is(err, network.ErrHookHold) {
		t.Fatalf("expected interrupted PreDown inspection: %v", err)
	}
	if err := m.Recover(name, true); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, name+".conf.log")); err != nil || string(got) != "cleaned\n" {
		t.Fatalf("PostDown after acknowledgement: %q, %v", got, err)
	}
}

func TestUnstartedUpHooksAllowAutomaticRecovery(t *testing.T) {
	for _, phase := range []string{"PreUp", "PostUp"} {
		t.Run(phase, func(t *testing.T) {
			enterNetworkNamespace(t)
			dir := t.TempDir()
			m := testManager(t, dir)
			s := testStartup(t)
			command := `echo started >> "$CONFIG_FILE.log"`
			if phase == "PreUp" {
				s.Hooks.PreUp = command
			} else {
				s.Hooks.PostUp = command
			}
			s.Hooks.PreDown = `echo cleanup >> "$CONFIG_FILE.log"`
			s.Hooks.PostDown = s.Hooks.PreDown
			const name = "wg-pending"
			path := os.Getenv("PATH")
			// Only Bash should fail to launch. A userspace tunnel still needs its driver.
			if err := os.WriteFile(filepath.Join(dir, "bash"), []byte("invalid executable"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+":"+path)
			if _, err := m.StartTunnel(name, "wireguard", s); !errors.Is(err, hooks.ErrNotStarted) || errors.Is(err, network.ErrHookHold) {
				t.Fatalf("expected a safe-to-retry launch failure: %v", err)
			}
			t.Setenv("PATH", path)
			if err := m.Recover(name, false); err != nil {
				t.Fatal(err)
			}
			if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, name+".conf.log")); err != nil || string(got) != "started\n" {
				t.Fatalf("hook effects: %q (%v)", got, err)
			}
		})
	}
}

func TestFailedPreUpRequiresInspection(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	s := testStartup(t)
	s.Hooks.PreUp = `echo partial >> "$CONFIG_FILE.log"; exit 1`
	const name = "wg-partial"
	if _, err := m.StartTunnel(name, "wireguard", s); !errors.Is(err, network.ErrHookHold) {
		t.Fatalf("failed PreUp did not hold startup: %v", err)
	}
	if err := m.Recover(name, false); !errors.Is(err, network.ErrHookHold) || !strings.Contains(err.Error(), "PreUp failed") {
		t.Fatalf("automatic recovery lost the known PreUp failure: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, name+".conf.log")); err != nil || string(got) != "partial\n" {
		t.Fatalf("PreUp effects: %q (%v)", got, err)
	}
	if err := m.Recover(name, true); err != nil {
		t.Fatal(err)
	}
}

func TestStartupFailureAfterPreUpRequiresInspection(t *testing.T) {
	for _, failure := range []string{"occupied port", "unstarted PostUp"} {
		t.Run(failure, func(t *testing.T) {
			enterNetworkNamespace(t)
			dir := t.TempDir()
			m := testManager(t, dir)
			const name = "wg-after-pre"
			s := testStartup(t)
			s.Hooks = hooks.Commands{
				PreUp:    `echo PreUp >> "$CONFIG_FILE.log"`,
				PostUp:   `echo PostUp >> "$CONFIG_FILE.log"`,
				PreDown:  `echo PreDown >> "$CONFIG_FILE.log"`,
				PostDown: `echo PostDown >> "$CONFIG_FILE.log"`,
			}
			if failure == "occupied port" {
				listener, err := net.ListenUDP("udp4", &net.UDPAddr{Port: 51821})
				if err != nil {
					t.Fatal(err)
				}
				defer closeTestResource(t, listener)
				s.Device.ListenPort = 51821
			} else {
				s.Hooks.PostUp += "\x00"
			}
			if _, err := m.StartTunnel(name, "wireguard", s); !errors.Is(err, network.ErrHookHold) || !strings.Contains(err.Error(), "startup after PreUp") {
				t.Fatalf("expected inspection of completed PreUp: %v", err)
			}
			if link, err := m.Status(name); err != nil || link != nil {
				t.Fatalf("incomplete tunnel survived: %+v (%v)", link, err)
			}
			if err := m.Recover(name, false); !errors.Is(err, network.ErrHookHold) {
				t.Fatalf("automatic recovery bypassed inspection: %v", err)
			}
			if _, err := m.StartTunnel(name, "wireguard", s); !errors.Is(err, network.ErrHookHold) {
				t.Fatalf("startup bypassed inspection: %v", err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, name+".conf.log")); err != nil || string(got) != "PreUp\n" {
				t.Fatalf("hook effects before acknowledgement: %q (%v)", got, err)
			}
			if err := m.Recover(name, true); err != nil {
				t.Fatal(err)
			}
			if _, err := m.StartTunnel(name, "wireguard", testStartup(t)); err != nil {
				t.Fatalf("corrected startup after acknowledgement: %v", err)
			}
		})
	}
}

func TestInvalidSavedHookRecovery(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name, invalid = "wg-invalid", "true\x00false"
	s := testStartup(t)
	s.Hooks.PostUp = invalid
	if _, err := m.StartTunnel(name, "wireguard", s); !errors.Is(err, hooks.ErrInvalidCommand) || errors.Is(err, network.ErrHookHold) {
		t.Fatalf("invalid PostUp required manual recovery: %v", err)
	}
	if err := m.Recover(name, false); err != nil {
		t.Fatal(err)
	}
	s.Hooks = hooks.Commands{PreDown: invalid, PostDown: invalid}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(name); !errors.Is(err, network.ErrHookHold) || !strings.Contains(err.Error(), "PreDown and PostDown") {
		t.Fatalf("invalid recorded down hooks should require inspection: %v", err)
	}
	if err := m.Recover(name, false, testKey(t).PublicKey().String()); !errors.Is(err, network.ErrHookHold) {
		t.Fatalf("revocation acknowledged the hold: %v", err)
	}
	if o := m.Outcome(name); !o.AccessConfirmed || o.Generation != network.Absent || o.Next != network.Hold {
		t.Fatalf("completed teardown did not confirm access removal: %+v", o)
	}
	if err := m.Recover(name, true); err != nil {
		t.Fatal(err)
	}
	s.Hooks = hooks.Commands{}
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	s.Hooks.PreUp = invalid
	if _, err := m.PrepareRestart(name, nil, s); !errors.Is(err, hooks.ErrInvalidCommand) {
		t.Fatalf("preparing invalid replacement hook: %v", err)
	}
	if live, err := m.Status(name); err != nil || live == nil || live.Index != link.Index || !m.Ready(t.Context(), name) {
		t.Fatalf("invalid replacement hook disrupted the serving link: %+v (%v)", live, err)
	}
}

func TestConfiguredHookOrder(t *testing.T) {
	enterNetworkNamespace(t)
	t.Setenv("DISABLE_IPV6", "inherited")
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg.json"
	s := testStartup(t)
	s.MTU = 1400
	s.DisableIPv6 = true
	s.Hooks = hooks.Commands{
		PreUp: `grep -qx "ListenPort = 51820" "$CONFIG_FILE"; [[  %i == "$INTERFACE" && $TABLE == off && $DISABLE_IPV6 == inherited ]];
[[ $MTU == 1400 && $INTERFACE == @(wg.json|other) ]]; if get_fwmark mark; then exit 1; fi;
[[ $(ip -o link show dev %i) == *'state DOWN'* ]];
[[ $(wg show %i public-key) == "(none)" ]];
cmd echo pre >> "$CONFIG_FILE.log"`,
		PostUp:   `key=$(wg show %i public-key); [[ -n $key && $key != "(none)" ]]; wg set %i fwmark 0xca6c; get_fwmark mark; [[ $mark == 51820 ]]; echo up >> "$CONFIG_FILE.log"`,
		PreDown:  "[[ $DISABLE_IPV6 == true && $MTU == 1400 ]]; get_fwmark mark; [[ $mark == 51820 ]] # verify the original mark\r\necho down >> \"$CONFIG_FILE.log\"",
		PostDown: `if get_fwmark mark; then exit 1; fi; echo removed >> "$CONFIG_FILE.log"`,
	}
	link, err := m.StartTunnel(name, "wireguard", s)
	if err != nil || link == nil || !link.Up {
		t.Fatalf("startup: %+v (%v)", link, err)
	}
	t.Setenv("DISABLE_IPV6", "false")
	if err := m.Recover(name, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, name+".conf.log"))
	if err != nil || string(got) != "pre\nup\ndown\nremoved\n" {
		t.Fatalf("hook effects: %q (%v)", got, err)
	}
}

func TestDownHookKeepsOriginalSiteTable(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-site-table"
	s := testStartup(t)
	key := testKey(t)
	s.Clients = testClients(key, "2001:db8:777::/64")
	s.RoutingTable = "100"
	s.Hooks.PostUp = "ip -6 rule add pref 12500 table {{table}}"
	s.Hooks.PreDown = `table=$(awk '$1 == "Table" {print $3}' "$CONFIG_FILE"); [[ $TABLE == "$table" ]] && ip -6 rule del pref 12500 table "$table"`
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"200", "300"} {
		s.RoutingTable = table
		if err := m.ApplySettings(name, s); err != nil {
			t.Fatal(err)
		}
		file, err := os.ReadFile(filepath.Join(dir, name+".conf"))
		if err != nil || !strings.Contains(string(file), "Table = "+table+"\n") {
			t.Fatalf("public export missing saved table %s (%v)", table, err)
		}
	}
	if err := m.Stop(name); err != nil {
		t.Fatal(err)
	}
	if rules := runCommand(t, "ip", "-6", "rule"); strings.Contains(rules, "12500:") {
		t.Fatal("down hook left its policy rule behind:", rules)
	}
}

func TestLegacyHookHold(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	private := filepath.Join(dir, ".wg-easy")
	if err := os.Mkdir(private, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(private, "failed-post-up")
	if err := os.WriteFile(marker, []byte(`{"name":"old","failedDownHook":"PostDown"}`), 0600); err != nil {
		t.Fatal(err)
	}
	m := testManager(t, dir)
	const name = "wg-new"
	s := testStartup(t)
	if err := m.Recover(name, false, testKey(t).PublicKey().String()); !errors.Is(err, network.ErrHookHold) || !errors.Is(err, network.ErrAccessPending) {
		t.Fatalf("automatic recovery bypassed a legacy hold: %v", err)
	}
	if o := m.Outcome(name); !o.InspectionHold || !o.SyncPending || o.Next != network.Hold || o.AccessConfirmed {
		t.Fatalf("automatic recovery must wait for inspection: %+v", o)
	}
	if _, err := m.StartTunnel(name, "wireguard", s); !errors.Is(err, network.ErrHookHold) {
		t.Fatalf("direct startup bypassed a legacy hold: %v", err)
	}
	if err := m.SaveHeldConfig(name, s); err != nil {
		t.Fatal(err)
	}
	runCommand(t, "ip", "link", "add", name, "type", "dummy")
	if err := m.Recover(name, false); !errors.Is(err, network.ErrForeignLink) || !errors.Is(err, network.ErrHookHold) {
		t.Fatalf("expected the interface collision and the outstanding marker: %v", err)
	}
	runCommand(t, "ip", "link", "del", name)
	if err := m.Recover(name, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manual restart did not clear the legacy marker: %v", err)
	}
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Recover(name, false); err != nil {
		t.Fatalf("truncated legacy marker blocked startup: %v", err)
	}
}

func TestSuccessfulHookCheckpointRetry(t *testing.T) {
	for _, phase := range []string{"PreUp", "PostUp", "PreDown", "PostDown"} {
		t.Run(phase, func(t *testing.T) {
			enterNetworkNamespace(t)
			dir := t.TempDir()
			const name = "wg-checkpoint"
			m := testManager(t, dir)
			s := testStartup(t)
			hook := `set -e
echo done >> "$CONFIG_FILE.log"
record="${CONFIG_FILE%/*}/.wg-easy/go-hooks-$INTERFACE"
mv "$record" "$record.previous"
mkdir "$record"`
			want := "done"
			if phase == "PreUp" {
				s.Hooks.PreUp = hook
				s.Hooks.PreDown = `echo unexpected >> "$CONFIG_FILE.log"`
				s.Hooks.PostDown = s.Hooks.PreDown
			} else if phase == "PostUp" {
				s.Hooks.PostUp = hook
				s.Hooks.PreDown = `echo before >> "$CONFIG_FILE.log"`
				s.Hooks.PostDown = `echo after >> "$CONFIG_FILE.log"`
				want = "done\nbefore\nafter"
			} else if phase == "PreDown" {
				s.Hooks.PreDown = hook
			} else {
				s.Hooks.PostDown = hook
			}
			_, err := m.StartTunnel(name, "wireguard", s)
			if strings.HasSuffix(phase, "Down") {
				if err != nil {
					t.Fatal(err)
				}
				err = m.Stop(name)
			}
			if !errors.Is(err, syscall.EEXIST) && !errors.Is(err, syscall.EISDIR) {
				t.Fatalf("expected failed checkpoint: %v", err)
			}
			record := filepath.Join(dir, ".wg-easy", "go-hooks-"+name)
			if err := os.Remove(record); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(record+".previous", record); err != nil {
				t.Fatal(err)
			}
			err = m.Recover(name, false)
			if phase == "PreUp" {
				// PreUp completed, but PostUp never armed shutdown hooks.
				if !errors.Is(err, network.ErrHookHold) || !strings.Contains(err.Error(), "startup after PreUp") {
					t.Fatalf("lost completed PreUp: %v", err)
				}
				err = m.Recover(name, true)
			}
			if err != nil {
				t.Fatalf("retrying hook checkpoint: %v", err)
			}
			if got := runCommand(t, "cat", filepath.Join(dir, name+".conf.log")); got != want {
				t.Fatalf("hook effects: %q", got)
			}
		})
	}
}

func TestCleanupRetriesAfterPostDown(t *testing.T) {
	t.Run("success", func(t *testing.T) { testPostDownCleanup(t, false) })
	t.Run("held", func(t *testing.T) { testPostDownCleanup(t, true) })
}

func testPostDownCleanup(t *testing.T, held bool) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := testManager(t, dir)
	const name = "wg-cleanup"
	s := testStartup(t)
	s.Hooks.PostDown = `echo done >> "$CONFIG_FILE.log"
umask 077
mkdir -p "$(dirname "$CONFIG_FILE")/.wg-easy/down-configs/$INTERFACE.conf/obstacle"`
	if held {
		s.Hooks.PostDown += "\nexit 1"
	}
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(name); !errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, network.ErrHookHold) != held {
		t.Fatalf("expected a cleanup failure after PostDown: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, ".wg-easy", "down-configs", name+".conf", "obstacle")); err != nil {
		t.Fatal(err)
	}
	err := m.Recover(name, false)
	if (err != nil) != held || errors.Is(err, network.ErrHookHold) != held {
		t.Fatalf("automatic cleanup retry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".wg-easy", "down-configs", name+".conf")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hook snapshot after retry: %v", err)
	}
	if held {
		if err := m.Recover(name, true); err != nil {
			t.Fatalf("manual acknowledgement: %v", err)
		}
	}
	if got := runCommand(t, "cat", filepath.Join(dir, name+".conf.log")); got != "done" {
		t.Fatal("PostDown ran more than once:", got)
	}
}

func TestCloseFinishesPendingFirewallTeardown(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	const name, unrelated = "wg-close", "wg-other"
	withTestJournal(t, dir, func(j *state.HookJournal) {
		r := &state.HookRecord{Name: unrelated, Namespace: "other namespace", Index: 42, LinkGroup: 17, PostDown: "exit 1"}
		if err := j.Save(r, state.HookDeleting); err != nil {
			t.Fatal(err)
		}
	})
	m := testManager(t, dir)
	s := testStartup(t)
	s.DisableIPv6 = true
	s.Firewall.Enabled = new(true)
	s.Hooks.PreDown = `echo pre >> "$CONFIG_FILE.log"`
	s.Hooks.PostDown = `echo post >> "$CONFIG_FILE.log"`
	if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
		t.Fatal(err)
	}
	const chain = "WG_CLIENTS_" + name
	runCommand(t, "iptables", "-N", "host_filter")
	runCommand(t, "iptables", "-A", "host_filter", "-j", chain)
	if err := m.Stop(name); err == nil || errors.Is(err, network.ErrHookHold) {
		t.Fatalf("expected a retryable firewall cleanup error: %v", err)
	}
	if link, err := m.Status(name); err != nil || link != nil {
		t.Fatalf("link after incomplete teardown: %+v (%v)", link, err)
	}
	runCommand(t, "iptables", "-D", "host_filter", "-j", chain)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, "cat", filepath.Join(dir, name+".conf.log")); got != "pre\npost" {
		t.Fatalf("down hook effects after shutdown: %q", got)
	}
	if rules := runCommand(t, "iptables", "-S"); strings.Contains(rules, chain) || strings.Contains(rules, "WG_OWNER_") {
		t.Fatalf("managed firewall rules survived shutdown: %s", rules)
	}
	withTestJournal(t, dir, func(j *state.HookJournal) {
		if r, err := j.Read(name); err != nil || r != nil {
			t.Errorf("journal after shutdown: %+v (%v)", r, err)
		}
		if pending, err := j.PendingRollback(); err != nil || pending != nil {
			t.Errorf("rollback marker after shutdown: %v (%v)", pending, err)
		}
		if r, err := j.Read(unrelated); err != nil || r == nil || r.Phase != state.HookDeleting {
			t.Errorf("unrelated journal changed during shutdown: %+v (%v)", r, err)
		}
	})
}

func TestPreDownRenamesServingLink(t *testing.T) {
	enterNetworkNamespace(t)
	m := testManager(t, t.TempDir())
	const name = "wg-rename"
	s := testStartup(t)
	s.Hooks.PreDown = "ip link set wg-rename down && ip link set wg-rename name wg-moved && ip link set wg-moved up"
	original, err := m.StartTunnel(name, "wireguard", s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if moved, err := net.InterfaceByName("wg-moved"); err == nil && moved.Index == original.Index {
			runCommand(t, "ip", "link", "set", "wg-moved", "down")
			runCommand(t, "ip", "link", "set", "wg-moved", "name", name)
		}
	})
	if err := m.Stop(name); !errors.Is(err, network.ErrForeignLink) {
		t.Fatalf("renamed generation: %v", err)
	}
	moved, err := net.InterfaceByName("wg-moved")
	if err != nil || moved.Index != original.Index || moved.Flags&net.FlagUp != 0 {
		t.Fatalf("expected suspension of renamed generation: %+v (%v)", moved, err)
	}
}
