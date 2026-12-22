//go:build !simhost

package network_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/api"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
)

// Keep the initial data request out of the final EOF diagnostics.
type sessionOutput struct {
	bytes.Buffer
	token   chan string
	stopped chan struct{}
}

func TestReplyProbeRetriesAcrossManagerExit(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	m := network.NewManager(dir)
	closeFirst := sync.OnceValue(m.Close)
	t.Cleanup(func() { _ = closeFirst() })
	iptables, err := exec.LookPath("iptables")
	if err != nil {
		t.Fatal(err)
	}
	old := os.Getenv("PATH")
	t.Setenv("PATH", dir+":"+old)
	if err := os.WriteFile(filepath.Join(dir, "iptables-restore"), []byte("#!/bin/sh\nexit 4\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const foreign = "WG_CT_ABCDEFGHIJKLMNOP"
	runCommand(t, iptables, "-N", foreign)
	probe := func() error { return m.Check(network.SaveProbe{Name: "wg0", FilterTables: true, DisableIPv6: true}) }
	for range 2 {
		if err := probe(); !errors.Is(err, network.ErrRoutedReply) {
			t.Fatalf("locked probe: %v", err)
		}
		if got := runCommand(t, iptables, "-S"); strings.Count(got, "-N WG_CT_") != 2 || !strings.Contains(got, "--ctdir REPLY") {
			t.Fatalf("untracked probe: %s", got)
		}
	}
	if err := closeFirst(); err == nil {
		t.Fatal("ignored outstanding probe")
	}
	t.Setenv("PATH", old)
	m = testManager(t, dir)
	if err := m.Recover("wg0", false); err != nil {
		t.Fatal(err)
	}
	if got := runCommand(t, iptables, "-S"); strings.Count(got, "-N WG_CT_") != 1 || !strings.Contains(got, "-N "+foreign) {
		t.Fatalf("cleanup must retire only the recorded probe: %s", got)
	}
	if err := probe(); err != nil {
		t.Fatal(err)
	}
}

func TestReplyProbePreservesForeignRule(t *testing.T) {
	enterNetworkNamespace(t)
	dir := t.TempDir()
	iptables, err := exec.LookPath("iptables")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_TABLE", iptables)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	script := `#!/bin/sh
"$REAL_TABLE" "$@" || exit 1
if [ "$3" = "-A" ]; then "$REAL_TABLE" -A "$4" -j RETURN; fi
`
	if err := os.WriteFile(filepath.Join(dir, "iptables"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var pending string
	err = firewall.CheckReply(t.Context(), t.Context(), "IPv4", func(chain string) error {
		pending = chain
		return nil
	})
	if err == nil || pending == "" {
		t.Fatalf("probe lost the cleanup record: %q, %v", pending, err)
	}
	if rules := runCommand(t, iptables, "-S", pending); !strings.Contains(rules, "-j RETURN") || !strings.Contains(rules, "--ctdir REPLY") {
		t.Fatalf("probe changed the shared chain: %s", rules)
	}
	runCommand(t, iptables, "-D", pending, "-j", "RETURN")
	if err := firewall.RecoverReply(t.Context(), "IPv4", pending); err != nil {
		t.Fatal(err)
	}
}

func (w *sessionOutput) Write(b []byte) (int, error) {
	var response struct {
		ID     int
		Result struct{ Token string }
	}
	if json.Unmarshal(b, &response) == nil && response.ID == 2 {
		w.token <- response.Result.Token
		return len(b), nil
	}
	return w.Buffer.Write(b)
}

func (w *sessionOutput) send(input io.Writer, name, operation, kind string, s network.Startup) error {
	intent := "boot"
	var data any
	switch operation {
	case "recover":
		return json.NewEncoder(input).Encode(map[string]any{"id": 1, "method": "tunnel.reconcile", "params": map[string]string{"name": name, "intent": intent}})
	case "serving":
		intent = "save"
		data = struct {
			network.Settings
			Kind string `json:"kind"`
		}{s.Settings, kind}
	case "replacement", "cold":
		if operation == "replacement" {
			intent = "restart"
		}
		data = struct {
			network.Settings
			Kind        string `json:"kind"`
			Fingerprint string `json:"fingerprint"`
		}{s.Settings, kind, strings.Repeat("a", 64)}
	}
	params := map[string]any{"name": name, "intent": intent}
	enc := json.NewEncoder(input)
	request := func() (string, error) {
		if err := enc.Encode(map[string]any{"id": 2, "method": "tunnel.reconcile", "params": params}); err != nil {
			return "", err
		}
		select {
		case token := <-w.token:
			if token == "" {
				return "", fmt.Errorf("no %s request", operation)
			}
			return token, nil
		case <-w.stopped:
			return "", fmt.Errorf("session exited before %s request", operation)
		case <-time.After(5 * time.Second):
			return "", fmt.Errorf("timed out waiting for %s request", operation)
		}
	}
	token, err := request()
	if err != nil {
		return err
	}
	params["resume"] = map[string]any{"token": token, operation: data}
	if operation == "cold" && *s.Firewall.Enabled {
		// Filtered startup requests a fresh snapshot before the live write.
		token, err = request()
		if err != nil {
			return err
		}
		params["resume"] = map[string]any{"token": token, "operation": "activate", "snapshot": strings.Repeat("a", 64)}
	}
	return enc.Encode(map[string]any{"id": 1, "method": "tunnel.reconcile", "params": params})
}

func TestSessionEndInterruptsFirewallCommands(t *testing.T) {
	for _, step := range []string{"check", "start", "apply", "probe cleanup", "gateway teardown"} {
		t.Run(step, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-fw-session"
			dir := t.TempDir()
			hookLog := filepath.Join(dir, "effects")
			hookOutput := hookPath(t, "HOOK_LOG", hookLog)
			m := testManager(t, dir)
			s := testStartup(t)
			s.Hooks.PreDown = "echo pre >> " + hookOutput
			s.Hooks.PostDown = "echo post >> " + hookOutput
			binary, match := "iptables", "-S"
			method := "tunnel.check"
			switch step {
			case "start":
				s.Firewall.Enabled = new(true)
				s.Hooks.PostUp = "true"
				method, match = "tunnel.reconcile", "-D" // Release the raw guard after PostUp.
			case "apply":
				s.Firewall.Enabled = new(true)
				method = "tunnel.reconcile"
			case "probe cleanup":
				binary, match = "iptables-restore", "--noflush"
			case "gateway teardown":
				s.RoutingTable = "auto"
				s.Clients = testClients(testKey(t), "::/0")
				binary, match = "ip6tables", "-D"
				method = "tunnel.reconcile"
			}
			if step != "start" {
				network.StartPublishedForTest(t, m, name, "wireguard", s)
			}
			realTool, err := exec.LookPath(binary)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("REAL_FIREWALL_TOOL", realTool)
			t.Setenv("MATCH_FIREWALL_ARG", match)
			// Pause one real operation, then allow Close to finish the same journal.
			shim := `#!/bin/sh
for arg do
	if [ "$arg" = "$MATCH_FIREWALL_ARG" ] && mkdir "$0.once" 2>/dev/null; then
		ip -o link show > "$0.links" || exit 1
		: > "$0.started"
		sleep 3
		: > "$0.completed"
	fi
done
exec "$REAL_FIREWALL_TOOL" "$@"
`
			path := filepath.Join(dir, binary)
			if err := os.WriteFile(path, []byte(shim), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			params := map[string]any{"name": name}
			if step == "check" || step == "probe cleanup" {
				params["filterTables"] = true
				params["disableIpv6"] = s.DisableIPv6
			}
			output := sessionOutput{token: make(chan string, 1), stopped: make(chan struct{})}
			data, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			input, sender := io.Pipe()
			eof := make(chan time.Time, 1)
			go func() {
				defer func() {
					sent := time.Now()
					sender.Close()
					eof <- sent
				}()
				if method == "tunnel.reconcile" {
					operation := map[string]string{"start": "cold", "apply": "serving", "gateway teardown": "replacement"}[step]
					if err := output.send(sender, name, operation, "wireguard", s); err != nil {
						t.Error(err)
						return
					}
				} else if _, err := fmt.Fprintf(sender, "{\"id\":1,\"method\":%q,\"params\":%s}\n", method, data); err != nil {
					t.Error(err)
					return
				}
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(path + ".started"); err == nil {
						if step == "gateway teardown" {
							if links, err := os.ReadFile(path + ".links"); err != nil || len(links) == 0 || strings.Contains(string(links), ": "+name+":") {
								t.Errorf("links at gateway removal: %s (%v)", links, err)
							}
						}
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
				t.Error("firewall command did not start")
			}()

			err = api.Serve(input, &output, m)
			close(output.stopped)
			sent := <-eof
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path + ".completed"); !os.IsNotExist(err) {
				t.Errorf("selected %s command ran to completion after EOF: %v", binary, err)
			}
			if elapsed := time.Since(sent); elapsed > 2*time.Second || !strings.Contains(output.String(), "context canceled") {
				t.Errorf("request after EOF took %v and replied %s", elapsed, &output)
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			if got := runCommand(t, "cat", hookLog); got != "pre\npost" {
				t.Errorf("down-hook effects = %q", got)
			}
			if step == "probe cleanup" {
				if out := runCommand(t, "iptables", "-S"); strings.Contains(out, "WG_CT_") {
					t.Errorf("conntrack probe survived shutdown: %s", out)
				}
			}
			if step == "gateway teardown" {
				if out := runCommand(t, binary, "-t", "mangle", "-S"); strings.Contains(out, "wg-easy-") {
					t.Errorf("gateway rules survived teardown: %s", out)
				}
			}
		})
	}
}
