// Package api serves the wg-easy tunnel manager's JSON protocol.
package api

import (
	"bufio"
	"context"
	"encoding/json"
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
		Name string `json:"name"`
		Kind string `json:"kind"`
		network.Startup
		ExportFields  map[int]network.PeerExport `json:"exportFields"`
		FilterTables  bool                       `json:"filterTables"`
		ReplyFamilies []string                   `json:"replyFamilies"`
		Ticket        string                     `json:"ticket"`
		Warm          bool                       `json:"warm"`
		ManualRestart bool                       `json:"manualRestart"`
	} `json:"params"`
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

func handle(ctx context.Context, req *request, manager *network.Manager) response {
	op, run := req.lifecycle()
	var result any
	var err error
	if run != nil {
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
		reply.Outcome = new(manager.Outcome(req.Params.Name))
	}
	return reply
}

// Keep each operation beside its handler. EOF can identify the expected
// reply without dispatching the command or reading a previous outcome.
func (req *request) lifecycle() (network.Operation, func(*network.Manager) (any, error)) {
	if req.ID == 0 {
		return "", nil
	}
	p := &req.Params
	switch req.Method {
	case "tunnel.prepare":
		return "prepare", func(m *network.Manager) (any, error) {
			return m.PrepareStart(p.Name, p.Kind, p.Warm, p.ManualRestart, p.ReplyFamilies, p.Startup)
		}
	case "tunnel.start":
		if p.Ticket != "" {
			return "activate", func(m *network.Manager) (any, error) {
				return startResult(m.Activate(p.Name, p.Kind, p.Ticket))
			}
		}
		return "start", func(m *network.Manager) (any, error) {
			return startResult(m.StartTunnel(p.Name, p.Kind, p.Startup))
		}
	case "tunnel.apply":
		return "apply", func(m *network.Manager) (any, error) {
			return updateResult(m.ApplySettings(p.Name, p.Startup))
		}
	case "tunnel.rebuild":
		return "rebuild", func(m *network.Manager) (any, error) {
			return updateResult(m.RecoverServing(p.Name, p.Startup))
		}
	case "tunnel.reconcileAccess":
		return "access", func(m *network.Manager) (any, error) {
			return true, m.ReconcileAccess(p.Name, p.Startup, p.ExportFields)
		}
	case "tunnel.recover":
		return "recover", func(m *network.Manager) (any, error) {
			return true, m.Recover(p.Name, p.ManualRestart, p.RevokedKeys...)
		}
	}
	return "", nil
}

func startResult(link *network.Status, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	reply := struct {
		*network.Status
		PendingRoutes string `json:"pendingRoutes,omitempty"`
	}{Status: link}
	if link.PendingRoutes != nil {
		reply.PendingRoutes = link.PendingRoutes.Error()
	}
	return reply, nil
}

func updateResult(err error) (any, error) {
	if network.OnlyPendingRestart(err) {
		return struct {
			RestartReason string `json:"restartReason"`
		}{err.Error()}, nil
	}
	return true, err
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
		return manager.Ready(ctx, p.Name), nil
	case "tunnel.startedPlan":
		return manager.StartedPlan(p.Name)
	case "tunnel.maintainRoutes":
		return true, manager.MaintainRoutes(p.Name)
	case "tunnel.check":
		return true, manager.Check(p.Name, p.FilterTables, p.ReplyFamilies, p.Startup)
	case "tunnel.saveHeldConfig":
		return true, manager.SaveHeldConfig(p.Name, p.Startup)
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
	case policyConflict, errors.Is(err, network.ErrRouteConflict),
		errors.Is(err, network.ErrForeignLink), errors.Is(err, network.ErrLinkExists), errors.Is(err, state.ErrConfigBusy):
		reply.Status = http.StatusConflict
	case invalidPeer, errors.Is(err, network.ErrAutomaticMTU), errors.Is(err, network.ErrRoutedReply),
		errors.Is(err, vpn.ErrPacketDescription), errors.Is(err, vpn.ErrAmneziaSettings):
		reply.Status = http.StatusUnprocessableEntity
	case dnsFailure, routing:
		reply.Status = http.StatusInternalServerError
	}
	// A pending restoration has no final serving state to report yet.
	if !routing || (req.Method == "tunnel.prepare" && manager.Outcome(req.Params.Name).RestorePending) {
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

func readRequests(input io.Reader, requests chan<- readResult, done <-chan struct{}) {
	reader := bufio.NewReader(input)
	for {
		line, err := reader.ReadBytes('\n')
		var req *request
		if len(line) != 0 {
			req = new(request)
			if json.Unmarshal(line, req) != nil {
				req.Method = ""
			}
		}
		select {
		case requests <- readResult{req, err}:
		case <-done:
			return
		}
		if err != nil {
			return
		}
	}
}

// Serve keeps lifecycle operations in input order on the caller's OS thread.
// Readiness and peer statistics each have a worker in the same network namespace.
// Serve closes input when the session ends. Callers that reuse the process
// must supply a stream whose Close interrupts a pending Read.
func Serve(input io.ReadCloser, output io.Writer, manager *network.Manager) (err error) {
	defer func() { err = errors.Join(err, input.Close()) }()
	ctx, cancelSession := context.WithCancel(context.Background())
	defer cancelSession()
	reads, cancelReads := context.WithCancel(context.Background())
	defer cancelReads()
	defer manager.BeginSession(ctx)()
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
	go func() {
		readRequests(input, inputs, done)
		cancelSession()
		// EOF drains one accepted poll per reader. Give responsive devices time
		// to reply while keeping stalled reads within the shutdown budget.
		select {
		case <-time.After(250 * time.Millisecond):
			cancelReads()
		case <-done:
		}
	}()
	finished := make(chan error, 1)
	go func() {
		finished <- dispatch(inputs, commands, stats, probes, replies, json.NewEncoder(output), manager.Crashes())
		cancelSession() // A failed reply or daemon exit ends the session even with stdin open.
		cancelReads()
		close(done)
	}()
	worker(ctx, commands)
	return <-finished
}
