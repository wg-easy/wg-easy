//go:build simhost

package api_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func TestControllerIntents(t *testing.T) {
	m := simulatedManager(t)
	call, _ := session(t, m)
	send := func(intent string, resume message) reply {
		params := message{"name": "wg0", "intent": intent}
		if resume != nil {
			params["resume"] = resume
		}
		return call("tunnel.reconcile", params)
	}
	boot := requestToken(t, send("boot", nil), "cold")
	settings := message{"kind": "wireguard",
		"device":       message{"privateKey": "Hx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8fHx8=", "listenPort": 51820},
		"network":      message{"ipv4Cidr": "10.8.0.0/24", "ipv6Cidr": "fd08::/64"},
		"routingTable": "off", "firewall": message{"enabled": false}, "clients": []message{},
	}
	id := strings.Repeat("a", 64)
	settings["fingerprint"] = id
	for _, r := range []reply{
		send("save", message{"token": boot, "cold": settings}),
		send("boot", message{"token": boot, "replacement": settings}),
		send("boot", message{"token": boot, "cold": settings, "failure": "conflicting answer"}),
		send("maintain", nil),
	} {
		if r.Error == "" {
			t.Fatalf("accepted unrelated request: %+v", r)
		}
	}
	// Only a distinct expected post-commit snapshot identifies an allocation.
	for _, bad := range []struct{ field, value string }{
		{"addressPlan", id},
		{"publishedFingerprint", strings.ToUpper(id)},
		{"publishedFingerprint", id},
	} {
		settings[bad.field] = bad.value
		if r := send("boot", message{"token": boot, "cold": settings}); r.Error == "" {
			t.Fatalf("accepted ambiguous proposal %v", bad)
		}
		delete(settings, bad.field)
	}
	r := send("boot", message{"token": boot, "cold": settings})
	var verified struct{ Request struct{ Kind, Token string } }
	if json.Unmarshal(r.Result, &verified) != nil || verified.Request.Kind != "confirm" || r.Outcome.Operation != "start" {
		t.Fatalf("direct cold start: %s (%s)", r.Result, r.Error)
	}
	r = send("boot", message{"token": verified.Request.Token, "operation": "start", "snapshot": id})
	if !r.Outcome.Ready || r.Error != "" {
		t.Fatalf("boot: %+v", r)
	}
	serving := requestToken(t, send("save", nil), "serving")
	delete(settings, "fingerprint")
	settings["device"].(message)["listenPort"] = 51901
	r = send("save", message{"token": serving, "serving": settings})
	if !r.Outcome.RestartRequired || !r.Outcome.Ready || r.Error != "" {
		t.Fatalf("save: %+v", r)
	}
	r = send("maintain", nil)
	if r.Outcome.Operation != "routes" || !r.Outcome.RestartRequired || r.Error != "" {
		t.Fatalf("maintenance: %+v", r)
	}
	if link, err := simhost.Read(); err != nil || link == nil || link.Device.ListenPort != 51820 {
		t.Fatalf("maintenance activated the staged listener: %v", err)
	}
}
