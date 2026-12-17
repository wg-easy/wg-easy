package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/api"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
)

func TestServeContinuesAfterInvalidRequest(t *testing.T) {
	input := strings.Join([]string{
		`{"id":1,"method":"ping"}`,
		`{`,
		`{"id":2,"method":"unknown"}`,
		`{"id":4,"method":"tunnel.reconcile","params":{"name":"../other","intent":"boot"}}`,
		`{"id":5,"method":"tunnel.reconcile","params":{"name":"wg0","intent":"invalid"}}`,
		`{"id":6,"method":"tunnel.reconcile","params":{"name":"wg0","intent":"save","serving":{}}}`,
		`{"id":3,"method":"ping"}`,
	}, "\n")
	want := strings.Join([]string{
		`{"id":1,"result":"pong"}`,
		`{"error":"invalid request"}`,
		`{"id":2,"error":"unknown method"}`,
		`{"id":4,"error":"invalid or stale tunnel reconciliation request"}`,
		`{"id":5,"error":"invalid or stale tunnel reconciliation request"}`,
		`{"id":6,"error":"invalid or stale tunnel reconciliation request"}`,
		`{"id":3,"result":"pong"}`,
		"",
	}, "\n")

	// Keep the session open for every diagnostic. EOF cancels queued work.
	server, client := net.Pipe()
	defer client.Close()
	manager := network.NewManager(t.TempDir())
	finished := make(chan error, 1)
	go func() { finished <- api.Serve(server, server, manager) }()
	if _, err := io.WriteString(client, input+"\n"); err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	decoder := json.NewDecoder(client)
	for range strings.Count(input, "\n") + 1 {
		var reply struct {
			ID      uint64           `json:"id,omitempty"`
			Result  any              `json:"result,omitempty"`
			Error   string           `json:"error,omitempty"`
			Outcome *network.Outcome `json:"outcome,omitempty"`
		}
		if err := decoder.Decode(&reply); err != nil {
			t.Fatal(err)
		}
		if (reply.ID >= 4) != (reply.Outcome != nil) {
			t.Fatalf("unexpected lifecycle outcome on reply %d: %+v", reply.ID, reply.Outcome)
		}
		reply.Outcome = nil
		if err := json.NewEncoder(&diagnostics).Encode(reply); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if got := diagnostics.String(); got != want {
		t.Errorf("unexpected replies:\n%s\nwant:\n%s", got, want)
	}
}

func TestServeFinishesFinalReadAtEOF(t *testing.T) {
	for _, tt := range []struct{ method, want string }{
		{"tunnel.ready", `{"id":1,"result":false}`},
		{"tunnel.peerStats", `{"id":1,"error":"interface wg0 is not running under this manager"}`},
	} {
		t.Run(tt.method, func(t *testing.T) {
			input := strings.NewReader(`{"id":1,"method":"` + tt.method + `","params":{"name":"wg0"}}`)
			var output bytes.Buffer
			if err := api.Serve(io.NopCloser(input), &output, network.NewManager(t.TempDir())); err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(output.String()); got != tt.want {
				t.Fatalf("reply = %s, want %s", got, tt.want)
			}
		})
	}
}

type closedOutput struct{}

func (closedOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestServeClosesInputOnWriteFailure(t *testing.T) {
	manager := network.NewManager(t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		input, sender := io.Pipe()
		go func() {
			if _, err := io.WriteString(sender, "{\"id\":1,\"method\":\"ping\"}\n"); err != nil {
				t.Error(err)
			}
		}()
		if err := api.Serve(input, closedOutput{}, manager); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("Serve returned %v, want closed reply stream", err)
		}
		// The input reader must also exit before the synctest bubble finishes.
	})
}

func TestServeAbandonsStalledReplyOnEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := network.NewManager(t.TempDir())
		input, sender := io.Pipe()
		output, reader := net.Pipe()
		defer output.Close()
		defer reader.Close()
		finished := make(chan error, 1)
		go func() { finished <- api.Serve(input, output, manager) }()
		if _, err := io.WriteString(sender, "{\"id\":1,\"method\":\"ping\"}\n"); err != nil {
			t.Fatal(err)
		}
		// Read one byte and leave the rest of the response blocked.
		if _, err := io.ReadFull(reader, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		if err := sender.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-finished; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Serve with stalled output: %v", err)
		}
	})
}
