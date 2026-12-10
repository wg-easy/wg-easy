package vpn

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

// These names identify both the kernel link types and the userspace protocols.
const (
	WireGuard = "wireguard"
	AmneziaWG = "amneziawg"
)

// ValidKind reports whether the manager supports this tunnel kind.
func ValidKind(kind string) bool {
	return kind == WireGuard || kind == AmneziaWG
}

var errDeviceChanged = errors.New("WireGuard device ownership changed")

type Control struct {
	Name         string
	Index        int
	Group        uint32
	Kind         string
	Userspace    bool
	SocketInode  os.FileInfo
	PacketSyntax UserspacePacketSyntax
	HeaderRanges bool
}

type Device struct {
	*wgtypes.Device
	userspaceHeaders [4]bool
	client           io.Closer
	configure        func(wgtypes.Config) error
	control          Control
}

func OpenDevice(ctx context.Context, manager Controller, name string) (*Device, error) {
	control, err := manager.WireGuardControl(name)
	if err != nil {
		return nil, err
	}
	return control.Open(ctx, name)
}

// Open reads the device through its kernel interface or userspace socket.
func (c Control) Open(ctx context.Context, name string) (*Device, error) {
	if c.Userspace {
		dump, err := c.socket().readDevice(ctx, c, true)
		if err != nil {
			return nil, err
		}
		return &Device{Device: &dump.device, userspaceHeaders: dump.headers, control: c, configure: func(cfg wgtypes.Config) error {
			return c.socket().request(ctx, userspaceConfig(cfg), nil)
		}}, nil
	}
	return c.openKernel(name)
}

func (d *Device) Close() error {
	if d.client == nil {
		return nil
	}
	return d.client.Close()
}

// Release closes the control handle after a completed request. A local close
// error cannot invalidate a peer snapshot or undo an acknowledged write.
func (d *Device) Release() {
	releaseControl(d, d.control.Name)
}

func releaseControl(c io.Closer, name string) {
	if err := c.Close(); err != nil {
		slog.Warn("close WireGuard control", "name", name, "error", err)
	}
}

// Match retained peers to the device snapshot and collect the keys to revoke.
func (d *Device) matchLivePeers(peers []Peer, desired *desiredPeerSet) []wgtypes.PeerConfig {
	if peers == nil || len(d.Peers) == 0 {
		return nil
	}
	var enabled map[wgtypes.Key]*desiredPeer
	if desired != nil {
		enabled = desired.byKey
	} else {
		// Validation may have stopped before a retained key. Its presence
		// still prevents revocation, even without usable settings.
		enabled = make(map[wgtypes.Key]*desiredPeer, len(peers))
		for _, p := range peers {
			if key, err := wgtypes.ParseKey(p.PublicKey); err == nil {
				enabled[key] = nil
			}
		}
	}
	var removals []wgtypes.PeerConfig
	for i := range d.Peers {
		live := &d.Peers[i]
		if want, keep := enabled[live.PublicKey]; !keep {
			removals = append(removals, wgtypes.PeerConfig{PublicKey: live.PublicKey, Remove: true})
		} else if want != nil {
			want.live = live
		}
	}
	return removals
}

func (d *Device) SetMark(mark uint32) error {
	if uint32(d.FirewallMark) == mark {
		return nil
	}
	if err := d.configure(wgtypes.Config{FirewallMark: new(int(mark))}); err != nil {
		return err
	}
	d.FirewallMark = int(mark)
	return nil
}
