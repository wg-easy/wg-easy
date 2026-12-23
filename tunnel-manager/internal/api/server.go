// Package api serves the wg-easy tunnel manager's JSON protocol.
package api

import (
	"bufio"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

type request struct {
	reconcile   network.ReconcileRequest
	verifyToken string
	rejected    bool
	ID          uint64            `json:"id"`
	Method      string            `json:"method"`
	Params      network.SaveProbe `json:"params"`
}

type response struct {
	ID      uint64           `json:"id,omitempty"`
	Outcome *network.Outcome `json:"outcome,omitempty"`
	Result  any              `json:"result,omitempty"`
	Status  int              `json:"status,omitempty"`
	Error   string           `json:"error,omitempty"`
}

const peerStatsMethod = "tunnel.peerStats"
const readyMethod = "tunnel.ready"
const reconcileMethod = "tunnel.reconcile"
const verifyMethod = "tunnel.verifyPublication"

func (req *request) isReconcile() bool {
	return req.Method == reconcileMethod && req.ID != 0
}

func (req *request) rememberWithdrawal(manager *network.Manager) {
	if req.isReconcile() && !req.rejected {
		manager.RememberWithdrawal(req.reconcile)
	}
}

// Rejected and undispatched commands cannot report a previous observation.
func (req *request) outcome(manager *network.Manager) *network.Outcome {
	if !req.isReconcile() {
		return nil
	}
	if manager == nil {
		return &network.Outcome{
			Operation: "reconcile", Intent: req.reconcile.Intent,
			Generation: network.Unknown, RestartRequired: true, Next: network.Recover,
		}
	}
	return new(manager.Outcome(req.reconcile.Name))
}

func handle(ctx context.Context, req *request, manager *network.Manager) response {
	// The command session ends at EOF. Accepted polls use their separate
	// context until the read grace expires.
	if ctx.Err() != nil {
		req.rememberWithdrawal(manager)
		return closingReply(req)
	}
	result, err := req.execute(ctx, manager)
	reply := response{ID: req.ID, Result: result}
	if err != nil {
		reply = errorResponse(req, manager, err)
	}
	if errors.Is(err, network.ErrInvalidReconcile) {
		reply.Outcome = req.outcome(nil)
	} else {
		reply.Outcome = req.outcome(manager)
	}
	return reply
}

func (req *request) execute(ctx context.Context, manager *network.Manager) (any, error) {
	// Read workers never consult the session's mutable continuation.
	read := req.Method == peerStatsMethod || req.Method == readyMethod
	if !read && req.Method != reconcileMethod && req.Method != verifyMethod && manager.AwaitingResponse() {
		return nil, network.ErrInvalidReconcile
	}
	if req.ID == 0 || req.Method == "" {
		return nil, errors.New("invalid request")
	}
	p := &req.Params
	switch req.Method {
	case peerStatsMethod:
		return readPeerStats(ctx, manager, p.Name)
	case readyMethod:
		return manager.ServingReady(ctx, p.Name), nil

	case reconcileMethod:
		if req.rejected {
			return nil, network.ErrInvalidReconcile
		}
		return manager.Reconcile(req.reconcile)
	case verifyMethod:
		if req.rejected {
			return nil, network.ErrInvalidReconcile
		}
		return manager.VerifyPublication(p.Name, req.verifyToken)
	case "tunnel.check":
		if req.rejected {
			return nil, errors.New("invalid tunnel check")
		}
		return true, manager.Check(*p)

	default:
		return nil, errors.New("unknown method")
	}
}

func errorResponse(req *request, manager *network.Manager, err error) response {
	_, policyConflict := errors.AsType[policy.AllocationError](err)
	reply := response{ID: req.ID, Error: err.Error()}
	routing := network.RestartCauseFor(err) == network.Routing
	_, invalidPeer := errors.AsType[vpn.PeerConfigError](err)
	_, dnsFailure := errors.AsType[*net.DNSError](err)
	switch {
	case errors.Is(err, network.ErrHookHold), errors.Is(err, hooks.ErrUnconfirmedGroup):
		reply.Status = http.StatusServiceUnavailable
	case errors.Is(err, firewall.ErrMissingTool):
		reply.Status = http.StatusBadRequest
	case errors.Is(err, network.ErrInvalidReconcile), errors.Is(err, network.ErrStaleSnapshot), policyConflict, errors.Is(err, network.ErrRouteConflict),
		errors.Is(err, network.ErrForeignLink), errors.Is(err, network.ErrLinkExists), errors.Is(err, state.ErrConfigBusy):
		reply.Status = http.StatusConflict
	case invalidPeer, errors.Is(err, network.ErrAutomaticMTU), errors.Is(err, network.ErrRoutedReply),
		errors.Is(err, vpn.ErrPacketDescription), errors.Is(err, vpn.ErrAmneziaSettings):
		reply.Status = http.StatusUnprocessableEntity
	case dnsFailure, routing:
		reply.Status = http.StatusInternalServerError
	}
	// A pending restoration has no final serving state to report yet.
	if !routing || (req.Method == reconcileMethod && manager.Outcome(req.Params.Name).RestorePending) {
		return reply
	}
	reply.Error = strings.TrimSuffix(reply.Error, ".") + ". "
	link, statusErr := manager.Status(req.Params.Name)
	switch {
	case statusErr != nil:
		reply.Error += "Could not verify whether the tunnel is running."
	case link != nil && link.Owned && link.Up:
		reply.Error += "The tunnel is still running. Some routing changes may have been applied."
	default:
		reply.Error += "The wg-easy tunnel is down."
	}
	return reply
}

type readResult struct {
	req *request
	err error
}

// The reconciliation envelope has its own strict schema. A permissive Startup
// decode could silently drop a token or address plan from a grant response.
func decodeRequest(line []byte) *request {
	req := new(request)
	if json.Unmarshal(line, req) != nil {
		req.Method = ""
		return req
	}
	if req.Method == "tunnel.check" {
		req.rejected = jsonv2.Unmarshal(line, req, jsonv2.RejectUnknownMembers(true)) != nil
	} else if req.Method == verifyMethod {
		var probe struct {
			ID     uint64 `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name  string `json:"name"`
				Token string `json:"token"`
			} `json:"params"`
		}
		req.rejected = jsonv2.Unmarshal(line, &probe, jsonv2.RejectUnknownMembers(true)) != nil
		req.verifyToken = probe.Params.Token
	} else if req.Method == reconcileMethod {
		var command struct {
			ID     uint64                   `json:"id"`
			Method string                   `json:"method"`
			Params network.ReconcileRequest `json:"params"`
		}
		req.rejected = jsonv2.Unmarshal(line, &command, jsonv2.RejectUnknownMembers(true)) != nil
		req.reconcile = command.Params
		if req.rejected && req.reconcile.Intent == "" {
			// Strict decoding may stop before the intent. Read only the
			// label for the rejection, without accepting any command.
			var label struct {
				Params struct {
					Intent network.Intent `json:"intent"`
				} `json:"params"`
			}
			if jsonv2.Unmarshal(line, &label) == nil {
				req.reconcile.Intent = label.Params.Intent
			}
		}
	}
	return req
}

// A failed reply or daemon exit can stop dispatch during delivery. Shutdown
// waits for this one handoff, never for a potentially blocked stdin read.
type requestHandoff struct {
	mu      sync.Mutex
	stopped bool
	pending *request
}

// Call after closing done so any blocked send can finish first.
func (handoff *requestHandoff) stop() *request {
	handoff.mu.Lock()
	defer handoff.mu.Unlock()
	handoff.stopped = true
	return handoff.pending
}

func (handoff *requestHandoff) readRequests(input io.Reader, requests chan<- readResult, done <-chan struct{}, disconnect context.CancelFunc) {
	deliver := func(line []byte, err error) bool {
		handoff.mu.Lock()
		defer handoff.mu.Unlock()
		if handoff.stopped {
			// A stalled read may return after Serve has finished.
			return false
		}
		// Dispatch may hand off a queued command while we are delivering EOF.
		// Close admission as soon as the disconnect is observable.
		if err != nil {
			disconnect()
		}
		var req *request
		if len(line) != 0 {
			req = decodeRequest(line)
		}
		select {
		case requests <- readResult{req, err}:
			return err == nil
		case <-done:
			handoff.pending = req
			return false
		}
	}
	reader := bufio.NewReader(input)
	for {
		line, err := reader.ReadBytes('\n')
		if !deliver(line, err) {
			return
		}
	}
}

// Serve keeps lifecycle operations in input order on the caller's OS thread.
// Readiness and peer statistics each have a worker in the same network namespace.
// Serve owns the process's only session and closes input on exit. A stalled
// Write can outlive Serve when output does not support write deadlines.
func Serve(input io.ReadCloser, output io.Writer, manager *network.Manager) (err error) {
	defer func() { err = errors.Join(err, input.Close()) }()
	ctx, cancelSession, endSession := manager.OpenSession()
	defer endSession()
	reads, cancelReads := context.WithCancel(context.Background())
	defer cancelReads()
	done := make(chan struct{})
	commands, stats, probes := make(chan *request), make(chan *request), make(chan *request)
	replies := make(chan completedRequest)
	worker := func(ctx context.Context, jobs <-chan *request) {
		for {
			select {
			case <-done:
				return
			case req := <-jobs:
				reply := handle(ctx, req, manager)
				select {
				case replies <- completedRequest{reply: reply, method: req.Method}:
				case <-done:
					return
				}
			}
		}
	}
	var readers sync.WaitGroup
	defer readers.Wait()
	for _, jobs := range []chan *request{stats, probes} {
		readers.Add(1)
		err := startReadWorker(func() {
			defer readers.Done()
			worker(reads, jobs)
		})
		if err != nil {
			readers.Done()
			close(done)
			return fmt.Errorf("start tunnel read worker: %w", err)
		}
	}
	inputs := make(chan readResult)
	var handoff requestHandoff
	go func() {
		handoff.readRequests(input, inputs, done, cancelSession)
		// EOF drains one accepted poll per reader. Give responsive devices time
		// to reply while keeping stalled reads within the shutdown budget.
		select {
		case <-time.After(readGrace):
			cancelReads()
		case <-done:
		}
	}()
	finished := make(chan error, 1)
	lifecycle := requestQueue{jobs: commands}
	go func() {
		finished <- dispatch(inputs, &lifecycle, stats, probes, replies, output, manager.Crashes())
		cancelSession() // A failed reply or daemon exit ends the session even with stdin open.
		cancelReads()
		close(done)
	}()
	worker(ctx, commands)
	err = <-finished
	if req := handoff.stop(); req != nil {
		req.rememberWithdrawal(manager)
	}
	for _, req := range lifecycle.pending {
		req.rememberWithdrawal(manager)
	}
	return err
}
