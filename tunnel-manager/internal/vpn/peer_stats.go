package vpn

import (
	"net"
	"net/netip"
	"slices"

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

func (c Control) Stats(name string) (*DeviceStats, error) {
	if !c.Userspace {
		return c.kernelStats(name)
	}
	device, err := c.socket().readDevice(c, false)
	if err != nil {
		return nil, err
	}
	return publicStats(device), nil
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

// wgctrl drops kernel scope IDs. Consult the scope-aware dump once when a
// saved endpoint will be compared with a live IPv6 endpoint.
func (d *Device) restoreEndpointZones(name string, desired *desiredPeerSet) error {
	if d.control.Userspace || !slices.ContainsFunc(desired.ordered, func(p desiredPeer) bool {
		return p.endpoint != nil && p.live != nil && p.live.Endpoint != nil && len(p.live.Endpoint.IP) == net.IPv6len
	}) {
		return nil
	}
	stats, err := d.control.kernelStats(name)
	if err != nil {
		return err
	}
	for _, stat := range stats.Peers {
		want := desired.byKey[stat.PublicKey]
		if want == nil || want.live == nil {
			continue
		}
		peer := want.live
		peer.Endpoint = nil
		if stat.Endpoint != nil {
			peer.Endpoint = net.UDPAddrFromAddrPort(*stat.Endpoint)
		}
	}
	return nil
}
