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
	ID     uint64 `json:"id"`
	Method string `json:"method"`
	Params struct {
		Name   string         `json:"name"`
		Intent network.Intent `json:"intent"`
	} `json:"params"`

	rejected  bool
	reconcile network.ReconcileRequest
	check     network.SaveProbe
	verify    struct {
		Name  string `json:"name"`
		Token string `json:"token"`
	}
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
			Operation: "reconcile", Intent: req.Params.Intent,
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
	if req.ID == 0 || req.Method == "" || (read && req.rejected) {
		return nil, errors.New("invalid request")
	}
	switch req.Method {
	case peerStatsMethod:
		return readPeerStats(ctx, manager, req.Params.Name)
	case readyMethod:
		return manager.ServingReady(ctx, req.Params.Name), nil

	case reconcileMethod:
		if req.rejected {
			return nil, network.ErrInvalidReconcile
		}
		return manager.Reconcile(req.reconcile)
	case verifyMethod:
		if req.rejected {
			return nil, network.ErrInvalidReconcile
		}
		return manager.VerifyPublication(req.verify.Name, req.verify.Token)
	case "tunnel.check":
		if req.rejected {
			return nil, errors.New("invalid tunnel check")
		}
		return true, manager.Check(req.check)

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

// Collect the exact wire labels even after a type error. An unexpected
// field such as "Intent" must not overwrite "intent" on a rejected request.
func decodeRequest(line []byte) *request {
	req := new(request)
	if jsonv2.Unmarshal(line, req, json.DefaultOptionsV1(), jsonv2.MatchCaseInsensitiveNames(false)) != nil {
		if req.isReconcile() {
			req.rejected = true
		} else {
			req.Method = ""
		}
		return req
	}
	switch req.Method {
	case peerStatsMethod, readyMethod:
		var poll struct {
			Name string `json:"name"`
		}
		req.rejected = !decodeCommand(line, &poll)
	case "tunnel.check":
		req.rejected = !decodeCommand(line, &req.check)
	case verifyMethod:
		req.rejected = !decodeCommand(line, &req.verify)
	case reconcileMethod:
		req.rejected = !decodeCommand(line, &req.reconcile)
	}
	return req
}

// Validate the full envelope and only keep parameters from a valid command.
func decodeCommand[T any](line []byte, params *T) bool {
	var command struct {
		ID     uint64 `json:"id"`
		Method string `json:"method"`
		Params T      `json:"params"`
	}
	if jsonv2.Unmarshal(line, &command, jsonv2.RejectUnknownMembers(true)) != nil {
		return false
	}
	*params = command.Params
	return true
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
