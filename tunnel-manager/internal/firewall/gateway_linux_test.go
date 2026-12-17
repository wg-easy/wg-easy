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
		err := g.Remove(t.Context(), "wg0")
		if tc.missing && err != nil {
			t.Errorf("already removed rule: %v", err)
		}
		if !tc.missing && (err == nil || !strings.Contains(err.Error(), "exit status 1")) {
			t.Errorf("check %q returned %v, want the backend error", tc.diagnostic, err)
		}
	}
}

func TestGatewayRemoveRejectsRuleSurvivingSuccessfulCommand(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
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
}
