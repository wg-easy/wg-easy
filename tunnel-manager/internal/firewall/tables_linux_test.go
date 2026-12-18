//go:build !simhost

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

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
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
	for _, action := range []string{"-N", "-A", "-S", "--noflush"} {
		t.Run(action, func(t *testing.T) { testCancelReplyProbe(t, action) })
	}
}

func TestReplyProbeCanceledBeforeCreate(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "iptables"), []byte("#!/bin/sh\n[ \"$3\" = -S ]\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var records []string
	err := CheckReply(ctx, t.Context(), "IPv4", func(chain string) error {
		records = append(records, chain)
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || len(records) != 2 || !probeName.MatchString(records[0]) || records[1] != "" {
		t.Fatalf("canceled before -N: %v, records %q", err, records)
	}
}

func TestReplyProbeRequiresDurableIntent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "iptables")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho \"$3\" >> \"$0.log\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	full := errors.New("journal full")
	err := CheckReply(t.Context(), t.Context(), "IPv4", func(chain string) error {
		if !probeName.MatchString(chain) {
			t.Fatalf("unexpected probe %q", chain)
		}
		return full
	})
	if !errors.Is(err, full) {
		t.Fatalf("probe ignored journal failure: %v", err)
	}
	if data, err := os.ReadFile(path + ".log"); err != nil || string(data) != "-S\n" {
		t.Fatalf("commands before durable intent: %q, %v", data, err)
	}
}

func testCancelReplyProbe(t *testing.T, action string) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "iptables")
	script := `#!/bin/sh
base=${0%-restore}
echo "$3${4:+ $4}" >> "$base.log"
if [ "$3" = "-N" ]; then echo "-N $4" > "$base.table"; fi
if [ -f "$base.table" ] && [ "$3" = "$WG_PROBE_PAUSE" ] && mkdir "$base.ready" 2>/dev/null; then exec sleep 30; fi
case "$3" in
    -S) if [ -f "$base.table" ]; then cat "$base.table"; fi ;;
    -A) shift 2; echo "$*" >> "$base.table" ;;
    --noflush) cat > "$base.batch" ;;
esac
`
	for _, path := range []string{binary, binary + "-restore"} {
		if err := os.WriteFile(path, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("WG_PROBE_PAUSE", action)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- CheckReply(ctx, t.Context(), "IPv4", func(string) error { return nil })
	}()
	waitForCommand(t, binary+".ready", done)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || strings.Count(err.Error(), context.Canceled.Error()) != 1 {
		t.Errorf("expected a single context cancellation in the probe error, got %v", err)
	}
	data, err := os.ReadFile(binary + ".log")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[1], "-N ") {
		t.Fatalf("missing chain creation: %q", lines)
	}
	chain := strings.TrimPrefix(lines[1], "-N ")
	want := []string{"-S", "-N " + chain, "-A " + chain, "-S", "--noflush"}
	switch action {
	case "-N":
		want = []string{"-S", "-N " + chain, "-S", "-X " + chain}
	case "-S":
		want = slices.Insert(want, 3, "-S")
	case "--noflush":
		want = append(want, "-S", "--noflush")
	}
	if !slices.Equal(lines, want) {
		t.Errorf("iptables calls = %q, want %q", lines, want)
	}
	if action != "-N" {
		match := "-D " + chain + " " + strings.Join(replyMatch(), " ") + "\n"
		if action == "-A" {
			match = "" // Interrupted before inserting the rule.
		}
		want := "*filter\n" + match + "-X " + chain + "\nCOMMIT\n"
		if got, err := os.ReadFile(binary + ".batch"); err != nil || string(got) != want {
			t.Errorf("cleanup transaction = %q, %v, want %q", got, err, want)
		}
	}
}

func TestBlockOwnedTriesBothFamiliesAfterDisconnect(t *testing.T) {
	t.Run("in flight", func(t *testing.T) { testBlockOwnedAtDisconnect(t, false) })
	t.Run("late start", func(t *testing.T) { testBlockOwnedAtDisconnect(t, true) })
}

