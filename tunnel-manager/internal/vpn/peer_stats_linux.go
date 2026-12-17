//go:build !simhost

package vpn

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/mdlayher/genetlink"
	"github.com/mdlayher/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/netlinkctx"
	"golang.org/x/sys/unix"
)

func (c Control) kernelStats(ctx context.Context, name string) (*DeviceStats, error) {
	conn, err := dialKernel(ctx)
	if err != nil {
		return nil, err
	}
	defer releaseControl(conn, name)
	family, err := conn.GetFamily(c.Kind)
	if err != nil {
		return nil, err
	}
	device, err := c.readKernelDevice(ctx, name, family.ID, family.Version, false)
	if err != nil {
		return nil, err
	}
	if err := c.verifyKernelLink(ctx, ""); err != nil {
		return nil, err
	}
	return publicStats(device), nil
}

// Both reconciliation and statistics require a complete, generation-specific snapshot.
func (c Control) readKernelDevice(ctx context.Context, name string, family uint16, version uint8, config bool) (*wgtypes.Device, error) {
	req := nl.NewNetlinkRequest(int(family), unix.NLM_F_DUMP)
	req.AddRawData([]byte{unix.WG_CMD_GET_DEVICE, version, 0, 0})
	req.AddRawData(nl.NewRtAttr(unix.WGDEVICE_A_IFINDEX, nl.Uint32Attr(uint32(c.Index))).Serialize())
	// Execute inspects NLM_F_DUMP_INTR even on the terminal NLMSG_DONE.
	return c.completeKernelDump(ctx, name, version, config, func() ([][]byte, error) {
		return netlinkctx.Execute(ctx, req, unix.NETLINK_GENERIC, family)
	})
}

// An interrupted snapshot may contain valid-looking peers. Discard its fragments
// before decoding any of the device settings or peer access rules.
func (c Control) completeKernelDump(ctx context.Context, name string, version uint8, config bool, read func() ([][]byte, error)) (*wgtypes.Device, error) {
	var messages [][]byte
	for attempt := 1; ; attempt++ {
		var err error
		messages, err = read()
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EINTR) || attempt == 3 {
			return nil, fmt.Errorf("dump WireGuard peers: %w", err)
		}
	}
	dump := kernelDump{version: version, config: config, device: newKernelDevice(c.Kind, uint32(version))}
	for _, raw := range messages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var msg genetlink.Message
		if err := msg.UnmarshalBinary(raw); err != nil {
			return nil, err
		}
		if err := dump.decode(ctx, msg.Data); err != nil {
			return nil, err
		}
	}
	if dump.device.Name != name || dump.index != uint32(c.Index) {
		return nil, errDeviceChanged
	}
	return &dump.device, nil
}

func newKernelDevice(kind string, version uint32) wgtypes.Device {
	d := wgtypes.Device{Type: wgtypes.LinuxKernel, IsAmnezia: kind == AmneziaWG}
	if d.IsAmnezia {
		switch version {
		case 1:
			d.AmneziaVersion = wgtypes.AWG15
		case 2:
			d.AmneziaVersion = wgtypes.AWG20
		case 3:
			d.AmneziaVersion = wgtypes.AWG30
		}
	}
	return d
}

// CheckNewKernelAmnezia validates a fresh device using the generic-netlink
// family advertised by the replacement module. Version 3.1 extends version
// 3's family with the RandomTrailers and DisableCookies attributes.
func CheckNewKernelAmnezia(settings AmneziaSettings, version, maxAttr uint32) error {
	fresh := newKernelDevice(AmneziaWG, version)
	if fresh.AmneziaVersion == wgtypes.AWG30 && maxAttr >= awgDeviceRandomTrailers+1 {
		fresh.AmneziaVersion = wgtypes.AWG31
	}
	d := Device{Device: &fresh}
	return d.CheckSavedAmnezia(settings)
}

type kernelDump struct {
	device  wgtypes.Device
	index   uint32
	version uint8
	config  bool // Statistics skip secrets, AllowedIPs and unused Amnezia settings.
}

func (dump *kernelDump) decode(ctx context.Context, data []byte) error {
	fields, err := netlink.NewAttributeDecoder(data)
	if err != nil {
		return err
	}
	d := &dump.device
	for fields.Next() {
		switch fields.Type() {
		case unix.WGDEVICE_A_IFINDEX:
			dump.index = fields.Uint32()
		case unix.WGDEVICE_A_IFNAME:
			d.Name = fields.String()
		case unix.WGDEVICE_A_LISTEN_PORT:
			d.ListenPort = int(fields.Uint16())
		case unix.WGDEVICE_A_FWMARK:
			d.FirewallMark = int(fields.Uint32())
		case unix.WGDEVICE_A_PRIVATE_KEY:
			if dump.config {
				fields.Do(readKernelKey(&d.PrivateKey))
			}
		case unix.WGDEVICE_A_PUBLIC_KEY:
			if dump.config {
				fields.Do(readKernelKey(&d.PublicKey))
			}
		case awgDeviceS4:
			if d.IsAmnezia {
				d.S4 = int(fields.Uint16())
			}
		case unix.WGDEVICE_A_PEERS:
			fields.Nested(func(peers *netlink.AttributeDecoder) error { return dump.decodePeers(ctx, peers) })
		default:
			if dump.config && d.IsAmnezia {
				if err := dump.decodeAmnezia(fields); err != nil {
					return err
				}
			}
		}
	}
	return fields.Err()
}

func readKernelKey(key *wgtypes.Key) func([]byte) error {
	return func(b []byte) error {
		if len(b) != len(*key) {
			return errors.New("invalid WireGuard key length")
		}
		*key = wgtypes.Key(b)
		return nil
	}
}

