package api_test

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"testing/synctest"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/api"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"golang.org/x/sys/unix"
)

type unexpectedInput struct{ t *testing.T }

func (r unexpectedInput) Read([]byte) (int, error) {
	r.t.Error("read input before the peer statistics worker was ready")
	return 0, io.EOF
}

func TestServeReportsPeerReaderSetupFailureAtEOF(t *testing.T) {
	const child = "WG_TEST_PEER_READER_NO_FILES"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestServeReportsPeerReaderSetupFailureAtEOF$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("peer reader subprocess: %v\n%s", err, out)
		}
		return
	}

	manager := network.NewManager(t.TempDir())
	// Prevent netns.Get from opening a handle in this subprocess.
	var original unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &original); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Max: original.Max}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &original); err != nil {
			t.Error(err)
		}
	}()

	synctest.Test(t, func(t *testing.T) {
		err := api.Serve(io.NopCloser(unexpectedInput{t}), io.Discard, manager)
		if !errors.Is(err, unix.EMFILE) {
			t.Fatalf("Serve at EOF = %v, want %v", err, unix.EMFILE)
		}
	})
}
