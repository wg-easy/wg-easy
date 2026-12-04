package api_test

import (
	"bytes"
	"errors"
	"io"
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
		`{"id":4,"method":"tunnel.recover","params":{"name":"../other"}}`,
		`{"id":5,"method":"tunnel.start","params":{"name":"wg0"}}`,
		`{"id":6,"method":"tunnel.apply","params":{"name":"wg0"}}`,
		`{"id":3,"method":"ping"}`,
	}, "\n")
	want := strings.Join([]string{
		`{"id":1,"result":"pong"}`,
		`{"error":"invalid request"}`,
		`{"id":2,"error":"unknown method"}`,
		`{"id":4,"error":"invalid interface name"}`,
		`{"id":5,"error":"tunnel settings require network, device, clients and firewall"}`,
		`{"id":6,"error":"use tunnel.start before applying tunnel updates"}`,
		`{"id":3,"result":"pong"}`,
		"",
	}, "\n")

	var output bytes.Buffer
	if err := api.Serve(io.NopCloser(strings.NewReader(input)), &output, network.NewManager(t.TempDir())); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != want {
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
