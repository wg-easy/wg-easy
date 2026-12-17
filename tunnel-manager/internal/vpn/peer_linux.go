package vpn

import (
	"context"
	"encoding/binary"
	"fmt"
	"iter"
	"net"
	"os"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/mdlayher/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
	"golang.org/x/sys/unix"
)

// Keep the verified directory entry pinned through connect, even across a rename.
func pinSocket(path string, owner os.FileInfo) (*os.File, error) {
	file, err := os.OpenFile(path, unix.O_PATH|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && (info.Mode()&os.ModeSocket == 0 || !os.SameFile(info, owner)) {
		err = fmt.Errorf("%s: %w", path, errDeviceChanged)
	}
	if err != nil {
		releaseControl(file, path)
		return nil, err
	}
	return file, nil
}

// Keep wgctrl's per-message bounds so every nested peer array fits in a
// netlink attribute. Device settings and replace flags belong to the initial
// fragment. Further AllowedIPs append to a peer only while it still exists.
func kernelBatches(cfg wgtypes.Config) iter.Seq[wgtypes.Config] {
	const maxPeers, maxIPs = 32, 256
	return func(yield func(wgtypes.Config) bool) {
		batch := cfg
		batch.Peers = nil
		room := maxIPs
		for _, peer := range cfg.Peers {
			for {
				if len(batch.Peers) == maxPeers || room == 0 {
					if !yield(batch) {
						return
					}
					batch = wgtypes.Config{}
					room = maxIPs
				}
				n := min(room, len(peer.AllowedIPs))
				part := peer
				part.AllowedIPs = peer.AllowedIPs[:n]
				batch.Peers = append(batch.Peers, part)
				room -= n
				if n == len(peer.AllowedIPs) {
					break
				}
				peer = wgtypes.PeerConfig{PublicKey: peer.PublicKey, UpdateOnly: true, AllowedIPs: peer.AllowedIPs[n:]}
			}
		}
		yield(batch)
	}
}

func encodeKernelPeer(ctx context.Context, attrs *netlink.AttributeEncoder, version uint8, p wgtypes.PeerConfig) error {
	attrs.Bytes(unix.WGPEER_A_PUBLIC_KEY, p.PublicKey[:])
	var flags uint32
	if p.Remove {
		flags |= unix.WGPEER_F_REMOVE_ME
	}
	if p.UpdateOnly {
		flags |= unix.WGPEER_F_UPDATE_ONLY
	}
	if p.ReplaceAllowedIPs {
		flags |= unix.WGPEER_F_REPLACE_ALLOWEDIPS
	}
	if flags != 0 {
		attrs.Uint32(unix.WGPEER_A_FLAGS, flags)
	}
	if p.PresharedKey != nil {
		attrs.Bytes(unix.WGPEER_A_PRESHARED_KEY, p.PresharedKey[:])
	}
	if p.Endpoint != nil {
		data, err := kernelEndpoint(ctx, p.Endpoint)
		if err != nil {
			return err
		}
		attrs.Bytes(unix.WGPEER_A_ENDPOINT, data)
	}
	if p.PersistentKeepaliveInterval != nil {
		seconds := uint16(p.PersistentKeepaliveInterval.Seconds())
		if version < 3 {
			attrs.Uint16(unix.WGPEER_A_PERSISTENT_KEEPALIVE_INTERVAL, seconds)
		} else {
			// AmneziaWG 3 encodes a fixed interval as a pair of equal bounds.
			attrs.Uint32(unix.WGPEER_A_PERSISTENT_KEEPALIVE_INTERVAL, uint32(seconds)<<16|uint32(seconds))
		}
	}
	if len(p.AllowedIPs) > 0 {
		attrs.Nested(unix.WGPEER_A_ALLOWEDIPS, func(ips *netlink.AttributeEncoder) error {
			for i, ip := range p.AllowedIPs {
				prefix := iputil.PrefixFromIPNet(ip)
				if !prefix.IsValid() {
					return fmt.Errorf("invalid allowed IP %v", ip)
				}
				family := uint16(unix.AF_INET6)
				if prefix.Addr().Is4() {
					family = unix.AF_INET
				}
				ips.Nested(uint16(i), func(entry *netlink.AttributeEncoder) error {
					entry.Uint16(unix.WGALLOWEDIP_A_FAMILY, family)
					entry.Bytes(unix.WGALLOWEDIP_A_IPADDR, prefix.Addr().AsSlice())
					entry.Uint8(unix.WGALLOWEDIP_A_CIDR_MASK, uint8(prefix.Bits()))
					return nil
				})
			}
			return nil
		})
	}
	return nil
}

func kernelEndpoint(ctx context.Context, ep *net.UDPAddr) ([]byte, error) {
	addr := ep.AddrPort().Addr().Unmap()
	var data []byte
	switch {
	case addr.Is4():
		data = make([]byte, unix.SizeofSockaddrInet4)
		binary.NativeEndian.PutUint16(data, unix.AF_INET)
		copy(data[4:8], addr.AsSlice())
	case addr.Is6():
		scope, err := iputil.ZoneIndex(ctx, addr.Zone())
		if err != nil {
			return nil, err
		}
		data = make([]byte, unix.SizeofSockaddrInet6)
		binary.NativeEndian.PutUint16(data, unix.AF_INET6)
		copy(data[8:24], addr.AsSlice())
		binary.NativeEndian.PutUint32(data[24:], scope)
	default:
		return nil, fmt.Errorf("invalid endpoint %v", ep)
	}
	binary.BigEndian.PutUint16(data[2:4], uint16(ep.Port))
	return data, nil
}
