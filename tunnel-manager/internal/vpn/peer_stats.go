package vpn

import (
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

// Stats returns the public observations from the same configuration read.
func (d *Device) Stats() *DeviceStats { return publicStats(d.Device) }

func publicStats(device *wgtypes.Device) *DeviceStats {
	stats := DeviceStats{ListenPort: device.ListenPort, FirewallMark: device.FirewallMark, TransportPadding: device.S4, Peers: make([]PeerStat, 0, len(device.Peers))}
	for _, p := range device.Peers {
		peer := PeerStat{PublicKey: p.PublicKey, TransferRx: uint64(p.ReceiveBytes), TransferTx: uint64(p.TransmitBytes)}
		if p.Endpoint != nil {
			// A net.IP read back as 16 bytes can still use the IPv4 socket.
			ep := p.Endpoint.AddrPort()
			peer.Endpoint = new(netip.AddrPortFrom(ep.Addr().Unmap(), ep.Port()))
		}
		if !p.LastHandshakeTime.IsZero() {
			peer.LatestHandshakeAt = new(p.LastHandshakeTime.Unix())
		}
		stats.Peers = append(stats.Peers, peer)
	}
	return &stats
}
