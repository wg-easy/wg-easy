//go:build !simhost

package network_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/api"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
)

// Keep the initial data request out of the final EOF diagnostics.
type sessionOutput struct {
	bytes.Buffer
	token   chan string
	stopped chan struct{}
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
			network.Startup
			Kind string `json:"kind"`
		}{s, kind}
	case "replacement", "cold":
		if operation == "replacement" {
			intent = "restart"
		}
		data = struct {
			network.Startup
			Kind        string `json:"kind"`
			Fingerprint string `json:"fingerprint"`
		}{s, kind, strings.Repeat("a", 64)}
	}
	params := map[string]any{"name": name, "intent": intent}
	enc := json.NewEncoder(input)
	if err := enc.Encode(map[string]any{"id": 2, "method": "tunnel.reconcile", "params": params}); err != nil {
		return err
	}
	var token string
	select {
	case token = <-w.token:
	case <-w.stopped:
		return fmt.Errorf("session exited before %s request", operation)
	case <-time.After(5 * time.Second):
		return fmt.Errorf("timed out waiting for %s request", operation)
	}
	if token == "" {
		return fmt.Errorf("no %s request", operation)
	}
	params["resume"] = map[string]any{"token": token, operation: data}
	return enc.Encode(map[string]any{"id": 1, "method": "tunnel.reconcile", "params": params})
}

func TestSessionEndInterruptsFirewallCommands(t *testing.T) {
	for _, step := range []string{"check", "start", "apply", "probe cleanup", "gateway teardown"} {
		t.Run(step, func(t *testing.T) {
			enterNetworkNamespace(t)
			const name = "wg-fw-session"
			dir := t.TempDir()
			m := testManager(t, dir)
			s := testStartup(t)
			hookLog := filepath.Join(dir, "effects")
			s.Hooks.PreDown = fmt.Sprintf("echo pre >> %q", hookLog)
			s.Hooks.PostDown = fmt.Sprintf("echo post >> %q", hookLog)
			binary, match := "iptables", "-S"
			method := "tunnel.check"
			var families []string
			switch step {
			case "start":
				s.Firewall.Enabled = new(true)
				s.Hooks.PostUp = "true"
				method, match = "tunnel.reconcile", "-D" // Release the raw guard after PostUp.
			case "apply":
				s.Firewall.Enabled = new(true)
				method = "tunnel.reconcile"
			case "probe cleanup":
				families = []string{"IPv4"}
				match = "-F"
			case "gateway teardown":
				s.RoutingTable = "auto"
				s.Clients = testClients(testKey(t), "::/0")
				binary, match = "ip6tables", "-C"
				method = "tunnel.reconcile"
			}
			if step == "apply" {
				network.StartPublishedForTest(t, m, name, "wireguard", s)
			} else if step != "start" {
				if _, err := m.StartTunnel(name, "wireguard", s); err != nil {
					t.Fatal(err)
				}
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
	if [ "$arg" = "$MATCH_FIREWALL_ARG" ] && mkdir "$0.started" 2>/dev/null; then
		exec sleep 3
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
			if step == "check" {
				params["filterTables"] = true
				params["disableIpv6"] = s.DisableIPv6
			} else if step == "probe cleanup" {
				params["replyFamilies"] = families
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
					operation := map[string]string{"start": "cold", "apply": "serving", "gateway teardown": "recover"}[step]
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
				if out := runCommand(t, binary, "-S"); strings.Contains(out, "WG_CT_") {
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
