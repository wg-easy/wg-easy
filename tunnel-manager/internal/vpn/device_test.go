package vpn

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"syscall"
	"testing"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

type removalClient struct {
	peers map[wgtypes.Key]bool
	busy  wgtypes.Key
}

func (c *removalClient) ConfigureDevice(_ string, cfg wgtypes.Config) error {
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

func (*removalClient) Close() error { return nil }

func TestRejectedRemovalStillRevokesOtherPeers(t *testing.T) {
	first, busy, last, keep := wgtypes.Key{1}, wgtypes.Key{2}, wgtypes.Key{3}, wgtypes.Key{4}
	client := &removalClient{peers: map[wgtypes.Key]bool{first: true, busy: true, last: true, keep: true}, busy: busy}
	d := &Device{client: client, Device: &wgtypes.Device{Peers: []wgtypes.Peer{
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

func (c *markClient) ConfigureDevice(_ string, cfg wgtypes.Config) error {
	c.marks = append(c.marks, *cfg.FirewallMark)
	return c.err
}
func (*markClient) Close() error { return nil }

func TestSetMarkOnReusedDevice(t *testing.T) {
	client := &markClient{}
	d := &Device{Device: &wgtypes.Device{}, client: client}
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
	if !slices.Equal(client.marks, []int{100, 0, 0}) || d.FirewallMark != 0 {
		t.Fatalf("mark writes: %v; final mark %d", client.marks, d.FirewallMark)
	}
}
