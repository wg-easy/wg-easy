package state

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func cleanupCloser(t *testing.T, resource io.Closer) {
	t.Helper()
	t.Cleanup(func() {
		if err := resource.Close(); err != nil {
			t.Error(err)
		}
	})
}

func TestOwnerRejectsSymlinkedLease(t *testing.T) {
	dir := t.TempDir()
	private := filepath.Join(dir, stateDir)
	if err := os.Mkdir(private, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-lease", filepath.Join(private, ownerFile)); err != nil {
		t.Fatal(err)
	}
	o := &Owner{Dir: dir}
	cleanupCloser(t, o)
	if _, err := o.Claim(); err == nil {
		t.Fatal("accepted a symlink while claiming the lease")
	}
}

func TestOwnerWaitsForPreviousNodeTeardown(t *testing.T) {
	dir := t.TempDir()
	private := filepath.Join(dir, stateDir)
	if err := os.Mkdir(private, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(private, "wg-old.json")
	if err := os.WriteFile(file, []byte(`{"version":1,"name":"wg-old","phase":"deleting"}`), 0600); err != nil {
		t.Fatal(err)
	}
	o := &Owner{Dir: dir}
	cleanupCloser(t, o)
	if _, err := o.Claim(); err == nil || !strings.Contains(err.Error(), "unfinished Node tunnel teardown for wg-old") {
		t.Fatalf("claim with unfinished Node teardown: %v", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Claim(); err != nil {
		t.Fatalf("claim after the previous manager completed teardown: %v", err)
	}
}

func TestJournalNamesRefresh(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cleanupCloser(t, dir)
	j := HookJournal{File: dir, path: fdPath(dir)}
	for _, name := range []string{"wg1", "wg0"} {
		if err := os.WriteFile(filepath.Join(dir.Name(), hookPrefix+name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"wg0", "wg1"}
	for range 2 {
		names, err := j.Names()
		if err != nil || !slices.Equal(names, want) {
			t.Fatalf("journal names = %v, %v; want %v", names, err, want)
		}
	}
}

func TestJournalValidatesPhaseBeforeSaving(t *testing.T) {
	o := &Owner{Dir: t.TempDir()}
	id, err := o.Claim()
	if err != nil {
		t.Fatal(err)
	}
	cleanupCloser(t, o)
	j, err := o.OpenHookJournal()
	if err != nil {
		t.Fatal(err)
	}
	cleanupCloser(t, j)

	// Older versions wrote the phase as a plain JSON string.
	path := filepath.Join(o.Dir, ".wg-easy", hookPrefix+"wg0")
	if err := os.WriteFile(path, []byte(`{"name":"wg0","owner":"`+id+`","index":1,"namespace":"ns","phase":"ready"}`), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := j.Read("wg0")
	if err != nil || r == nil || r.Phase != HookReady {
		t.Fatalf("read previous journal: %+v, %v", r, err)
	}
	for _, phase := range []HookPhase{"typo", HookHeld} {
		if err := j.Save(r, phase); err == nil {
			t.Fatalf("accepted invalid transition to %q", phase)
		}
		got, err := j.Read("wg0")
		if err != nil || got == nil || got.Phase != HookReady || r.Phase != HookReady {
			t.Fatalf("invalid save replaced ready state: %+v, %v", got, err)
		}
	}
	if err := j.Save(r, HookDeleting); err != nil {
		t.Fatal(err)
	}
	got, err := j.Read("wg0")
	if err != nil || got == nil || got.Phase != HookDeleting {
		t.Fatalf("read deleting journal: %+v, %v", got, err)
	}
}

func TestWriteConfigRemovesTemporaryFileAfterRenameFailure(t *testing.T) {
	o := &Owner{Dir: t.TempDir()}
	target := filepath.Join(o.Dir, "wg0.conf")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := o.WriteConfig("wg0", "config"); err == nil {
		t.Fatal("replaced a directory with a configuration file")
	}
	entries, err := os.ReadDir(o.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "wg0.conf" || !entries[0].IsDir() {
		t.Fatalf("entries after failed configuration write = %v", entries)
	}
}

type configSource struct {
	io.Reader
	closeErr error
}

func (s configSource) Close() error { return s.closeErr }

func TestWriteAtomicPreservesConfigAfterSourceFailure(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cleanupCloser(t, dir)
	const file = "wg0.conf"
	path := filepath.Join(dir.Name(), file)
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	sourceErr := errors.New("source unavailable")
	for _, source := range []configSource{
		{Reader: io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(sourceErr))},
		{Reader: strings.NewReader("replacement"), closeErr: sourceErr},
	} {
		if err := writeAtomic(dir, file, source); !errors.Is(err, sourceErr) {
			t.Fatalf("copy error = %v, want %v", err, sourceErr)
		}
	}
	contents, err := os.ReadFile(path)
	if err != nil || string(contents) != "original" {
		t.Fatalf("configuration after failed copy = %q, %v", contents, err)
	}
	entries, err := os.ReadDir(dir.Name())
	if err != nil || len(entries) != 1 || entries[0].Name() != file {
		t.Fatalf("entries after failed copy = %v, %v", entries, err)
	}
}
