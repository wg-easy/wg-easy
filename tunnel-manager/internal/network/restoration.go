package network

import "fmt"

// Rejection survives each grant refresh. The first PostDown response
// authorizes only the previous network. Its up hooks can change SQLite
// again, so ask for grants once more before reporting the serving state.
func (m *Manager) reconcileRejected(p *continuation, response *dataResponse) error {
	var err error
	if p.step == restoreRejected && response.Grants != nil {
		err = m.RecoverServing(p.name, response.Grants.startup())
	} else {
		err = m.refreshGrants(p.name, response)
		if m.Outcome(p.name).Generation == Retained && m.generation(p.name).runtime.preDownCompleted {
			p.rejection = fmt.Errorf("%w\nPreDown completed. The retained tunnel is unready. Correct the problem and restart the interface.", p.rejection)
		}
	}
	if err != nil {
		// Classify the original error for HTTP, even if a later operation failed.
		return fmt.Errorf("%w\n%v", p.rejection, err)
	}
	return nil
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
