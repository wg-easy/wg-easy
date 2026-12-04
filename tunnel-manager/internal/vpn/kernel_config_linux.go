package vpn

import (
	"errors"
	"fmt"

	"github.com/Jipok/wgctrl-go"
	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/mdlayher/genetlink"
	"github.com/mdlayher/netlink"
	rtnetlink "github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func (c Control) openKernel(name string) (*Device, error) {
	reader, err := wgctrl.New()
	if err != nil {
		return nil, err
	}
	defer releaseControl(reader, c.Name)
	live, err := reader.Device(c.Name)
	if err != nil {
		return nil, err
	}
	if live.Type != wgtypes.LinuxKernel || live.Name != name || live.IsAmnezia != (c.Kind == AmneziaWG) {
		return nil, errDeviceChanged
	}
	if err := c.verifyKernelLink(); err != nil {
		return nil, err
	}
	conn, err := genetlink.Dial(nil)
	if err != nil {
		return nil, err
	}
	family, err := conn.GetFamily(c.Kind)
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return &Device{Device: live, control: c, client: conn, configure: func(cfg wgtypes.Config) error {
		return c.configureKernel(conn, family, cfg)
	}}, nil
}

func (c Control) verifyKernelLink() error {
	link, err := rtnetlink.LinkByIndex(c.Index)
	if _, missing := errors.AsType[rtnetlink.LinkNotFoundError](err); missing {
		return errors.Join(errDeviceChanged, err)
	}
	if err != nil {
		return err
	}
	attrs := link.Attrs()
	if attrs.Index != c.Index || attrs.Group != c.Group || attrs.Name != c.Name || link.Type() != c.Kind {
		return errDeviceChanged
	}
	return nil
}

// WG_CMD_SET_DEVICE accepts a single selector. Address every fragment by the
// captured ifindex, and check the manager's group just before sending in case
// that index was explicitly recycled while peers or endpoints were prepared.
func (c Control) configureKernel(conn *genetlink.Conn, family genetlink.Family, cfg wgtypes.Config) error {
	for batch := range kernelBatches(cfg) {
		data, err := kernelConfigAttrs(c.Index, family.Version, batch)
		if err != nil {
			return err
		}
		if err := c.verifyKernelLink(); err != nil {
			return err
		}
		_, err = conn.Execute(genetlink.Message{
			Header: genetlink.Header{Command: unix.WG_CMD_SET_DEVICE, Version: family.Version},
			Data:   data,
		}, family.ID, netlink.Request|netlink.Acknowledge)
		if err != nil {
			return err
		}
	}
	return nil
}

func kernelConfigAttrs(index int, version uint8, cfg wgtypes.Config) ([]byte, error) {
	attrs := netlink.NewAttributeEncoder()
	attrs.Uint32(unix.WGDEVICE_A_IFINDEX, uint32(index))
	if cfg.PrivateKey != nil {
		attrs.Bytes(unix.WGDEVICE_A_PRIVATE_KEY, cfg.PrivateKey[:])
	}
	if cfg.ListenPort != nil {
		attrs.Uint16(unix.WGDEVICE_A_LISTEN_PORT, uint16(*cfg.ListenPort))
	}
	if cfg.FirewallMark != nil {
		attrs.Uint32(unix.WGDEVICE_A_FWMARK, uint32(*cfg.FirewallMark))
	}
	if cfg.ReplacePeers {
		attrs.Uint32(unix.WGDEVICE_A_FLAGS, unix.WGDEVICE_F_REPLACE_PEERS)
	}
	if err := encodeKernelAmnezia(attrs, version, cfg); err != nil {
		return nil, err
	}
	if len(cfg.Peers) > 0 {
		attrs.Nested(unix.WGDEVICE_A_PEERS, func(peers *netlink.AttributeEncoder) error {
			for i, peer := range cfg.Peers {
				peers.Nested(uint16(i), func(p *netlink.AttributeEncoder) error {
					return encodeKernelPeer(p, version, peer)
				})
			}
			return nil
		})
	}
	return attrs.Encode()
}

// AmneziaWG device attribute numbers from its wireguard.h UAPI.
const (
	awgDeviceJc               = 9
	awgDeviceH1               = 14
	awgDeviceS3               = 19
	awgDeviceS4               = 20
	awgDeviceI1               = 21
	awgDeviceHeaderProtection = 26
	awgDeviceContentPadding   = 27
	awgDeviceRandomTrailers   = 33
)

func encodeKernelAmnezia(attrs *netlink.AttributeEncoder, version uint8, cfg wgtypes.Config) error {
	for i, n := range [...]*int{cfg.Jc, cfg.Jmin, cfg.Jmax, cfg.S1, cfg.S2} {
		if n != nil {
			attrs.Uint16(awgDeviceJc+uint16(i), uint16(*n))
		}
	}
	for i, h := range [...]*string{cfg.H1, cfg.H2, cfg.H3, cfg.H4} {
		if h == nil {
			continue
		}
		r, err := wgtypes.ParseUintRange(*h)
		if err != nil {
			return err
		}
		attr := awgDeviceH1 + uint16(i)
		switch version {
		case 1:
			attrs.Uint32(attr, r.Lo)
		case 2:
			attrs.String(attr, r.String())
		default:
			attrs.Uint64(attr, uint64(r.Hi)<<32|uint64(r.Lo))
		}
	}
	if version < 2 {
		return nil
	}
	for i, n := range [...]*int{cfg.S3, cfg.S4} {
		if n != nil {
			attrs.Uint16(awgDeviceS3+uint16(i), uint16(*n))
		}
	}
	for i, s := range [...]*string{cfg.I1, cfg.I2, cfg.I3, cfg.I4, cfg.I5} {
		if s != nil {
			attrs.String(awgDeviceI1+uint16(i), *s)
		}
	}
	if version < 3 {
		return nil
	}
	if cfg.HeaderProtectionKey != nil {
		const nonceSize = 12
		for i, n := range [...]*int{cfg.S1, cfg.S2, cfg.S3, cfg.S4} {
			if n != nil && *n < nonceSize {
				return fmt.Errorf("S%d must be at least %d when HeaderProtectionKey is set", i+1, nonceSize)
			}
		}
		attrs.Bytes(awgDeviceHeaderProtection, cfg.HeaderProtectionKey[:])
	}
	for i, r := range [...]*wgtypes.UintRange{cfg.ContentPaddingAddition, cfg.RekeyAfterTime, cfg.RekeyTimeout, cfg.RejectAfterTime, cfg.KeepaliveTimeout, cfg.MaxHandshakeAttempts} {
		if r != nil {
			attrs.Uint32(awgDeviceContentPadding+uint16(i), r.Hi<<16|r.Lo)
		}
	}
	for i, flag := range [...]*bool{cfg.RandomTrailers, cfg.DisableCookies} {
		if flag != nil {
			var value uint8
			if *flag {
				value = 1
			}
			attrs.Uint8(awgDeviceRandomTrailers+uint16(i), value)
		}
	}
	return nil
}
