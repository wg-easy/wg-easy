package network

import "fmt"

// Rejection survives each grant refresh. The first PostDown response
// authorizes only the previous network. Its up hooks can change SQLite
// again, so ask for grants once more before reporting the serving state.
func (m *Manager) resumeGrants(name string, p *continuation, response *dataResponse) (any, error) {
	c := m.controller(name)
	original := c.last
	defer func() {
		c.last.Operation, c.last.RestartCause = original.Operation, original.RestartCause
	}()
	if original.RestorePending && response.Grants != nil {
		if err := m.RecoverServing(name, response.Grants.startup()); err != nil {
			p.rejection = fmt.Errorf("%w\n%v", p.rejection, err)
		}
		if c.last.Generation != Restored || c.last.InspectionHold {
			return nil, m.restartRejection(p)
		}
		return m.requestData(p, requestGrants), nil
	}
	err := m.refreshGrants(name, response)
	if original.Generation == Restored && c.last.Generation == Retained {
		// The access observation is relative to the restored link, while
		// this response describes the entire restart.
		c.last.Generation = Restored
	}
	if c.last.Generation == Retained && m.generation(name).runtime.preDownCompleted {
		p.rejection = fmt.Errorf("%w\nPreDown completed. The retained tunnel is unready. Correct the problem and restart the interface.", p.rejection)
	}
	if err != nil {
		// Classify the original error for HTTP, even if a later operation failed.
		return nil, fmt.Errorf("%w\n%v", p.rejection, err)
	}
	return nil, m.restartRejection(p)
}

// The admin notice outlives the RPC. Describe only a verified generation.
// Routing errors already include a diagnostic from the API.
func (m *Manager) restartRejection(p *continuation) error {
	o := m.Outcome(p.name)
	if RestartCauseFor(p.rejection) == Routing || o.InspectionHold {
		return p.rejection
	}
	switch {
	case o.Generation == Restored && o.Ready:
		return fmt.Errorf("%w\nRestored the previous network on UDP port %d.", p.rejection, m.generation(p.name).base.port)
	case o.Generation == Retained && o.Ready:
		return fmt.Errorf("%w\nThe previous network is still serving on UDP port %d.", p.rejection, m.generation(p.name).base.port)
	case o.Generation == Absent:
		return fmt.Errorf("%w\nThe tunnel is down. Correct the problem and restart the interface.", p.rejection)
	default:
		return p.rejection
	}
}
