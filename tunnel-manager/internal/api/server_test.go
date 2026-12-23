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
	// Keep the session open for every diagnostic. EOF cancels queued work.
	server, client := net.Pipe()
	defer client.Close()
	manager := network.NewManager(t.TempDir())
	finished := make(chan error, 1)
	go func() { finished <- api.Serve(server, server, manager) }()
	decoder := json.NewDecoder(client)
	const invalid = "invalid or stale tunnel reconciliation request"
	for _, tt := range []struct {
		line   string
		id     uint64
		result any
		err    string
		status int
		intent network.Intent
	}{
		{`{"id":1,"method":"tunnel.ready","params":{"name":"wg0"}}`, 1, false, "", 0, ""},
		{`{`, 0, nil, "invalid request", 0, ""},
		{`{"id":2,"method":"ping"}`, 2, nil, "unknown method", 0, ""},
		{`{"method":"tunnel.reconcile","params":{"name":"wg0","intent":"save"}}`, 0, nil, "invalid request", 0, ""},
		{`{"id":4,"method":"tunnel.reconcile","params":{"name":"../other","intent":"boot"}}`, 4, nil, invalid, 409, "boot"},
		{`{"id":5,"method":"tunnel.reconcile","params":{"name":"wg0","intent":"invalid"}}`, 5, nil, invalid, 409, "invalid"},
		{`{"id":6,"method":"tunnel.reconcile","params":{"name":"wg0","serving":{},"intent":"save"}}`, 6, nil, invalid, 409, "save"},
		{`{"id":7,"method":"tunnel.verifyPublication","params":{"name":"wg0","token":"stale"}}`, 7, nil, invalid, 409, ""},
		{`{"id":8,"method":"tunnel.check","params":{"name":"wg0","intent":"save"}}`, 8, nil, "invalid tunnel check", 0, ""},
		{`{"id":9,"method":"tunnel.reconcile","params":{"name":"wg0","mtu":"bad","intent":"restart"}}`, 9, nil, invalid, 409, "restart"},
		{`{"id":10,"method":"tunnel.reconcile","params":{"name":"wg0","intent":"save","clients":false}}`, 10, nil, invalid, 409, "save"},
		{`{"params":{"name":false,"intent":"boot"},"method":"tunnel.reconcile","id":11}`, 11, nil, invalid, 409, "boot"},
		{`{"id":12,"method":"tunnel.ready","params":{"name":"wg0","intent":"save"}}`, 12, nil, "invalid request", 0, ""},
		{`{"id":13,"method":"tunnel.peerStats","params":{"name":"wg0","mtu":"bad"}}`, 13, nil, "invalid request", 0, ""},
		{`{"id":14,"method":"tunnel.reconcile","params":{"name":"wg0","intent":"save","Intent":"revoke"}}`, 14, nil, invalid, 409, "save"},
		{`{"id":15,"method":"tunnel.reconcile","params":{"name":"wg0","intent":"restart","mtu":"bad"}}`, 15, nil, invalid, 409, "restart"},
		{`{"id":16,"method":"tunnel.reconcile","params":{"name":"wg0","clients":false,"intent":"save"}}`, 16, nil, invalid, 409, "save"},
		{`{"id":17,"method":"tunnel.reconcile","params":{"name":"wg0","intent":"save","serving":{}}}`, 17, nil, invalid, 409, "save"},
		{`{"id":18,"method":"tunnel.check","params":{"name":"wg0","intent":false}}`, 18, nil, "invalid tunnel check", 0, ""},
		{`{"params":{"name":"wg0","intent":false},"method":"tunnel.verifyPublication","id":19}`, 19, nil, invalid, 409, ""},
		{`{"id":3,"method":"tunnel.ready","params":{"name":"wg0"}}`, 3, false, "", 0, ""},
	} {
		if _, err := io.WriteString(client, tt.line+"\n"); err != nil {
			t.Fatal(err)
		}
		var reply struct {
			ID      uint64
			Result  any
			Error   string
			Status  int
			Outcome *network.Outcome
		}
		if err := decoder.Decode(&reply); err != nil {
			t.Fatal(err)
		}
		if reply.ID != tt.id || reply.Result != tt.result || reply.Error != tt.err || reply.Status != tt.status {
			t.Errorf("unexpected reply to %s: %+v", tt.line, reply)
		}
		if tt.intent != "" {
			want := network.Outcome{Operation: "reconcile", Intent: tt.intent, Generation: network.Unknown, RestartRequired: true, Next: network.Recover}
			if reply.Outcome == nil || *reply.Outcome != want {
				t.Errorf("rejected %s: %+v", tt.line, reply.Outcome)
			}
		} else if reply.Outcome != nil {
			t.Fatalf("unexpected lifecycle outcome on reply %d: %+v", reply.ID, reply.Outcome)
		}
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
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
			if _, err := io.WriteString(sender, `{"id":1,"method":"tunnel.ready","params":{"name":"wg0"}}`+"\n"); err != nil {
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
		if _, err := io.WriteString(sender, `{"id":1,"method":"tunnel.ready","params":{"name":"wg0"}}`+"\n"); err != nil {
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
