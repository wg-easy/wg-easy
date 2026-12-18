package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestManagerReportsBrokenStdout(t *testing.T) {
	const child = "WG_TEST_BROKEN_STDOUT"
	if os.Getenv(child) == "1" {
		os.Args = os.Args[:1]
		main()
		return
	}
	input, sender, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(input.Close(), sender.Close()); err != nil {
			t.Error(err)
		}
	})
	// The parent can still hold stdin open after losing the reply stream.
	if _, err := io.WriteString(sender, "{\"id\":1,\"method\":\"ping\"}\n"); err != nil {
		t.Fatal(err)
	}
	reader, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := output.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestManagerReportsBrokenStdout$")
	cmd.Env = append(os.Environ(), child+"=1")
	var diagnostic bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, output, &diagnostic
	err = cmd.Run()
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 1 || !strings.Contains(diagnostic.String(), syscall.EPIPE.Error()) {
		t.Fatalf("manager exited with %v, stderr %q", err, diagnostic.String())
	}
}

func TestDetectTunnelKind(t *testing.T) {
	for _, tc := range []struct {
		name    string
		loaded  bool
		modinfo string
		want    string
	}{
		{"loaded without module tree", true, "", "amneziawg"},
		{"installed", false, `[ "$#" -eq 1 ] && [ "$1" = amneziawg ]`, "amneziawg"},
		{"missing module", false, "exit 1", "wireguard"},
		{"missing modinfo", false, "", "wireguard"},
		{"stalled probe", false, "exec /bin/sleep 8", "wireguard"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			modulePath := filepath.Join(dir, "amneziawg")
			if tc.loaded {
				if err := os.Mkdir(modulePath, 0755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.modinfo != "" {
				if err := os.WriteFile(filepath.Join(dir, "modinfo"), []byte("#!/bin/sh\n"+tc.modinfo+"\n"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			if got := detectTunnelKind(modulePath); got != tc.want {
				t.Errorf("detectTunnelKind() = %q, want %q", got, tc.want)
			}
		})
	}
}
