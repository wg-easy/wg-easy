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
	ID              uint64 `json:"id,omitempty"`
	Result          any    `json:"result,omitempty"`
	Status          int    `json:"status,omitempty"`
	Error           string `json:"error,omitempty"`
	RoutingRestart  bool   `json:"routingRestart,omitempty"`
	RestartRejected bool   `json:"restartRejected,omitempty"`
	RestartOutcome  string `json:"restartOutcome,omitempty"`
	SyncRequired    bool   `json:"syncRequired,omitempty"`
	TunnelGone      bool   `json:"tunnelGone,omitempty"`
}

const peerStatsMethod = "tunnel.peerStats"
const readyMethod = "tunnel.ready"

func handle(ctx context.Context, req *request, manager *network.Manager) response {
	result, err := req.execute(ctx, manager)
	if err != nil {
		return errorResponse(req, manager, err)
	}
	return response{ID: req.ID, Result: result}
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
	case "tunnel.prepare":
		return manager.PrepareStart(p.Name, p.Kind, p.Warm, p.ManualRestart, p.ReplyFamilies, p.Startup)
	case "tunnel.start":
		var link *network.Status
		var err error
		if p.Ticket != "" {
			link, err = manager.Activate(p.Name, p.Kind, p.Ticket)
		} else {
			link, err = manager.StartTunnel(p.Name, p.Kind, p.Startup)
		}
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
	case "tunnel.apply":
		err := manager.ApplySettings(p.Name, p.Startup)
		if err == network.ErrPendingDefaultRoutes || err == network.ErrPendingTransport {
			return struct {
				RestartReason string `json:"restartReason"`
			}{err.Error()}, nil
		}
		return true, err
	case "tunnel.maintainRoutes":
		return true, manager.MaintainRoutes(p.Name)
	case "tunnel.reconcileAccess":
		return true, manager.ReconcileAccess(p.Name, p.Startup, p.ExportFields)
	case "tunnel.check":
		return true, manager.Check(p.Name, p.FilterTables, p.ReplyFamilies, p.Startup)
	case "tunnel.saveHeldConfig":
		return true, manager.SaveHeldConfig(p.Name, p.Startup)
	case "tunnel.recover":
		return true, manager.Recover(p.Name, p.ManualRestart)
	default:
		return nil, errors.New("unknown method")
	}
}

func errorResponse(req *request, manager *network.Manager, err error) response {
	_, policyConflict := errors.AsType[policy.AllocationError](err)
	reply := response{
		ID:              req.ID,
		Error:           err.Error(),
		RoutingRestart:  policyConflict || errors.Is(err, network.ErrPendingDefaultRoutes),
		RestartRejected: errors.Is(err, network.ErrRestartRejected),
		SyncRequired:    errors.Is(err, network.ErrRebuildRequired) || errors.Is(err, network.ErrAccessPending),
	}
	if failure, ok := errors.AsType[*network.ReplacementError](err); ok {
		reply.RestartOutcome = failure.Outcome
	}
	_, invalidPeer := errors.AsType[vpn.PeerConfigError](err)
	_, dnsFailure := errors.AsType[*net.DNSError](err)
	switch {
	case errors.Is(err, network.ErrHookHold), errors.Is(err, hooks.ErrUnconfirmedGroup):
		reply.Status = http.StatusServiceUnavailable
		reply.TunnelGone = errors.Is(err, network.ErrHookHold) && manager.HeldTunnelGone(req.Params.Name)
	case errors.Is(err, firewall.ErrMissingTool):
		reply.Status = http.StatusBadRequest
	case policyConflict, errors.Is(err, network.ErrRouteConflict),
		errors.Is(err, network.ErrForeignLink), errors.Is(err, network.ErrLinkExists), errors.Is(err, state.ErrConfigBusy):
		reply.Status = http.StatusConflict
	case invalidPeer, errors.Is(err, network.ErrAutomaticMTU), errors.Is(err, network.ErrRoutedReply),
		errors.Is(err, vpn.ErrPacketDescription), errors.Is(err, vpn.ErrAmneziaSettings):
		reply.Status = http.StatusUnprocessableEntity
	case dnsFailure, reply.RoutingRestart:
		reply.Status = http.StatusInternalServerError
	}
	if !reply.RoutingRestart {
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
