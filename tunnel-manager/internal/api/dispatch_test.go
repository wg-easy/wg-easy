package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
)

func completion(req *request, result any) completedRequest {
	return completedRequest{reply: response{ID: req.ID, Result: result}, method: req.Method}
}

func TestDispatchPreservesUnstartedCommandsOnReadFailure(t *testing.T) {
	input := make(chan readResult, 2)
	req := &request{ID: 1, Method: reconcileMethod}
	last := &request{ID: 2, Method: reconcileMethod}
	input <- readResult{req: req}
	input <- readResult{req: last, err: io.ErrUnexpectedEOF}
	var lifecycle requestQueue
	if err := dispatch(input, &lifecycle, nil, nil, nil, io.Discard, nil); err != io.ErrUnexpectedEOF {
		t.Fatalf("unexpected dispatch error: %v", err)
	}
	if len(lifecycle.pending) != 2 || lifecycle.pending[0] != req || lifecycle.pending[1] != last {
		t.Fatalf("lost unstarted command: %v", lifecycle.pending)
	}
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
			finished <- dispatch(input, &requestQueue{jobs: commands}, stats, probes, replies, &output, nil)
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
		finished <- dispatch(input, &requestQueue{jobs: commands}, stats, probes, replies, &output, nil)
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
	input <- readResult{req: &request{ID: active.ID, Method: "tunnel.check"}}
	check := <-commands
	replies <- completion(check, true)
	input <- readResult{err: io.EOF}
	replies <- completion(active, true)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(&output)
	for _, want := range []response{
		{ID: maxQueuedReads + 2, Status: 503, Error: busyError},
		{ID: active.ID, Result: true},
		{ID: check.ID, Result: true},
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
		{reconcileMethod, `{"unexpected":true,"intent":"save"}`, "save"},
		{reconcileMethod, `{"intent":"restart","unexpected":true}`, "restart"},
		{reconcileMethod, `{"clients":false,"intent":"boot"}`, "boot"},
		{reconcileMethod, `{"intent":"boot","clients":false}`, "boot"},
		{reconcileMethod, `{"mtu":"bad","intent":"save"}`, "save"},
		{reconcileMethod, `{"intent":"save","mtu":"bad"}`, "save"},
		{reconcileMethod, `{"name":false,"intent":"restart"}`, "restart"},
		{"tunnel.check", "", ""},
		{verifyMethod, "", ""},
		{"unknown", "", ""},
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
	var lifecycle requestQueue
	if err := dispatch(input, &lifecycle, nil, nil, nil, &output, nil); err != nil {
		t.Fatal(err)
	}
	if len(lifecycle.pending) != len(requests) {
		t.Fatalf("lost queued requests at EOF: %d", len(lifecycle.pending))
	}
	decoder := json.NewDecoder(&output)
	for i, entry := range requests {
		var got response
		if err := decoder.Decode(&got); err != nil || got.ID != uint64(i+1) || got.Status != 503 || got.Error == "" {
			t.Fatalf("canceled %s: %+v (%v)", entry.method, got, err)
		}
		if entry.intent == "" {
			if got.Outcome != nil {
				t.Fatalf("%s returned a lifecycle outcome", entry.method)
			}
			continue
		}
		want := network.Outcome{Operation: "reconcile", Intent: network.Intent(entry.intent), Generation: network.Unknown, RestartRequired: true, Next: network.Recover}
		if got.Outcome == nil || *got.Outcome != want {
			t.Errorf("canceled %s must not confirm any effects: %+v", entry.params, got.Outcome)
		}
	}
}

func TestWithdrawalDuringHandoff(t *testing.T) {
	for _, intent := range []string{"revoke", "maintain"} {
		t.Run(intent, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const key = "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
				line := fmt.Sprintf(`{"id":7,"method":"tunnel.reconcile","params":{"name":"wg0","intent":%q,"revokedKeys":[%q]}}`, intent, key)
				done := make(chan struct{})
				var handoff requestHandoff
				go handoff.readRequests(strings.NewReader(line+"\n"), make(chan readResult), done, func() {})
				// Leave the decoded request blocked on delivery, then end
				// dispatch as a broken pipe or daemon exit would.
				synctest.Wait()
				close(done)
				got := handoff.stop()
				if got == nil || got.rejected || got.ID != 7 || got.Method != reconcileMethod || string(got.reconcile.Intent) != intent {
					t.Fatalf("lost decoded withdrawal at shutdown: %+v", got)
				}
				keys := got.reconcile.RevokedKeys
				if len(keys) != 1 || keys[0] != key {
					t.Fatalf("lost withdrawal keys: %v", keys)
				}
			})
		})
	}
}

func TestShutdownDoesNotWaitForStalledInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, sender := io.Pipe()
		done := make(chan struct{})
		var handoff requestHandoff
		go handoff.readRequests(reader, make(chan readResult), done, func() {
			t.Error("late read touched the closed session")
		})
		synctest.Wait()
		close(done)
		if got := handoff.stop(); got != nil {
			t.Fatalf("unexpected request during stalled read: %+v", got)
		}
		// Only release the read after the lifecycle thread has finished.
		sender.Close()
	})
}

func TestEOFClosesAdmissionBeforeDispatchReceivesIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, disconnect := context.WithCancel(t.Context())
		defer disconnect()
		input := make(chan readResult)
		var handoff requestHandoff
		done := make(chan struct{})
		go handoff.readRequests(strings.NewReader(`{"id":7,"method":"tunnel.reconcile","params":{"name":"wg0","intent":"restart"}}`+"\n"), input, done, disconnect)
		queued := <-input
		// The dispatcher can still select the queued command before EOF.
		synctest.Wait()
		if ctx.Err() == nil {
			t.Fatal("reader waited to disconnect until dispatch received EOF")
		}
		got := handle(ctx, queued.req, network.NewManager(t.TempDir()))
		if got.Status != 503 || got.ID != 7 || got.Outcome == nil || got.Outcome.Intent != "restart" || got.Outcome.Generation != network.Unknown || got.Outcome.Next != network.Recover {
			t.Fatalf("admitted a queued command after disconnect: %+v", got)
		}
		if end := <-input; end.req != nil || end.err != io.EOF {
			t.Fatalf("expected EOF, got %+v", end)
		}
		close(done)
		if got := handoff.stop(); got != nil {
			t.Fatalf("returned an already delivered request: %+v", got)
		}
	})
}

type interruptedWriter struct{ interrupt, returned chan struct{} }

func (w interruptedWriter) Write([]byte) (int, error) {
	<-w.interrupt
	time.Sleep(time.Millisecond)
	close(w.returned)
	return 0, context.DeadlineExceeded
}

func (w interruptedWriter) SetWriteDeadline(time.Time) error {
	close(w.interrupt)
	return nil
}

func TestDispatchJoinsInterruptedWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		input := make(chan readResult, 1)
		input <- readResult{req: &request{ID: 1, Method: reconcileMethod}, err: io.EOF}
		w := interruptedWriter{make(chan struct{}), make(chan struct{})}
		if err := dispatch(input, new(requestQueue), nil, nil, nil, w, nil); err != context.DeadlineExceeded {
			t.Fatalf("stalled reply: %v", err)
		}
		select {
		case <-w.returned:
		default:
			t.Fatal("dispatch returned before the interrupted write completed")
		}
	})
}