func testBlockOwnedAtDisconnect(t *testing.T, late bool) {
	dir := t.TempDir()
	for _, tool := range []string{"iptables", "ip6tables"} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	v4 := filepath.Join(dir, "iptables-restore")
	v6 := filepath.Join(dir, "ip6tables-restore")
	// The wrapper waits for a child holding the output pipe. Both processes
	// must retire before the second family loses its chance to close traffic.
	script := "#!/bin/sh\n(sleep 3; : > \"$0.late\") &\n: > \"$0.ready\"\nwait\n"
	if err := os.WriteFile(v4, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v6, []byte("#!/bin/sh\ncat > \"$0.rules\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	session, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	cleanup, cancel := shutdown.WithGrace(session, t.Context(), shutdown.CleanupGrace)
	defer cancel()
	done := make(chan error, 1)
	if late {
		disconnect()
		// A link lookup already used most of the shared cleanup budget.
		time.Sleep(300 * time.Millisecond)
	}
	go func() { done <- BlockOwned(session, cleanup, "wg0", true, 1) }()
	waitForCommand(t, v4+".ready", done)
	disconnect()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted IPv4 guard: %v", err)
	}
	if rules, err := os.ReadFile(v6 + ".rules"); err != nil || !strings.Contains(string(rules), "-A WG_CLIENTS_wg0 -j DROP") {
		t.Fatalf("IPv6 guard after stalled IPv4 helper: %s (%v)", rules, err)
	}
}

func TestRemoveLeavesUnverifiedPolicyAttached(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	script := `#!/bin/sh
echo '-N WG_CLIENTS_wg0'
echo "-A FORWARD $INPUT_SELECTOR -m comment --comment \"operator change\" -j WG_CLIENTS_wg0"
`
	if err := os.WriteFile(filepath.Join(dir, "iptables"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, selector := range []string{"-i wg0", "-i wg+", "-i +", "! -i eth+", ""} {
		t.Setenv("INPUT_SELECTOR", selector)
		if err := Remove(t.Context(), "wg0", false, 42); err == nil || !strings.Contains(err.Error(), "jump from FORWARD") {
			t.Fatalf("%q: unverified jump was not reported: %v", selector, err)
		}
	}
	reachable := func(rule string) bool {
		listing := filterListing{rules: map[string][]string{
			"FORWARD":  {"-g dispatch"},
			"dispatch": {"-j FORWARD", "-j clients"},
			"clients":  {rule},
		}}
		return (table{name: "wg0"}).referencesTunnel(listing, "FORWARD", make(map[string]bool))
	}
	for _, match := range []string{"-m string --string \"-i\" --algo bm", "-m string --hex-string -i --algo kmp", "-m other --unknown -i value", "-m comment --comment -i"} {
		if !reachable(match+" -j WG_CLIENTS_wg0") || reachable("-i eth0 "+match+" -j WG_CLIENTS_wg0") {
			t.Errorf("%q changed the input selector", match)
		}
	}
	for _, selector := range []string{"-i wg1", "-i eth+", "! -i wg+"} {
		if reachable(selector + ` -m comment --comment "managed by \"ops\"" -j WG_CLIENTS_wg0`) {
			t.Errorf("%q incorrectly matched wg0", selector)
		}
	}
	if !reachable(`-i wg+ -m comment --comment "managed by \"ops\"" -g WG_CLIENTS_wg0`) {
		t.Error("escaped comment hid a wildcard goto")
	}
}

func TestCheckReplyRetriesTransientCleanup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	script := `#!/bin/sh
case "$3" in
    -N) echo "-N $4" > "$0.table" ;;
    -S) if [ -f "$0.table" ]; then read -r line < "$0.table"; echo "$line"; fi ;;
    --noflush)
        status=4
        if [ -f "$0.batches" ]; then status=0; fi
        # Read through EOF before exiting so the writer cannot race a closed pipe.
        while IFS= read -r line; do printf '%s\n' "$line"; done >> "$0.batches"
        exit "$status" ;;
esac
`
	binary := filepath.Join(dir, "iptables")
	for _, path := range []string{binary, binary + "-restore"} {
		if err := os.WriteFile(path, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var probe string
	if err := CheckReply(t.Context(), t.Context(), "IPv4", func(chain string) error {
		if chain != "" {
			probe = chain
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	batch := "*filter\n-X " + probe + "\nCOMMIT\n"
	if got, err := os.ReadFile(binary + "-restore.batches"); err != nil || string(got) != batch+batch {
		t.Fatalf("cleanup attempts = %q, %v, want two copies of %q", got, err, batch)
	}
}
