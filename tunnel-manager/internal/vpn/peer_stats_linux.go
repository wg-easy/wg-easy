package vpn

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/mdlayher/genetlink"
	"github.com/mdlayher/netlink"
	rtnetlink "github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// AmneziaWG generic netlink attribute WGDEVICE_A_S4.
const awgDeviceS4 = 20

// wgctrl drops the scope ID from kernel IPv6 endpoints. Read the public peer
// fields from one device dump so even a roaming endpoint is one observation.
func (c Control) kernelStats(name string) (*DeviceStats, error) {
	family, err := rtnetlink.GenlFamilyGet(c.Kind)
	if err != nil {
		return nil, err
	}
	req := nl.NewNetlinkRequest(int(family.ID), unix.NLM_F_DUMP)
	req.AddRawData([]byte{unix.WG_CMD_GET_DEVICE, uint8(family.Version), 0, 0})
	req.AddRawData(nl.NewRtAttr(unix.WGDEVICE_A_IFINDEX, nl.Uint32Attr(uint32(c.Index))).Serialize())
	// Execute inspects NLM_F_DUMP_INTR even on the terminal NLMSG_DONE.
	messages, err := completePeerDump(func() ([][]byte, error) {
		return req.Execute(unix.NETLINK_GENERIC, family.ID)
	})
	if err != nil {
		return nil, err
	}
	stats := DeviceStats{Peers: []PeerStat{}}
	deviceName := ""
	var index uint32
	for _, raw := range messages {
		var msg genetlink.Message
		if err := msg.UnmarshalBinary(raw); err != nil {
			return nil, err
		}
		device, err := netlink.NewAttributeDecoder(msg.Data)
		if err != nil {
			return nil, err
		}
		for device.Next() {
			switch device.Type() {
			case unix.WGDEVICE_A_IFINDEX:
				index = device.Uint32()
			case unix.WGDEVICE_A_IFNAME:
				deviceName = device.String()
			case unix.WGDEVICE_A_LISTEN_PORT:
				stats.ListenPort = int(device.Uint16())
			case unix.WGDEVICE_A_FWMARK:
				stats.FirewallMark = int(device.Uint32())
			case awgDeviceS4:
				if c.Kind == AmneziaWG {
					stats.TransportPadding = int(device.Uint16())
				}
			case unix.WGDEVICE_A_PEERS:
				device.Nested(stats.decodePeers)
			}
		}
		if err := device.Err(); err != nil {
			return nil, err
		}
	}
	if deviceName != name || index != uint32(c.Index) {
		return nil, errors.New("WireGuard device ownership changed")
	}
	return &stats, nil
}

// An interrupted snapshot may include valid-looking peers. Discard them all
// before retrying so fragments from different configurations cannot be mixed.
func completePeerDump(read func() ([][]byte, error)) ([][]byte, error) {
	for attempt := 1; ; attempt++ {
		messages, err := read()
		if err == nil {
			return messages, nil
		}
		if !errors.Is(err, unix.EINTR) || attempt == 3 {
			return nil, fmt.Errorf("dump WireGuard peers: %w", err)
		}
	}
}

func (stats *DeviceStats) decodePeers(peers *netlink.AttributeDecoder) error {
	for peers.Next() {
		peers.Nested(func(fields *netlink.AttributeDecoder) error {
			peer, err := decodePeerStat(fields)
			if err != nil {
				return err
			}
			// Multipart replies can repeat the previous peer with only more AllowedIPs.
			if len(stats.Peers) == 0 || stats.Peers[len(stats.Peers)-1].PublicKey != peer.PublicKey {
				stats.Peers = append(stats.Peers, peer)
			}
			return nil
		})
	}
	return peers.Err()
}

func decodePeerStat(fields *netlink.AttributeDecoder) (PeerStat, error) {
	var p PeerStat
	for fields.Next() {
		switch fields.Type() {
		case unix.WGPEER_A_PUBLIC_KEY:
			b := fields.Bytes()
			if len(b) != len(wgtypes.Key{}) {
				return p, errors.New("invalid peer public key")
			}
			p.PublicKey = wgtypes.Key(b)
		case unix.WGPEER_A_ENDPOINT:
			endpoint, err := peerEndpoint(fields.Bytes())
			if err != nil {
				return p, err
			}
			p.Endpoint = &endpoint
		case unix.WGPEER_A_LAST_HANDSHAKE_TIME:
			b := fields.Bytes()
			var seconds int64
			switch len(b) {
			case 8:
				seconds = int64(int32(binary.NativeEndian.Uint32(b)))
			case 16:
				seconds = int64(binary.NativeEndian.Uint64(b))
			default:
				return p, errors.New("invalid peer handshake time")
			}
			if seconds != 0 {
				p.LatestHandshakeAt = &seconds
			}
		case unix.WGPEER_A_RX_BYTES:
			p.TransferRx = fields.Uint64()
		case unix.WGPEER_A_TX_BYTES:
			p.TransferTx = fields.Uint64()
		}
	}
	return p, fields.Err()
}

func peerEndpoint(b []byte) (netip.AddrPort, error) {
	var addr netip.Addr
	switch {
	case len(b) == unix.SizeofSockaddrInet4 && binary.NativeEndian.Uint16(b) == unix.AF_INET:
		addr = netip.AddrFrom4([4]byte(b[4:8]))
	case len(b) == unix.SizeofSockaddrInet6 && binary.NativeEndian.Uint16(b) == unix.AF_INET6:
		addr = netip.AddrFrom16([16]byte(b[8:24]))
		if index := binary.NativeEndian.Uint32(b[24:]); index != 0 {
			zone := strconv.FormatUint(uint64(index), 10)
			if iface, err := net.InterfaceByIndex(int(index)); err == nil {
				zone = iface.Name
			}
			addr = addr.WithZone(zone)
		}
	default:
		return netip.AddrPort{}, fmt.Errorf("invalid peer endpoint of length %d", len(b))
	}
	return netip.AddrPortFrom(addr, binary.BigEndian.Uint16(b[2:4])), nil
}
