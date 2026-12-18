//go:build !simhost

package firewall

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
)

func TestCommandPreservesRejectionDuringDrain(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "iptables")
	script := "#!/bin/sh\necho 'chain exists' >&2\nsleep 3 &\nexit 1\n"
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	output, err := command(ctx, binary, "", "-N", "existing")
	// A failed creation must never authorize cleanup of a foreign chain.
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 1 || errors.Is(err, context.DeadlineExceeded) || output != "chain exists\n" {
		t.Fatalf("lost completed rejection: output=%q, err=%v", output, err)
	}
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
