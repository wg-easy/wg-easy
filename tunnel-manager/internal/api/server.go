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
	ID          uint64    `json:"id"`
	Method      string    `json:"method"`
	Params      saveProbe `json:"params"`
}

// Only the inputs to save-time checks cross this boundary. In particular,
// a full restart plan can reconcile grants and belongs to tunnel.reconcile.
type saveProbe struct {
	Name          string   `json:"name"`
	FilterTables  bool     `json:"filterTables"`
	ReplyFamilies []string `json:"replyFamilies"`
	DisableIPv6   bool     `json:"disableIpv6"`
	MTU           int      `json:"mtu"`
	Device        *struct {
		Amnezia *vpn.AmneziaSettings `json:"amnezia"`
	} `json:"device"`
	Clients []struct {
		PublicKey      string  `json:"publicKey"`
		ServerEndpoint *string `json:"serverEndpoint"`
	} `json:"clients"`
}

func (p saveProbe) check(m *network.Manager) error {
	s := network.Startup{DisableIPv6: p.DisableIPv6, MTU: p.MTU}
	if p.Device != nil {
		s.Device = &vpn.DeviceSettings{Amnezia: p.Device.Amnezia}
	}
	if p.Clients != nil {
		s.Clients = make([]network.ClientSettings, len(p.Clients))
		for i, client := range p.Clients {
			s.Clients[i].PublicKey = client.PublicKey
			s.Clients[i].ServerEndpoint = client.ServerEndpoint
		}
	}
	return m.Check(p.Name, p.FilterTables, p.ReplyFamilies, s)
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

func (req *request) rememberWithdrawal(manager *network.Manager) {
	if req.Method == reconcileMethod && req.ID != 0 && !req.rejected {
		manager.RememberWithdrawal(req.reconcile)
	}
}

func handle(ctx context.Context, req *request, manager *network.Manager) response {
	// The command session ends at EOF. Accepted polls use their separate
	// context until the read grace expires.
	if ctx.Err() != nil {
		req.rememberWithdrawal(manager)
		return closingReply(req)
	}
	op, run := req.lifecycle()
	var result any
	var err error
	// Read workers never consult the session's mutable continuation.
	read := req.Method == peerStatsMethod || req.Method == readyMethod || req.Method == "ping"
	if !read && req.Method != reconcileMethod && req.Method != verifyMethod && manager.AwaitingResponse() {
		err = network.ErrInvalidReconcile
	} else if run != nil {
		result, err = run(manager)
	} else {
		result, err = req.execute(ctx, manager)
	}
	reply := response{ID: req.ID, Result: result}
	if err != nil {
		reply = errorResponse(req, manager, err)
	}
	// Concurrent read workers never touch controller state.
	if op != "" {
		if errors.Is(err, network.ErrInvalidReconcile) {
			reply.Outcome = unverified(op)
			reply.Outcome.Intent = req.reconcile.Intent
		} else {
			reply.Outcome = new(manager.Outcome(req.reconcile.Name))
		}
	}
	return reply
}

// Keep each operation beside its handler. EOF can identify the expected
// reply without dispatching the command or reading a previous outcome.
func (req *request) lifecycle() (network.Operation, func(*network.Manager) (any, error)) {
	if req.ID == 0 {
		return "", nil
	}
	if req.Method == reconcileMethod {
		return "reconcile", func(m *network.Manager) (any, error) {
			if req.rejected {
				return nil, network.ErrInvalidReconcile
			}
			return m.Reconcile(req.reconcile)
		}
	}
	return "", nil
}

func (req *request) execute(ctx context.Context, manager *network.Manager) (any, error) {
	if req.ID == 0 || req.Method == "" {
		return nil, errors.New("invalid request")
	}
	p := &req.Params
	switch req.Method {
	case "ping":
		return "pong", nil
	case peerStatsMethod:
		return readPeerStats(ctx, manager, p.Name)
	case readyMethod:
		return manager.ServingReady(ctx, p.Name), nil

	case verifyMethod:
		if req.rejected {
			return nil, network.ErrInvalidReconcile
		}
		return manager.VerifyPublication(p.Name, req.verifyToken)
	case "tunnel.check":
		if req.rejected {
			return nil, errors.New("invalid tunnel check")
		}
		return true, p.check(manager)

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
// decode could silently drop a ticket or address plan from a grant response.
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
// Serve closes input when the session ends. Callers that reuse the process
// must supply an input whose Close interrupts a pending Read. If output
// does not support write deadlines, a stalled Write can outlive Serve.
// Such output must be discarded on error and never reused for a new session.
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
