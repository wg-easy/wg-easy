package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func TestWarmRestartOutcomeInFailureReply(t *testing.T) {
	m := network.NewManager(t.TempDir())
	req := decodeRequest([]byte(`{"id":8,"method":"tunnel.reconcile","params":{"name":"..","intent":"restart"}}`))
	reply, err := json.Marshal(handle(t.Context(), req, m))
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Error   string
		Outcome struct {
			Intent, Operation, Generation, Next string
			RestartRequired                     bool
		}
	}
	if err := json.Unmarshal(reply, &result); err != nil || result.Error == "" || result.Outcome.Operation != "reconcile" || result.Outcome.Intent != "restart" ||
		result.Outcome.Generation != "unknown" || result.Outcome.Next != "recover" || !result.Outcome.RestartRequired {
		t.Fatalf("failed preparation lost its diagnostic or outcome: %s (%v)", reply, err)
	}
}

func TestFailureDiagnosticsDoNotPublishLifecycleFlags(t *testing.T) {
	m := network.NewManager(t.TempDir())
	err := errors.Join(policy.ErrMark, network.ErrRestartRejected, network.ErrAccessPending)
	reply, marshalErr := json.Marshal(errorResponse(&request{ID: 8}, m, err))
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	var fields map[string]any
	if err := json.Unmarshal(reply, &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"routingRestart", "restartRejected", "restartOutcome", "syncRequired", "tunnelGone"} {
		if _, ok := fields[field]; ok {
			t.Errorf("unexpected second lifecycle decision %s in %s", field, reply)
		}
	}
}

func TestErrorResponse(t *testing.T) {
	manager := network.NewManager(t.TempDir())
	req := &request{ID: 7}
	for _, tc := range []struct {
		name    string
		err     error
		status  int
		routing bool
	}{
		{"unclassified", errors.New("device unavailable"), 0, false},
		{"missing firewall binary", fmt.Errorf("ip6tables-restore: %w", firewall.ErrMissingTool), 400, false},
		{"wrapped peer error", fmt.Errorf("configure: %w", vpn.PeerConfigError("invalid key")), 422, false},
		{"DNS failure", &net.DNSError{Err: "lookup failed"}, 500, false},
		{"held hook", network.ErrHookHold, 503, false},
		{"unavailable mark", policy.ErrMark, 409, true},
		{"pending restart", network.ErrPendingDefaultRoutes, 500, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := errorResponse(req, manager, tc.err)
			diagnostic := strings.Contains(reply.Error, "Could not verify whether the tunnel is running.")
			if reply.ID != req.ID || reply.Result != nil || reply.Status != tc.status || diagnostic != tc.routing {
				t.Fatalf("unexpected response: %+v", reply)
			}
		})
	}
}

func TestPendingRestartKeepsRouteConflict(t *testing.T) {
	manager := network.NewManager(t.TempDir())
	err := errors.Join(network.ErrPendingDefaultRoutes, fmt.Errorf("%w. Maintenance will retry.", network.ErrRouteConflict))
	// An empty interface name makes the status lookup fail on every OS.
	reply := errorResponse(&request{ID: 7}, manager, err)
	want := response{ID: 7, Error: err.Error() + " Could not verify whether the tunnel is running.", Status: 409}
	if reply != want {
		t.Errorf("response = %+v, want %+v", reply, want)
	}
}

func TestHookHoldTakesPrecedenceInDiagnostics(t *testing.T) {
	manager := network.NewManager(t.TempDir())
	for _, tc := range []struct {
		err    error
		status int
	}{
		{network.ErrRebuildRequired, 0},
		{network.ErrAccessPending, 0},
		{errors.Join(firewall.ErrMissingTool, network.ErrHookHold, network.ErrRebuildRequired), 503},
	} {
		reply := errorResponse(&request{ID: 7}, manager, tc.err)
		if reply.Status != tc.status || reply.Error != tc.err.Error() {
			t.Errorf("sync error = %+v, want status %d and %v", reply, tc.status, tc.err)
		}
	}
}
