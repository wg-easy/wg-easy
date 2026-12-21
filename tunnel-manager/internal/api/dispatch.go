package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
)

type completedRequest struct {
	reply  response
	method string
}

type requestQueue struct {
	jobs      chan<- *request
	pending   []*request
	active    bool
	busyError string
}

func (q *requestQueue) next() (chan<- *request, *request) {
	if q.active || len(q.pending) == 0 {
		return nil, nil
	}
	return q.jobs, q.pending[0]
}

func (q *requestQueue) sent() {
	q.active = true
	q.pending[0] = nil
	q.pending = q.pending[1:]
}

// At EOF allow one request per reader to finish, including a final JSON
// request delivered with EOF before its worker had a chance to receive it.
// Never dispatch queued lifecycle work on a disconnected session. A pending
// manual restart could acknowledge the hook interrupted by this same EOF.
func (q *requestQueue) close(output *json.Encoder, reader bool) (int, error) {
	keep := 0
	if reader && !q.active && len(q.pending) > 0 {
		keep = 1
	}
	canceled := q.pending[keep:]
	for _, req := range canceled {
		if err := output.Encode(closingReply(req)); err != nil {
			return 0, err
		}
	}
	clear(canceled)
	q.pending = q.pending[:keep]
	return len(canceled), nil
}

func closingReply(req *request) response {
	reply := response{ID: req.ID, Status: http.StatusServiceUnavailable, Error: "tunnel manager is closing"}
	if op, _ := req.lifecycle(); op != "" {
		reply.Outcome = unverified(op)
		reply.Outcome.Intent = req.reconcile.Intent
	}
	return reply
}

func unverified(op network.Operation) *network.Outcome {
	return &network.Outcome{Operation: op, Generation: network.Unknown, RestartRequired: true, Next: network.Recover}
}

const (
	maxQueuedReads = 8
	readGrace      = 250 * time.Millisecond
)

// Hooks, statistics dumps and readiness probes have independent workers. Only this
// dispatcher writes stdout, so replies can complete in either order.
func dispatch(inputs <-chan readResult, commands, stats, probes chan<- *request, replies <-chan completedRequest, stream io.Writer, crashes <-chan error, discarded *[]*request) error {
	lifecycle := requestQueue{jobs: commands}
	// A failed reply or worker exit can end dispatch before stdin closes.
	defer func() { *discarded = append(*discarded, lifecycle.pending...) }()
	peerStats := requestQueue{jobs: stats, busyError: "peer statistics are busy"}
	readiness := requestQueue{jobs: probes, busyError: "tunnel readiness is busy"}
	queueFor := func(method string) *requestQueue {
		switch method {
		case peerStatsMethod:
			return &peerStats
		case readyMethod:
			return &readiness
		default:
			return &lifecycle
		}
	}
	// Serialize before handing bytes to the writer. Neither a blocked write
	// nor an abandoned stream can retain a reference to manager state.
	var queued bytes.Buffer
	output := json.NewEncoder(&queued)
	var writing <-chan error
	var stalled <-chan time.Time
	defer func() {
		if writing != nil {
			if w, ok := stream.(interface{ SetWriteDeadline(time.Time) error }); ok {
				if err := w.SetWriteDeadline(time.Now()); err == nil {
					<-writing
				}
			}
		}
	}()
	outstanding := 0
	for inputs != nil || outstanding > 0 || writing != nil || queued.Len() != 0 {
		if writing == nil && queued.Len() != 0 {
			data := queued.Bytes()
			queued = bytes.Buffer{}
			finished := make(chan error, 1)
			writing = finished
			go func() {
				n, err := stream.Write(data)
				if err == nil && n != len(data) {
					err = io.ErrShortWrite
				}
				finished <- err
			}()
		}
		sendCommand, command := lifecycle.next()
		sendStats, poll := peerStats.next()
		sendProbe, probe := readiness.next()
		if writing != nil {
			// Preserve delivery order and avoid starting another operation
			// before noticing a broken pipe. Still observe EOF and crashes.
			sendCommand, sendStats, sendProbe = nil, nil, nil
			if inputs == nil && stalled == nil {
				// A prompt device can still have a slow reply reader. Leave
				// the majority of the eight-second budget for teardown.
				stalled = time.After(3 * time.Second)
			}
		}
		select {
		case err := <-crashes:
			return err
		case <-stalled:
			return context.DeadlineExceeded
		case err := <-writing:
			writing = nil
			if err != nil {
				return err
			}
			if queued.Len() == 0 {
				stalled = nil
			}
		case r := <-inputs:
			// ReadBytes may return a complete command with a terminal error.
			// Queue it before returning so teardown keeps its withdrawal.
			if req := r.req; req != nil {
				queue := queueFor(req.Method)
				if queue.busyError != "" && len(queue.pending) >= maxQueuedReads {
					if err := output.Encode(response{ID: req.ID, Status: http.StatusServiceUnavailable, Error: queue.busyError}); err != nil {
						return err
					}
				} else {
					queue.pending = append(queue.pending, req)
					outstanding++
				}
			}
			if r.err == io.EOF {
				inputs = nil
				// Return unstarted commands to the lifecycle thread. Only it
				// can retain withdrawal targets for shutdown hooks.
				*discarded = append(*discarded, lifecycle.pending...)
				for _, queue := range []*requestQueue{&lifecycle, &peerStats, &readiness} {
					canceled, err := queue.close(output, queue != &lifecycle)
					if err != nil {
						return err
					}
					outstanding -= canceled
				}
			} else if r.err != nil {
				return r.err
			}
		case sendCommand <- command:
			lifecycle.sent()
		case sendStats <- poll:
			peerStats.sent()
		case sendProbe <- probe:
			readiness.sent()
		case completed := <-replies:
			queueFor(completed.method).active = false
			select {
			case err := <-crashes:
				return err
			default:
			}
			if err := output.Encode(completed.reply); err != nil {
				return err
			}
			outstanding--
		}
	}
	return nil
}
