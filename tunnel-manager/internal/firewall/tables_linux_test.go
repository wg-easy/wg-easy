package firewall

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFilterCheckDistinguishesMissingToolsFromCommandFailures(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, binary := range []string{"iptables", "iptables-restore", "ip6tables", "ip6tables-restore"} {
		err := Check(t.Context(), "wg0", true, 0)
		if !errors.Is(err, ErrMissingTool) || !strings.Contains(err.Error(), "install "+binary+" ") {
			t.Fatalf("check without %s: %v", binary, err)
		}
		if err := os.WriteFile(filepath.Join(dir, binary), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "iptables"), []byte("#!/bin/sh\necho 'lock unavailable' >&2\nexit 4\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := Check(t.Context(), "wg0", true, 0); err == nil || errors.Is(err, ErrMissingTool) || !strings.Contains(err.Error(), "lock unavailable") {
		t.Fatalf("failed table read: %v", err)
	}
}

func TestRemoveHonorsCancellation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "iptables"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Remove(ctx, "wg0", false, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("removing filters after cancellation returned %v", err)
	}
}

func TestRemoveCanceledDuringListing(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "iptables")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n: > \"$0.ready\"\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Remove(ctx, "wg0", false, 1) }()
	waitForCommand(t, binary+".ready", done)
	cancel()
	err := <-done
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !errors.Is(err, context.Canceled) || !ok || exit.ExitCode() != -1 {
		t.Fatalf("expected a canceled iptables process, got %v", err)
	}
}

func waitForCommand(t *testing.T, ready string, done <-chan error) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("command returned before creating %s: %v", ready, err)
		case <-deadline:
			t.Fatalf("command did not create %s", ready)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestCheckReplyCleansUpAfterCancellation(t *testing.T) {
	for _, action := range []string{"-N", "-A", "-F"} {
		t.Run(action, func(t *testing.T) { testCancelReplyProbe(t, action) })
	}
}

func testCancelReplyProbe(t *testing.T, action string) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "iptables")
	script := `#!/bin/sh
echo "$3 $4" >> "$0.log"
if [ "$3" = "$WG_PROBE_PAUSE" ]; then
	touch "$0.ready"
	if [ "$3" != "-F" ]; then exec sleep 30; fi
	while [ ! -e "$0.resume" ]; do sleep 0.01; done
fi
if [ "$3" = "-F" ]; then echo "flushed" >> "$0.log"; fi
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("WG_PROBE_PAUSE", action)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- CheckReply(ctx, "IPv4") }()
	waitForCommand(t, binary+".ready", done)
	cancel()
	if err := os.WriteFile(binary+".resume", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) || strings.Count(err.Error(), context.Canceled.Error()) != 1 {
		t.Errorf("expected a single context cancellation in the probe error, got %v", err)
	}
	data, err := os.ReadFile(binary + ".log")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	chain := strings.TrimPrefix(lines[0], "-N ")
	want := []string{"-N " + chain, "-A " + chain, "-F " + chain, "flushed", "-X " + chain}
	if action == "-N" {
		want = []string{"-N " + chain, "-X " + chain}
	}
	if !slices.Equal(lines, want) {
		t.Errorf("iptables calls = %q, want %q", lines, want)
	}
}
