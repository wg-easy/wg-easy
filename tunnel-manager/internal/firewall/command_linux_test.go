//go:build !simhost

package firewall

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
)

func TestCommandPreservesRejectionDuringDrain(t *testing.T) {
	output, err := commandWithHelper(t, "echo 'chain exists' >&2; exit 1", 250*time.Millisecond)
	// A failed creation must never authorize cleanup of a foreign chain.
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 1 || errors.Is(err, context.DeadlineExceeded) || output != "chain exists\n" {
		t.Fatalf("lost completed rejection: output=%q, err=%v", output, err)
	}
}

func TestCommandStopsHelpers(t *testing.T) {
	for _, tc := range []struct {
		name, wrapper string
		timeout       time.Duration
		want          error
	}{
		{"waiting wrapper", "wait", 250 * time.Millisecond, context.DeadlineExceeded},
		{"exited wrapper", "exit 0", 250 * time.Millisecond, context.DeadlineExceeded},
		{"drain timeout", "exit 0", 5 * time.Second, exec.ErrWaitDelay},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A parallel fork can inherit another test's open script
			// for writing and make its exec fail with ETXTBSY.
			_, err := commandWithHelper(t, tc.wrapper, tc.timeout)
			if !errors.Is(err, tc.want) {
				t.Errorf("expected %v, got %v", tc.want, err)
			}
		})
	}
}

func commandWithHelper(t *testing.T, wrapper string, timeout time.Duration) (string, error) {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "iptables")
	script := "#!/bin/sh\nsleep 5 &\necho $! > \"$0.pid\"\n" + wrapper + "\n"
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	output, cmdErr := command(ctx, binary, "", "-N", "existing")
	pid, err := os.ReadFile(binary + ".pid")
	if err != nil {
		t.Fatalf("helper did not start: %v (command: %v)", err, cmdErr)
	}
	// A container's init may not have reaped the orphan yet.
	stat := filepath.Join("/proc", strings.TrimSpace(string(pid)), "stat")
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		data, err := os.ReadFile(stat)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) || strings.Contains(string(data), ") Z ") {
			return output, cmdErr
		}
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("helper survived cancellation (%s)", stat)
	return output, cmdErr
}

func TestCommandDrainsOutputWhileWritingRestore(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "iptables-restore")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\ncat\necho finished >&2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	batch := strings.Repeat("-A FORWARD -i wg0 -j DROP\n", 1<<16)
	output, err := command(ctx, binary, batch, "--noflush")
	if err != nil || output != batch+"finished\n" {
		t.Fatalf("incomplete restore: %d bytes, err=%v", len(output), err)
	}
}

func TestBlockOwnedAfterListingWrapperExits(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	// The wrapper exits immediately but its helper keeps stdout open.
	// The IPv4 listing cannot spend the time reserved for either restore.
	for binary, script := range map[string]string{
		"iptables":          "sleep 3 &\n: > \"$0.started\"\nexit 0",
		"ip6tables":         "exit 0",
		"iptables-restore":  "cat > \"$0.rules\"",
		"ip6tables-restore": "cat > \"$0.rules\"",
	} {
		if err := os.WriteFile(filepath.Join(dir, binary), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	session, disconnect := context.WithCancel(t.Context())
	cleanup, finish := shutdown.WithGrace(session, t.Context(), shutdown.CleanupGrace)
	defer finish()
	disconnect()
	err := BlockOwned(session, cleanup, "wg0", true, 1)
	if _, statErr := os.Stat(filepath.Join(dir, "iptables.started")); statErr != nil {
		t.Fatal(statErr)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected a canceled listing, got %v", err)
	}
	for _, binary := range []string{"iptables-restore", "ip6tables-restore"} {
		rules, err := os.ReadFile(filepath.Join(dir, binary+".rules"))
		if err != nil || !strings.Contains(string(rules), "-A WG_CLIENTS_wg0 -j DROP") {
			t.Errorf("%s after the listing helper held stdout: %s (%v)", binary, rules, err)
		}
	}
}
