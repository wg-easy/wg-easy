package api

import (
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/policy"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func TestErrorResponse(t *testing.T) {
	manager := network.NewManager(t.TempDir())
	req := &request{ID: 7}
	for _, tc := range []struct {
		name    string
		err     error
		status  int
		restart bool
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
			if reply.ID != req.ID || reply.Result != nil || reply.Status != tc.status || reply.RoutingRestart != tc.restart {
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
	want := response{ID: 7, Error: err.Error() + " Could not verify whether the tunnel is running.", Status: 409, RoutingRestart: true}
	if reply != want {
		t.Errorf("response = %+v, want %+v", reply, want)
	}
}

func TestSyncRequiredPreservesHookHold(t *testing.T) {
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
		if !reply.SyncRequired || reply.Status != tc.status {
			t.Errorf("sync error = %+v, want status %d and sync flag", reply, tc.status)
		}
	}
}
