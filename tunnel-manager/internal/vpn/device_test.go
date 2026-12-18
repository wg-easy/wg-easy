package vpn

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"syscall"
	"testing"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

func TestApplySavedPreservesRestartOnCancellation(t *testing.T) {
	for _, stage := range []string{"device check", "device write", "before peers"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// Clearing Jc needs a fresh legacy daemon. A key change can still apply live.
			d := &Device{
				Device: &wgtypes.Device{
					Type: wgtypes.Userspace, IsAmnezia: true, AmneziaVersion: wgtypes.AWG20,
					ListenPort: 51820, Jc: 4,
				},
				control: Control{PacketSyntax: PacketSyntaxLegacy20},
				configure: func(wgtypes.Config) error {
					cancel()
					if stage == "device write" {
						return ctx.Err()
					}
					return nil
				},
			}
			settings := DeviceSettings{PrivateKey: wgtypes.Key{1}.String(), ListenPort: 51820}
			checks := &LiveDeviceChecks{BeforeDevice: func(_ *Device, restart bool) error {
				if !restart {
					t.Fatal("expected a pending transport reset")
				}
				if stage == "device check" {
					cancel()
					return ctx.Err()
				}
				return nil
			}}
			restart, err := d.applySaved(ctx, settings, []Peer{}, nil, checks)
			if !restart || !errors.Is(err, context.Canceled) {
				t.Fatalf("restart = %t, error = %v, want restart and cancellation", restart, err)
			}
		})
	}
}

type removalClient struct {
	peers map[wgtypes.Key]bool
	busy  wgtypes.Key
}

func (c *removalClient) configure(cfg wgtypes.Config) error {
	for _, peer := range cfg.Peers {
		if !peer.Remove {
			return fmt.Errorf("unexpected update to %s", peer.PublicKey)
		}
		if peer.PublicKey == c.busy {
			return syscall.EBUSY
		}
		delete(c.peers, peer.PublicKey)
	}
	return nil
}

func TestRejectedRemovalStillRevokesOtherPeers(t *testing.T) {
	first, busy, last, keep := wgtypes.Key{1}, wgtypes.Key{2}, wgtypes.Key{3}, wgtypes.Key{4}
	client := &removalClient{peers: map[wgtypes.Key]bool{first: true, busy: true, last: true, keep: true}, busy: busy}
	d := &Device{configure: client.configure, Device: &wgtypes.Device{Peers: []wgtypes.Peer{
		{PublicKey: first}, {PublicKey: busy}, {PublicKey: last}, {PublicKey: keep},
	}}}

	_, err := d.preparePeers([]Peer{{PublicKey: keep.String(), AllowedIPs: []netip.Prefix{}}}, fullPeerConfig, nil)
	if !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("revocation error = %v, want EBUSY", err)
	}
	if want := map[wgtypes.Key]bool{busy: true, keep: true}; !maps.Equal(client.peers, want) {
		t.Errorf("remaining peers = %v, want %v", client.peers, want)
	}
}

type markClient struct {
	marks []int
	err   error
}

func (c *markClient) configure(cfg wgtypes.Config) error {
	c.marks = append(c.marks, *cfg.FirewallMark)
	return c.err
}

func TestSetMarkOnReusedDevice(t *testing.T) {
	client := &markClient{}
	d := &Device{Device: &wgtypes.Device{}, configure: client.configure}
	if err := d.SetMark(100); err != nil {
		t.Fatal(err)
	}
	client.err = syscall.EBUSY
	if err := d.SetMark(0); !errors.Is(err, syscall.EBUSY) || d.FirewallMark != 100 {
		t.Fatalf("failed mark write: %d, %v", d.FirewallMark, err)
	}
	client.err = nil
	for range 2 {
		if err := d.SetMark(0); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(client.marks, []int{100, 0, 0, 0}) || d.FirewallMark != 0 {
		t.Fatalf("mark writes: %v; final mark %d", client.marks, d.FirewallMark)
	}
}
