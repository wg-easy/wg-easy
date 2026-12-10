package vpn

import (
	"context"
	"net/netip"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

// PeerStat contains one observation of a peer. Handshakes are Unix seconds.
type PeerStat struct {
	PublicKey         wgtypes.Key
	Endpoint          *netip.AddrPort
	LatestHandshakeAt *int64
	TransferRx        uint64
	TransferTx        uint64
}

// DeviceStats includes the socket selectors and transport padding used for MTU detection.
type DeviceStats struct {
	ListenPort       int
	FirewallMark     int
	TransportPadding int
	Peers            []PeerStat
}

// Endpoints returns the known UDP endpoints, including addresses learned by roaming.
func (d *DeviceStats) Endpoints() []netip.AddrPort {
	endpoints := make([]netip.AddrPort, 0, len(d.Peers))
	for _, peer := range d.Peers {
		if peer.Endpoint != nil {
			endpoints = append(endpoints, *peer.Endpoint)
		}
	}
	return endpoints
}

func (c Control) Stats(ctx context.Context, name string) (*DeviceStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.Userspace {
		return c.kernelStats(name)
	}
	dump, err := c.socket().readDevice(ctx, c, false)
	if err != nil {
		return nil, err
	}
	return publicStats(&dump.device), nil
}

func publicStats(device *wgtypes.Device) *DeviceStats {
	stats := DeviceStats{ListenPort: device.ListenPort, FirewallMark: device.FirewallMark, TransportPadding: device.S4, Peers: make([]PeerStat, 0, len(device.Peers))}
	for _, p := range device.Peers {
		peer := PeerStat{PublicKey: p.PublicKey, TransferRx: uint64(p.ReceiveBytes), TransferTx: uint64(p.TransmitBytes)}
		if p.Endpoint != nil {
			peer.Endpoint = new(p.Endpoint.AddrPort())
		}
		if !p.LastHandshakeTime.IsZero() {
			peer.LatestHandshakeAt = new(p.LastHandshakeTime.Unix())
		}
		stats.Peers = append(stats.Peers, peer)
	}
	return &stats
}
