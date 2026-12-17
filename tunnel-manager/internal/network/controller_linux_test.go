//go:build !simhost

package network

import (
	"strings"
	"testing"
)

// Start a verified, published generation before interrupting the next command.
func StartPublishedForTest(t *testing.T, m *Manager, name, kind string, s Startup) {
	t.Helper()
	send := func(r *dataResponse) any {
		t.Helper()
		result, err := m.Reconcile(ReconcileRequest{Name: name, Intent: boot, Resume: r})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	id := strings.Repeat("a", 64)
	request := send(nil).(dataRequest)
	link := send(&dataResponse{Token: request.Token, Cold: &coldProposal{savedSettings: savedSettings{desiredConfig: s.desired(), Kind: kind}, Fingerprint: id}}).(verifiedLink)
	send(&dataResponse{Token: link.Request.Token, Operation: start, Snapshot: id})
	if !m.Outcome(name).Ready {
		t.Fatal("unready generation")
	}
}

// Complete the boot intent so subsequent requests see the original hook hold.
func BootHeldForTest(t *testing.T, m *Manager, name, kind string, s Startup) error {
	t.Helper()
	r := ReconcileRequest{Name: name, Intent: boot}
	result, err := m.Reconcile(r)
	request, ok := result.(dataRequest)
	if err != nil || !ok || request.Kind != requestHeld {
		t.Fatalf("expected a held export request: %v (%v)", result, err)
	}
	r.Resume = &dataResponse{Token: request.Token, Serving: &savedSettings{desiredConfig: s.desired(), Kind: kind}}
	_, err = m.Reconcile(r)
	return err
}
