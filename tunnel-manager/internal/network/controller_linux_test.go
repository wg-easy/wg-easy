//go:build !simhost

package network

import "testing"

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
