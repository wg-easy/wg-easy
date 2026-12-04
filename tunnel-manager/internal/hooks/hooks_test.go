package hooks

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestHookRequiresCompleteScript(t *testing.T) {
	sh := exec.CommandContext(t.Context(), "bash", "-c", bashHook)
	sh.Stdin = strings.NewReader("exit 0\n")
	err := sh.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 {
		t.Fatalf("interrupted hook input: got %v, want exit status 1", err)
	}
}

func TestHookRejectsEmbeddedNUL(t *testing.T) {
	dir := t.TempDir()
	journal, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	err = (Environment{}).Run(t.Context(), "PreUp", "exit 0\x00exit 1", "wg0", dir, journal)
	if !errors.Is(err, ErrInvalidCommand) || !errors.Is(err, ErrNotStarted) {
		t.Fatalf("expected a NUL validation error, got %v", err)
	}
}
