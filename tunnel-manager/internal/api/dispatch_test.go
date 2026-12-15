package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"testing"
	"testing/synctest"
)

func completion(req *request, result any) completedRequest {
	return completedRequest{reply: response{ID: req.ID, Result: result}, method: req.Method}
}

func TestDispatchKeepsLifecycleAndPeerReadsIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		input := make(chan readResult, 5)
		for i, method := range []string{reconcileMethod, reconcileMethod, peerStatsMethod, readyMethod} {
			input <- readResult{req: &request{ID: uint64(i + 1), Method: method}}
		}
		commands, stats, probes := make(chan *request), make(chan *request), make(chan *request)
		replies := make(chan completedRequest)
		var output bytes.Buffer
		finished := make(chan error, 1)
		go func() {
			finished <- dispatch(input, commands, stats, probes, replies, json.NewEncoder(&output), nil)
		}()

		start := <-commands
		poll := <-stats
		probe := <-probes
		replies <- completion(probe, true)
		replies <- completion(start, nil)
		apply := <-commands
		replies <- completion(apply, nil)
		replies <- completion(poll, nil)
		input <- readResult{err: io.EOF}
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
		if got := output.String(); got != "{\"id\":4,\"result\":true}\n{\"id\":1}\n{\"id\":2}\n{\"id\":3}\n" {
			t.Fatalf("unexpected reply order: %s", got)
		}
	})
}

func TestBusyReadsDoNotBlockOtherWorkersOrShutdown(t *testing.T) {
	for _, busyMethod := range []string{peerStatsMethod, readyMethod} {
		t.Run(busyMethod, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testBusyReader(t, busyMethod)
			})
		})
	}
}

func testBusyReader(t *testing.T, busyMethod string) {
	input := make(chan readResult)
	commands, stats, probes := make(chan *request), make(chan *request), make(chan *request)
	replies := make(chan completedRequest)
	finished := make(chan error, 1)
	var output bytes.Buffer
	go func() {
		finished <- dispatch(input, commands, stats, probes, replies, json.NewEncoder(&output), nil)
	}()
	busy, other, otherMethod, busyError := stats, probes, readyMethod, "peer statistics are busy"
	if busyMethod == readyMethod {
		busy, other, otherMethod, busyError = probes, stats, peerStatsMethod, "tunnel readiness is busy"
	}
	input <- readResult{req: &request{ID: 1, Method: busyMethod}}
	active := <-busy
	for i := range maxQueuedReads + 1 {
		input <- readResult{req: &request{ID: uint64(i + 2), Method: busyMethod}}
	}
	// An unrelated completion with a reused ID must not release the active reader.
	input <- readResult{req: &request{ID: active.ID, Method: otherMethod}}
	replies <- completion(<-other, true)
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
		{ID: maxQueuedReads + 2, Status: 503, Error: busyError},
		{ID: active.ID, Result: true},
		{ID: ping.ID, Result: "pong"},
	} {
		var got response
		if err := decoder.Decode(&got); err != nil || got != want {
			t.Fatalf("reply = %+v, %v; want %+v", got, err, want)
		}
	}
	for i := range maxQueuedReads {
		var got response
		if err := decoder.Decode(&got); err != nil || got.ID != uint64(i+2) || got.Status != 503 {
			t.Fatalf("queued poll %d: %+v, %v", i, got, err)
		}
	}
	var got response
	if err := decoder.Decode(&got); err != nil || got.ID != active.ID || got.Result != true {
		t.Fatalf("active poll: %+v, %v", got, err)
	}
}

func TestEOFBeforeDispatchPreservesLifecycleOutcomes(t *testing.T) {
	requests := []struct{ method, params, intent string }{
		{reconcileMethod, `{"intent":"save"}`, "save"},
		{reconcileMethod, `{"intent":"maintain"}`, "maintain"},
		{reconcileMethod, `{"intent":"revoke"}`, "revoke"},
		{reconcileMethod, `{"intent":"boot"}`, "boot"},
		{reconcileMethod, `{"intent":"restart"}`, "restart"},
		{reconcileMethod, `{"intent":"restart","resume":{"operation":"activate"}}`, "restart"},
		{reconcileMethod, `{"intent":"boot","resume":{"operation":"recover"}}`, "boot"},
		{"tunnel.check", "", ""},
	}
	input := make(chan readResult, len(requests)+1)
	for i, entry := range requests {
		req := &request{ID: uint64(i + 1), Method: entry.method}
		if entry.params != "" {
			req = decodeRequest([]byte(fmt.Sprintf(`{"id":%d,"method":%q,"params":%s}`, req.ID, entry.method, entry.params)))
		}
		input <- readResult{req: req}
	}
	input <- readResult{err: io.EOF}
	var output bytes.Buffer
	// No command worker is available before EOF. The dispatcher must
	// drain accepted requests without executing any of them.
	if err := dispatch(input, nil, nil, nil, nil, json.NewEncoder(&output), nil); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(&output)
	for i, entry := range requests {
		var got response
		if err := decoder.Decode(&got); err != nil || got.ID != uint64(i+1) || got.Status != 503 || got.Error == "" {
			t.Fatalf("canceled %s: %+v (%v)", entry.method, got, err)
		}
		if entry.intent == "" {
			if got.Outcome != nil {
				t.Fatal("check returned a lifecycle outcome")
			}
			continue
		}
		o := got.Outcome
		if o == nil || o.Operation != "reconcile" || string(o.Intent) != entry.intent || o.Generation != "unknown" || o.Ready || o.AccessConfirmed || o.Next != "recover" {
			t.Errorf("canceled %s must not confirm any effects: %+v", entry.intent, o)
		}
	}
}
