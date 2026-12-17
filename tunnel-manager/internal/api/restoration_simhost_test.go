//go:build simhost

package api_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func waitForPostDown(t *testing.T) (*simhost.Link, func() reply) {
	t.Helper()
	m := simulatedManager(t)
	call, _ := session(t, m)
	base := message{"name": "wg0", "kind": "wireguard",
		"device":       message{"privateKey": "Hx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8=", "listenPort": 51820},
		"network":      message{"ipv4Cidr": "10.8.0.0/24", "ipv6Cidr": "fd08::/64"},
		"routingTable": "off", "firewall": message{"enabled": false},
		"clients": []message{},
		"hooks":   message{"postDown": `echo 51901 > "$WG_TEST_HOST/occupied"`},
	}
	startServing(t, call, base)
	link, err := simhost.Read()
	if err != nil || link == nil {
		t.Fatalf("original tunnel missing: %v", err)
	}
	delete(base, "hooks")
	delete(base, "name")
	base["device"].(message)["listenPort"] = 51901
	base["fingerprint"] = strings.Repeat("a", 64)
	r := call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": begin(t, call, "restart", "replacement"), "replacement": base}})
	delete(base, "fingerprint")
	var data struct{ Kind, Token string }
	if err := json.Unmarshal(r.Result, &data); err != nil || data.Kind != "grants" || data.Token == "" || r.Outcome.Generation != network.Absent {
		t.Fatalf("expected a grant request after deletion: %+v", r)
	}
	return link, func() reply {
		return call("tunnel.reconcile", message{"name": "wg0", "intent": "restart", "resume": message{"token": data.Token, "grants": base}})
	}
}

func TestRestorationRechecksDepartedGeneration(t *testing.T) {
	link, resume := waitForPostDown(t)
	// The requested name remains free. Its old index and marker are visible
	// under a new name by the time the application answers the grant request.
	link.Device.Name = "renamed"
	if err := link.Write(); err != nil {
		t.Fatal(err)
	}
	r := resume()
	if !strings.Contains(r.Error, "listen port") || r.Outcome.Generation != network.Unknown || r.Outcome.Ready || r.Outcome.AccessConfirmed || !r.Outcome.RestorePending || r.Outcome.Next != network.Rebuild {
		t.Fatalf("unverified departure authorized restoration: %+v", r)
	}
	current, err := simhost.Read()
	if err != nil || current == nil || current.Device.Name != "renamed" || current.Group != link.Group || current.Index != link.Index {
		t.Fatalf("changed a renamed interface: %v", err)
	}
}

func TestRestorationChecksThePreviousPortBeforeCreatingALink(t *testing.T) {
	_, resume := waitForPostDown(t)
	// The competing listener moves while waiting for current permissions.
	if err := os.WriteFile(filepath.Join(simhost.Dir, "occupied"), []byte("51820"), 0600); err != nil {
		t.Fatal(err)
	}
	r := resume()
	if !strings.Contains(r.Error, "listen port") || r.Outcome.Generation != network.Absent || r.Outcome.Ready || !r.Outcome.RestorePending || r.Outcome.Next != network.Rebuild {
		t.Fatalf("restored onto a busy port: %+v", r)
	}
	groups, err := os.ReadFile(filepath.Join(simhost.Dir, "groups"))
	if err != nil || len(groups) != 1 {
		t.Fatalf("created a second generation despite an occupied port: %q (%v)", groups, err)
	}
}
