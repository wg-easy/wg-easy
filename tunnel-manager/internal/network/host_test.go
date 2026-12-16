//go:build !simhost

package network

import (
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func TestListenPortHandoff(t *testing.T) {
	holder, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	port := holder.LocalAddr().(*net.UDPAddr).Port
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		phase   transitionPhase
		changed bool
		preUp   string
		probe   bool
	}{
		{"cold without handoff", coldStart, true, "{{mtu}}", true},
		{"cold handoff", coldStart, true, "repair", false},
		{"original listener", beforeDown, false, "", false},
		{"changed before PreDown", beforeDown, true, "repair", true},
		{"original after PreDown", afterPreDown, false, "", false},
		{"changed after PreDown", afterPreDown, true, "repair", true},
		{"released original", afterPostDown, false, "", true},
		{"reclaim original", afterPostDown, false, "repair", false},
		{"changed after PostDown", afterPostDown, true, "repair", true},
	} {
		for _, consumer := range []string{"configure", "raise"} {
			t.Run(tc.name+"/"+consumer, func(t *testing.T) {
				a := phaseAdmission(tc.phase, hooks.Commands{PreUp: tc.preUp})
				a.next.Device = &vpn.DeviceSettings{ListenPort: uint16(port)}
				a.next.driver = &restartDriver{kind: vpn.WireGuard}
				if consumer == "configure" {
					a.next.driver.executable = executable
				}
				if !tc.changed {
					a.previousPort = port
				}
				// Keep the bind probes and hook order, isolating the UDP
				// listener from unrelated host requirements.
				steps := lifecycleSteps()
				for _, step := range steps {
					for i, req := range step.requires {
						if req.backend == anyDriver {
							step.requires[i] = prerequisite{}
						}
					}
				}
				err := a.checkSteps(steps)
				if tc.probe {
					failure, blocked := errors.AsType[prerequisiteFailure](err)
					wantShared := tc.phase == afterPostDown && !tc.changed
					if !errors.Is(err, syscall.EADDRINUSE) || !strings.HasPrefix(err.Error(), consumer+":") ||
						!blocked || failure.shared != wantShared {
						t.Fatalf("expected occupied port at %s, got %v", consumer, err)
					}
				} else if err != nil {
					t.Fatalf("unexpected port probe: %v", err)
				}
			})
		}
	}
}
