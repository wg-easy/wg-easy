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
				method, match = "tunnel.start", "-D" // Release the raw guard after PostUp.
			case "apply":
				s.Firewall.Enabled = new(true)
				method = "tunnel.apply"
			case "probe cleanup":
				families = []string{"IPv4"}
				match = "-F"
			case "gateway teardown":
				s.RoutingTable = "auto"
				s.Clients = testClients(testKey(t), "::/0")
				binary, match = "ip6tables", "-C"
				method = "tunnel.recover"
			}
			if step != "start" {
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
			params := struct {
				network.Startup
				Name          string   `json:"name"`
				Kind          string   `json:"kind"`
				FilterTables  bool     `json:"filterTables"`
				ReplyFamilies []string `json:"replyFamilies"`
			}{s, name, "wireguard", step == "check", families}
			data, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			input, sender := io.Pipe()
			eof := make(chan time.Time, 1)
			go func() {
				defer func() {
					eof <- time.Now()
					sender.Close()
				}()
				if _, err := fmt.Fprintf(sender, "{\"id\":1,\"method\":%q,\"params\":%s}\n", method, data); err != nil {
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
			var output bytes.Buffer
			if err := api.Serve(input, &output, m); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(<-eof); elapsed > 2*time.Second || !strings.Contains(output.String(), "context canceled") {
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
