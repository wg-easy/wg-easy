//go:build !simhost

package firewall

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGatewayRemoveRequiresConfirmedAbsence(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
case "$5" in
    -C) echo "$CHECK_RESULT" >&2; exit 1 ;;
    -S) echo "$LISTING"; exit "$LIST_STATUS" ;;
    *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "iptables"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	g := GatewayFilter{Tag: "wg-test", Filters: []GatewayRule{{Kind: RestoreMark}}}
	for _, tc := range []struct {
		diagnostic, listing, listStatus string
		missing                         bool
	}{
		{"iptables: Bad rule (does a matching rule exist in that chain?).", "", "2", true},
		{"iptables: No chain/target/match by that name.", "-P PREROUTING ACCEPT", "0", true},
		{"iptables: could not read table", "-A PREROUTING -m comment --comment wg-test -j CONNMARK", "0", false},
		{"iptables: No chain/target/match by that name.", "-A PREROUTING -m comment --comment wg-test -j MARK --set-xmark 0x1/0xffffffff", "0", true},
		{"", "", "1", false},
	} {
		t.Setenv("CHECK_RESULT", tc.diagnostic)
		t.Setenv("LISTING", tc.listing)
		t.Setenv("LIST_STATUS", tc.listStatus)
		if err := g.CheckInstall(t.Context(), "wg0", g.Filters); (err == nil) != strings.Contains(tc.diagnostic, "Bad rule") {
			t.Errorf("install check %q returned %v", tc.diagnostic, err)
		}
		err := g.Remove(t.Context(), "wg0")
		if tc.missing && err != nil {
			t.Errorf("already removed rule: %v", err)
		}
		if !tc.missing && (err == nil || !strings.Contains(err.Error(), "exit status 1")) {
			t.Errorf("check %q returned %v, want the backend error", tc.diagnostic, err)
		}
	}
}

func TestLegacyGatewayInstallRequiresWorkingTarget(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for binary, script := range map[string]string{
		"iptables": `case "$5" in
    -C) echo 'iptables: No chain/target/match by that name.' >&2; exit 1 ;;
    -S) echo "$LISTING" ;;
    *) exit 2 ;;
esac`,
		"iptables-restore": `test "$3 $4" = "--noflush --test" || exit 2
while read -r line; do echo "$line" >> "$0.log"; done
exit "$RESTORE_STATUS"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, binary), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	g := GatewayFilter{Tag: "wg-test", Port: 51820, Mark: 51820}
	rule := GatewayRule{Kind: RestoreMark}
	check := func() error { return g.CheckInstall(t.Context(), "wg0", []GatewayRule{rule}) }
	t.Setenv("LISTING", "-P PREROUTING ACCEPT")
	t.Setenv("RESTORE_STATUS", "1")
	if err := check(); err == nil {
		t.Fatal("accepted a missing extension")
	}
	args, err := rule.args("wg0", &g, "-I")
	if err != nil {
		t.Fatal(err)
	}
	want := "*mangle\n" + strings.Join(args[2:], " ") + "\nCOMMIT\n"
	if got, err := os.ReadFile(filepath.Join(dir, "iptables-restore.log")); err != nil || string(got) != want {
		t.Fatalf("expected a dry run of the exact insert: %q, %v", got, err)
	}
	t.Setenv("RESTORE_STATUS", "0")
	if err := check(); err != nil {
		t.Fatalf("valid legacy rule: %v", err)
	}
	t.Setenv("LISTING", "-A PREROUTING -m comment --comment wg-test -j CONNMARK")
	if err := check(); err == nil {
		t.Fatal("dry run alone missed an existing tagged rule")
	}
}

func TestGatewayRemoveRejectsRuleSurvivingSuccessfulCommand(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
echo "$5" >> "$0.log"
case "$5" in
    -C|-D) exit 0 ;;
    *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "iptables"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	g := GatewayFilter{Tag: "wg-test", Filters: []GatewayRule{{Kind: RestoreMark}}}
	if err := g.Remove(t.Context(), "wg0"); err == nil || !strings.Contains(err.Error(), RestoreMark) {
		t.Fatalf("withdrawal acknowledged a surviving gateway rule: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "iptables.log")); err != nil || string(got) != "-C\n-D\n-C\n" {
		t.Fatalf("withdrawal sequence %q: %v", got, err)
	}
}
