package api

import (
	"encoding/json"
	"io"
	"net/http"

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
		reply := response{ID: req.ID, Status: http.StatusServiceUnavailable, Error: "tunnel manager is closing"}
		if op, _ := req.lifecycle(); op != "" {
			reply.Outcome = unverified(op)
			reply.Outcome.Intent = req.reconcile.Intent
		}
		if err := output.Encode(reply); err != nil {
			return 0, err
		}
	}
	clear(canceled)
	q.pending = q.pending[:keep]
	return len(canceled), nil
}

func unverified(op network.Operation) *network.Outcome {
	return &network.Outcome{Operation: op, Generation: network.Unknown, RestartRequired: true, Next: network.Recover}
}

const maxQueuedReads = 8

// Hooks, statistics dumps and readiness probes have independent workers. Only this
// dispatcher writes stdout, so replies can complete in either order.
func dispatch(inputs <-chan readResult, commands, stats, probes chan<- *request, replies <-chan completedRequest, output *json.Encoder, crashes <-chan error) error {
	lifecycle := requestQueue{jobs: commands}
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
	outstanding := 0
	for inputs != nil || outstanding > 0 {
		sendCommand, command := lifecycle.next()
		sendStats, poll := peerStats.next()
		sendProbe, probe := readiness.next()
		select {
		case err := <-crashes:
			return err
		case r := <-inputs:
			if r.err == io.EOF {
				inputs = nil
			} else if r.err != nil {
				return r.err
			}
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
			if inputs == nil {
				for _, queue := range []*requestQueue{&lifecycle, &peerStats, &readiness} {
					canceled, err := queue.close(output, queue != &lifecycle)
					if err != nil {
						return err
					}
					outstanding -= canceled
				}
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