func (dump *kernelDump) decodePeers(ctx context.Context, peers *netlink.AttributeDecoder) error {
	for peers.Next() {
		peers.Nested(func(fields *netlink.AttributeDecoder) error {
			p, err := dump.decodePeer(ctx, fields)
			if err != nil {
				return err
			}
			// A multipart continuation carries only the previous key and more AllowedIPs.
			live := dump.device.Peers
			if n := len(live); n != 0 && live[n-1].PublicKey == p.PublicKey {
				live[n-1].AllowedIPs = append(live[n-1].AllowedIPs, p.AllowedIPs...)
			} else {
				dump.device.Peers = append(live, p)
			}
			return nil
		})
	}
	return peers.Err()
}

func (dump *kernelDump) decodePeer(ctx context.Context, fields *netlink.AttributeDecoder) (wgtypes.Peer, error) {
	var p wgtypes.Peer
	for fields.Next() {
		switch fields.Type() {
		case unix.WGPEER_A_PUBLIC_KEY:
			fields.Do(readKernelKey(&p.PublicKey))
		case unix.WGPEER_A_ENDPOINT:
			endpoint, err := peerEndpoint(ctx, fields.Bytes())
			if err != nil {
				return p, err
			}
			p.Endpoint = net.UDPAddrFromAddrPort(endpoint)
		case unix.WGPEER_A_LAST_HANDSHAKE_TIME:
			b := fields.Bytes()
			var sec, nsec int64
			switch len(b) {
			case 8:
				sec, nsec = int64(int32(binary.NativeEndian.Uint32(b))), int64(int32(binary.NativeEndian.Uint32(b[4:])))
			case 16:
				sec, nsec = int64(binary.NativeEndian.Uint64(b)), int64(binary.NativeEndian.Uint64(b[8:]))
			default:
				return p, errors.New("invalid peer handshake time")
			}
			if sec != 0 || nsec != 0 {
				p.LastHandshakeTime = time.Unix(sec, nsec)
			}
		case unix.WGPEER_A_RX_BYTES:
			p.ReceiveBytes = int64(fields.Uint64())
		case unix.WGPEER_A_TX_BYTES:
			p.TransmitBytes = int64(fields.Uint64())
		case unix.WGPEER_A_PRESHARED_KEY:
			if dump.config {
				fields.Do(readKernelKey(&p.PresharedKey))
			}
		case unix.WGPEER_A_ALLOWEDIPS:
			if dump.config {
				fields.Nested(func(ips *netlink.AttributeDecoder) error {
					p.AllowedIPs = make([]net.IPNet, ips.Len())
					for i := 0; ips.Next(); i++ {
						ips.Nested(func(entry *netlink.AttributeDecoder) error {
							return decodeAllowedIP(entry, &p.AllowedIPs[i])
						})
					}
					return ips.Err()
				})
			}
		case unix.WGPEER_A_PERSISTENT_KEEPALIVE_INTERVAL:
			if dump.version < 3 {
				p.PersistentKeepaliveInterval = time.Duration(fields.Uint16()) * time.Second
			} else {
				p.PersistentKeepaliveInterval = time.Duration(uint16(fields.Uint32())) * time.Second
			}
		case unix.WGPEER_A_PROTOCOL_VERSION:
			p.ProtocolVersion = int(fields.Uint32())
		}
	}
	return p, fields.Err()
}

func decodeAllowedIP(fields *netlink.AttributeDecoder, ip *net.IPNet) error {
	var family uint16
	bits := -1
	for fields.Next() {
		switch fields.Type() {
		case unix.WGALLOWEDIP_A_IPADDR:
			ip.IP = fields.Bytes()
		case unix.WGALLOWEDIP_A_FAMILY:
			family = fields.Uint16()
		case unix.WGALLOWEDIP_A_CIDR_MASK:
			bits = int(fields.Uint8())
		}
	}
	if (family != unix.AF_INET || len(ip.IP) != net.IPv4len) && (family != unix.AF_INET6 || len(ip.IP) != net.IPv6len) {
		return errors.New("invalid WireGuard allowed IP family")
	}
	ip.Mask = net.CIDRMask(bits, len(ip.IP)*8)
	if ip.Mask == nil {
		return errors.New("invalid WireGuard allowed IP prefix length")
	}
	return fields.Err()
}

func peerEndpoint(ctx context.Context, b []byte) (netip.AddrPort, error) {
	var addr netip.Addr
	switch {
	case len(b) == unix.SizeofSockaddrInet4 && binary.NativeEndian.Uint16(b) == unix.AF_INET:
		addr = netip.AddrFrom4([4]byte(b[4:8]))
	case len(b) == unix.SizeofSockaddrInet6 && binary.NativeEndian.Uint16(b) == unix.AF_INET6:
		addr = netip.AddrFrom16([16]byte(b[8:24]))
		if index := binary.NativeEndian.Uint32(b[24:]); index != 0 {
			zone := strconv.FormatUint(uint64(index), 10)
			// net.InterfaceByIndex performs an uncancellable dump of all links.
			if link, err := netlinkctx.Link(ctx, int(index), ""); err == nil {
				zone = link.Attrs().Name
			} else if ctx.Err() != nil {
				return netip.AddrPort{}, ctx.Err()
			}
			addr = addr.WithZone(zone)
		}
	default:
		return netip.AddrPort{}, fmt.Errorf("invalid peer endpoint of length %d", len(b))
	}
	return netip.AddrPortFrom(addr, binary.BigEndian.Uint16(b[2:4])), nil
}
