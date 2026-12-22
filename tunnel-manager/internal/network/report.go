package network

import (
	"errors"
	"fmt"
)

type Rejection string

const (
	rejectServing   Rejection = "serving"
	rejectNetwork   Rejection = "network"
	rejectRouting   Rejection = Rejection(Routing)
	rejectTransport Rejection = Rejection(Transport)
)

// Report is present only on the terminal response, including a rejected
// intent. Scope describes the work that succeeded or failed, even when the
// last host operation was a grant refresh. State says which application
// snapshot (if any) can supply the serving generation's hook templates.
type Report struct {
	staged        bool
	Rejection     Rejection       `json:"rejection,omitempty"`
	Scope         string          `json:"scope"`
	State         string          `json:"state"`
	Network       *servingNetwork `json:"network,omitempty"`
	RestartReason string          `json:"restartReason,omitempty"`
	Pending       []RestartCause  `json:"pending,omitempty"`
	PendingRoutes string          `json:"pendingRoutes,omitempty"`
}

type servingNetwork struct {
	Port     uint16 `json:"port"`
	Device   string `json:"device"`
	IPv4CIDR string `json:"ipv4Cidr"`
	IPv6CIDR string `json:"ipv6Cidr"`
}

// Only primary commands change scope. Checking a snapshot or refreshing
// grants after down hooks cannot turn a restart into a successful live save.
func (r *Report) follow(next work) {
	switch next {
	case exportHeld:
		// Exporting while already held is the primary command only on a save.
		// A withdrawal checking the held device keeps its own scope.
		if r.Scope == "" {
			r.Scope = "startup"
		}
	case inspectJournal, recoverJournal, cold, replace:
		r.Scope = "startup"
	case update, restore:
		r.Scope = "live"
	case withdraw, restrict, verifyHeld:
		r.Scope = "access"
	case routes:
		r.Scope = "routes"
	case skipIntent:
		r.Scope = "idle"
	}
}

// complete derives the public state from the decision and the latest host
// evidence. It does not read the host or publish a device.
func (c *controller) complete(e event) {
	r := c.report
	err := c.failure
	rejected := e.step == replace && !e.readFailed
	refreshed := (e.step == restoreRejected || e.step == refreshRejected) && e.err == nil
	if err != nil && (rejected || refreshed) {
		err = c.last.restartRejection(err, e.network)
	}
	// A revoke can finish by proving absence. It cannot resolve the
	// validation error that prevented a previous cold start.
	if e.step == recoverJournal && err == nil {
		r.Scope = "access"
	}
	if (r.Scope == "live" || e.step == withdraw) && OnlyPendingRestart(err) {
		err = nil
	}
	switch {
	case c.last.InspectionHold:
		r.State = "held"
	case !c.serving && e.unpublished:
		r.State = "unpublished"
	case !c.serving && c.repair:
		r.State = "repair"
	case !c.serving:
		r.State = "starting"
	default:
		if r.State != "published" {
			r.State = "previous"
			if r.Scope == "live" && err == nil {
				r.State = "updated"
			}
		}
		// During interrupted cleanup the last published network can outlive
		// the link. Never substitute staged fields for a missing baseline.
		r.Network = e.network
	}
	o := &c.last
	if err != nil && r.Scope == "startup" {
		// A pending proposal need not be the prerequisite that failed.
		blocker, _ := errors.AsType[prerequisiteFailure](err)
		// A rejected settings read has no host prerequisite. Pool conflicts
		// can also be detected before a resource is acquired.
		if blocker.rejection == "" && (e.step == fallbackGrants || errors.Is(err, ErrRouteConflict)) {
			blocker.rejection = rejectNetwork
		}
		switch {
		case o.InspectionHold || e.preDownCompleted:
			r.Rejection = rejectServing
		case o.RestartCause == Routing || blocker.rejection == rejectRouting && c.defaultsPending:
			r.Rejection = rejectRouting
		case o.RestartCause == Transport:
			r.Rejection = rejectTransport
		case c.serving && r.staged && blocker.rejection == rejectNetwork:
			r.Rejection = rejectNetwork
		default:
			r.Rejection = rejectServing
			if c.serving && o.Generation.survived() {
				c.restartFailed = true
			}
		}
	}
	// A route comparison and a transport compatibility check can succeed
	// independently of the rest of a live save. Ordinary withdrawals and
	// rebuilds cannot settle an unchecked transport reset.
	var pending error
	if c.defaultsPending {
		r.Pending = append(r.Pending, Routing)
		pending = ErrPendingDefaultRoutes
	}
	if c.transportPending {
		r.Pending = append(r.Pending, Transport)
		pending = withTransportReset(pending)
	}
	if pending != nil {
		r.RestartReason = pending.Error()
		if err == nil && (r.Scope == "live" || r.Scope == "access") {
			o.RestartCause = RestartCauseFor(pending)
		}
	}
	// A failed route poll only affects readiness until the next observation.
	if pending != nil || c.restartFailed || e.preDownCompleted || !o.Ready && o.Next != Sync && o.Next != Maintain {
		o.RestartRequired, o.StagedOnly = true, false
	}
	c.failure = err
	if c.last.Generation == Started && err != nil {
		c.last.AccessProof = nil
	}
	c.last.Terminal = &r
	c.last.Ready = c.serving && !c.last.InspectionHold && c.last.Ready
}

// The admin notice outlives the RPC. Describe only a verified generation.
// Routing errors already include a diagnostic from the API.
func (o Outcome) restartRejection(err error, n *servingNetwork) error {
	if RestartCauseFor(err) == Routing || o.InspectionHold {
		return err
	}
	switch {
	case o.Generation == Restored && o.Ready && n != nil:
		return fmt.Errorf("%w\nRestored the previous network on UDP port %d.", err, n.Port)
	case o.Generation == Retained && o.Ready && n != nil:
		return fmt.Errorf("%w\nThe previous network is still serving on UDP port %d.", err, n.Port)
	case o.Generation == Absent:
		return fmt.Errorf("%w\nThe tunnel is down. Correct the problem and restart the interface.", err)
	default:
		return err
	}
}
