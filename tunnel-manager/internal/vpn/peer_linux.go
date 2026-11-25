package vpn

import (
	"encoding/binary"
	"net"
	"slices"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"golang.org/x/sys/unix"
)

type explicitPeer struct {
	key      wgtypes.Key
	endpoint []byte
	mapped   []net.IPNet
}

// wgctrl infers IPv4 for mapped IPv6 prefixes and omits the IPv6 scope ID.
// Let its single ConfigureDevice call create/update all peers and replace
// AllowedIPs before appending these attributes to the verified device.
func (d *Device) configureExplicitPeers(batch []wgtypes.PeerConfig) error {
	ordinary := slices.Clone(batch)
	var explicit []explicitPeer
	for i, update := range batch {
		if !needsExplicitAttributes(update) {
			continue
		}
		peer := explicitPeer{key: update.PublicKey}
		if ep := update.Endpoint; ep != nil && ep.Zone != "" {
			scope, err := iputil.ZoneIndex(ep.Zone)
			if err != nil {
				return err
			}
			addr := make([]byte, unix.SizeofSockaddrInet6)
			binary.NativeEndian.PutUint16(addr[:2], unix.AF_INET6)
			binary.BigEndian.PutUint16(addr[2:4], uint16(ep.Port))
			copy(addr[8:24], ep.IP.To16())
			binary.NativeEndian.PutUint32(addr[24:], scope)
			peer.endpoint = addr
			ordinary[i].Endpoint = nil
		}
		// Preserve the original update for individual retries after a partial write.
		ordinary[i].AllowedIPs = nil
		for _, ip := range update.AllowedIPs {
			if isMappedIPv6(ip) {
				peer.mapped = append(peer.mapped, ip)
			} else {
				ordinary[i].AllowedIPs = append(ordinary[i].AllowedIPs, ip)
			}
		}
		explicit = append(explicit, peer)
	}
	if err := d.configure(wgtypes.Config{Peers: ordinary}); err != nil {
		return err
	}
	family, err := netlink.GenlFamilyGet(d.control.Kind)
	if err != nil {
		return err
	}
	return writeExplicitPeers(explicit, func(peers *nl.RtAttr) error {
		req := nl.NewNetlinkRequest(int(family.ID), unix.NLM_F_ACK)
		req.AddRawData([]byte{unix.WG_CMD_SET_DEVICE, uint8(family.Version), 0, 0})
		req.AddRawData(nl.NewRtAttr(unix.WGDEVICE_A_IFNAME, nl.ZeroTerminated(d.control.Name)).Serialize())
		req.AddRawData(peers.Serialize())
		_, err := req.Execute(unix.NETLINK_GENERIC, 0)
		return err
	})
}

// Count at least one entry per peer and one per mapped prefix. Even with a
// key, flags, scoped endpoint and one prefix per peer, the nested attribute
// stays below the netlink u16 length limit. Large peers span several writes.
func writeExplicitPeers(updates []explicitPeer, send func(*nl.RtAttr) error) error {
	const entriesPerMessage = 128
	peers := nl.NewRtAttr(unix.WGDEVICE_A_PEERS|unix.NLA_F_NESTED, nil)
	room := entriesPerMessage
	for _, update := range updates {
		for {
			if room == 0 {
				if err := send(peers); err != nil {
					return err
				}
				peers = nl.NewRtAttr(unix.WGDEVICE_A_PEERS|unix.NLA_F_NESTED, nil)
				room = entriesPerMessage
			}
			n := min(room, len(update.mapped))
			peer := peers.AddRtAttr(unix.NLA_F_NESTED, nil)
			peer.AddRtAttr(unix.WGPEER_A_PUBLIC_KEY, update.key[:])
			peer.AddRtAttr(unix.WGPEER_A_FLAGS, nl.Uint32Attr(unix.WGPEER_F_UPDATE_ONLY))
			if update.endpoint != nil {
				peer.AddRtAttr(unix.WGPEER_A_ENDPOINT, update.endpoint)
				update.endpoint = nil
			}
			if n > 0 {
				allowed := peer.AddRtAttr(unix.WGPEER_A_ALLOWEDIPS|unix.NLA_F_NESTED, nil)
				for _, ip := range update.mapped[:n] {
					entry := allowed.AddRtAttr(unix.NLA_F_NESTED, nil)
					bits, _ := ip.Mask.Size()
					entry.AddRtAttr(unix.WGALLOWEDIP_A_FAMILY, nl.Uint16Attr(unix.AF_INET6))
					entry.AddRtAttr(unix.WGALLOWEDIP_A_IPADDR, ip.IP)
					entry.AddRtAttr(unix.WGALLOWEDIP_A_CIDR_MASK, []byte{uint8(bits)})
				}
				update.mapped = update.mapped[n:]
			}
			room -= max(1, n)
			if len(update.mapped) == 0 {
				break
			}
		}
	}
	return send(peers)
}
