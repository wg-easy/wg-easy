package network

// Report is present only on the terminal response, including a rejected
// intent. Scope describes the work that succeeded or failed, even when the
// last host operation was a grant refresh. State says which application
// snapshot (if any) can supply the serving generation's hook templates.
type Report struct {
	Scope         string          `json:"scope"`
	State         string          `json:"state"`
	Network       *servingNetwork `json:"network,omitempty"`
	RestartReason string          `json:"restartReason,omitempty"`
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
	case inspectJournal, cold, replace, verifyHeld, exportHeld:
		r.Scope = "startup"
	case update, restore:
		r.Scope = "live"
	case withdraw, restrict:
		r.Scope = "access"
	case routes:
		r.Scope = "routes"
	case skipIntent:
		r.Scope = "idle"
	}
}

func (m *Manager) complete(p *continuation, e event) (any, error) {
	err := m.result(p, e)
	c, g := m.controller(p.Name), m.generation(p.Name)
	r := p.report
	// A revoke can finish by proving absence. It cannot resolve the
	// validation error that prevented a previous cold start.
	if e.step == recoverJournal && err == nil {
		r.Scope = "access"
	}
	// A joined failure also needs an error response and another live attempt.
	if (r.Scope == "live" || e.step == withdraw) && OnlyPendingRestart(err) {
		r.RestartReason, err = err.Error(), nil
	}
	switch {
	case c.last.InspectionHold:
		r.State = "held"
	case !c.serving && g.runtime.unpublished != nil:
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
		if n := g.base.network; n != nil {
			r.Network = &servingNetwork{Port: g.base.port, Device: n.Uplink, IPv4CIDR: n.IPv4CIDR, IPv6CIDR: n.IPv6CIDR}
		}
	}
	c.last.Terminal = &r
	c.last.Ready = c.serving && !c.last.InspectionHold && c.last.Ready
	if device := g.link.device; device != nil {
		device.published.Store(c.last.Ready)
	}
	if err != nil {
		return nil, err
	}
	return true, nil
}
