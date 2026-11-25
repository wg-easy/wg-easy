package api

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"
	"testing/synctest"
)

func completion(req *request, result any) completedRequest {
	return completedRequest{reply: response{ID: req.ID, Result: result}, peerStats: req.Method == peerStatsMethod}
}

func TestDispatchKeepsLifecycleAndPeerReadsIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		input := make(chan readResult, 5)
		for i, method := range []string{"tunnel.start", "tunnel.apply", "tunnel.peerStats", "tunnel.peerStats"} {
			input <- readResult{req: &request{ID: uint64(i + 1), Method: method}}
		}
		commands, reads := make(chan *request), make(chan *request)
		replies := make(chan completedRequest)
		var output bytes.Buffer
		finished := make(chan error, 1)
		go func() {
			finished <- dispatch(input, commands, reads, replies, json.NewEncoder(&output), nil)
		}()

		start := <-commands
		first := <-reads
		replies <- completion(first, nil)
		second := <-reads
		replies <- completion(start, nil)
		apply := <-commands
		replies <- completion(apply, nil)
		replies <- completion(second, nil)
		input <- readResult{err: io.EOF}
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
		if got := output.String(); got != "{\"id\":3}\n{\"id\":1}\n{\"id\":2}\n{\"id\":4}\n" {
			t.Fatalf("unexpected reply order: %s", got)
		}
	})
}

func TestBusyStatsDoNotBlockCommandsOrShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		input := make(chan readResult)
		commands, reads := make(chan *request), make(chan *request)
		replies := make(chan completedRequest)
		finished := make(chan error, 1)
		var output bytes.Buffer
		go func() {
			finished <- dispatch(input, commands, reads, replies, json.NewEncoder(&output), nil)
		}()
		input <- readResult{req: &request{ID: 1, Method: "tunnel.peerStats"}}
		active := <-reads
		for i := range maxQueuedStats + 1 {
			input <- readResult{req: &request{ID: uint64(i + 2), Method: "tunnel.peerStats"}}
		}
		// The client's reused ID must not let a ping mark the active read as finished.
		input <- readResult{req: &request{ID: active.ID, Method: "ping"}}
		ping := <-commands
		replies <- completion(ping, "pong")
		input <- readResult{err: io.EOF}
		replies <- completion(active, true)
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(&output)
		for _, want := range []response{
			{ID: maxQueuedStats + 2, Status: 503, Error: "peer statistics are busy"},
			{ID: ping.ID, Result: "pong"},
		} {
			var got response
			if err := decoder.Decode(&got); err != nil || got != want {
				t.Fatalf("reply = %+v, %v; want %+v", got, err, want)
			}
		}
		for i := range maxQueuedStats {
			var got response
			if err := decoder.Decode(&got); err != nil || got.ID != uint64(i+2) || got.Status != 503 {
				t.Fatalf("queued poll %d: %+v, %v", i, got, err)
			}
		}
		var got response
		if err := decoder.Decode(&got); err != nil || got.ID != active.ID || got.Result != true {
			t.Fatalf("active poll: %+v, %v", got, err)
		}
	})
}
