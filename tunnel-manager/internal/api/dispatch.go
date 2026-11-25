package api

import (
	"encoding/json"
	"io"
	"net/http"
)

type completedRequest struct {
	reply     response
	peerStats bool
}

type requestQueue struct {
	jobs    chan<- *request
	pending []*request
}

func (q *requestQueue) next() (chan<- *request, *request) {
	if len(q.pending) == 0 {
		return nil, nil
	}
	return q.jobs, q.pending[0]
}

func (q *requestQueue) sent() {
	q.pending[0] = nil
	q.pending = q.pending[1:]
}

const maxQueuedStats = 8

// A waiting hook or device read must not block the other queue. Only this
// dispatcher writes stdout, so replies can complete in either order.
func dispatch(inputs <-chan readResult, commands, stats chan<- *request, replies <-chan completedRequest, output *json.Encoder, crashes <-chan error) error {
	lifecycle := requestQueue{jobs: commands}
	reads := requestQueue{jobs: stats}
	reading := false
	outstanding := 0
	for inputs != nil || outstanding > 0 {
		sendCommand, command := lifecycle.next()
		sendRead, read := reads.next()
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
				switch {
				case req.Method != peerStatsMethod:
					lifecycle.pending = append(lifecycle.pending, req)
					outstanding++
				case len(reads.pending) < maxQueuedStats:
					reads.pending = append(reads.pending, req)
					outstanding++
				default:
					if err := output.Encode(response{ID: req.ID, Status: http.StatusServiceUnavailable, Error: "peer statistics are busy"}); err != nil {
						return err
					}
				}
			}
			if inputs == nil {
				// Allow one device read to finish, including a final JSON request
				// delivered with EOF before the worker had a chance to receive it.
				keep := 0
				if !reading && len(reads.pending) > 0 {
					keep = 1
				}
				for _, poll := range reads.pending[keep:] {
					if err := output.Encode(response{ID: poll.ID, Status: http.StatusServiceUnavailable, Error: "tunnel manager is closing"}); err != nil {
						return err
					}
					outstanding--
				}
				reads.pending = reads.pending[:keep]
			}
		case sendCommand <- command:
			lifecycle.sent()
		case sendRead <- read:
			reading = true
			reads.sent()
		case completed := <-replies:
			if completed.peerStats {
				reading = false
			}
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
