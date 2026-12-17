//go:build !simhost

package vpn

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/mdlayher/genetlink"
	"github.com/mdlayher/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/linktag"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/netlinkctx"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/shutdown"
	"golang.org/x/sys/unix"
)

type kernelConn struct {
	*genetlink.Conn
	stop func() bool
}

// Interrupt family discovery and device writes on the same context as the
// kernel dump. A device can retain its control connection across batches.
func dialKernel(ctx context.Context) (*kernelConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := genetlink.Dial(nil)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	return &kernelConn{Conn: conn, stop: stop}, nil
}

func (c *kernelConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

// ClearTaggedKernelPeers replaces the peer set of a retiring generation. The
// caller has attached and verified a temporary alternate name on that link.
func ClearTaggedKernelPeers(ctx context.Context, kind, tag string) (err error) {
	conn, err := dialKernel(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	family, err := conn.GetFamily(kind)
	if err != nil {
		return err
	}
	return setKernelBatch(ctx, conn.Conn, family, tag, wgtypes.Config{ReplacePeers: true})
}

func (c Control) openKernel(ctx context.Context, name string) (*Device, error) {
	conn, err := dialKernel(ctx)
	if err != nil {
		return nil, err
	}
	family, err := conn.GetFamily(c.Kind)
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	live, err := c.readKernelDevice(ctx, name, family.ID, family.Version, true)
	if err == nil {
		err = c.verifyKernelLink(ctx, "")
	}
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return &Device{Device: live, control: c, client: conn, configure: func(cfg wgtypes.Config) error {
		return c.configureKernel(ctx, conn.Conn, family, cfg)
	}}, nil
}

func (c Control) verifyKernelLink(ctx context.Context, tag string) error {
	link, err := netlinkctx.Link(ctx, c.Index, "")
	if errors.Is(err, unix.ENODEV) {
		return errors.Join(errDeviceChanged, err)
	}
	if err != nil {
		return err
	}
	attrs := link.Attrs()
	if attrs.Index != c.Index || attrs.Group != c.Group || attrs.Name != c.Name || link.Type() != c.Kind ||
		(tag != "" && !slices.Contains(attrs.AltNames, tag)) {
		return errDeviceChanged
	}
	return nil
}

// WG_CMD_SET_DEVICE accepts a single selector. The operation's alternate name
// stays with the verified link across a rename and disappears with the link.
func (c Control) configureKernel(ctx context.Context, conn *genetlink.Conn, family genetlink.Family, cfg wgtypes.Config) (err error) {
	ctx, cleanup, release := shutdown.ReserveCleanup(ctx)
	defer release()
	tag, err := linktag.Attach(ctx, cleanup, c.Index, c.Name)
	if errors.Is(err, unix.ENODEV) {
		return errors.Join(errDeviceChanged, err)
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, linktag.Remove(cleanup, tag)) }()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	for batch := range kernelBatches(cfg) {
		if err := c.verifyKernelLink(ctx, tag); err != nil {
			return err
		}
		if err := setKernelBatch(ctx, conn, family, tag, batch); err != nil {
			return err
		}
	}
	return nil
}

func setKernelBatch(ctx context.Context, conn *genetlink.Conn, family genetlink.Family, tag string, cfg wgtypes.Config) error {
	data, err := kernelConfigAttrs(ctx, tag, family.Version, cfg)
	if err != nil {
		return err
	}
	_, err = conn.Execute(genetlink.Message{
		Header: genetlink.Header{Command: unix.WG_CMD_SET_DEVICE, Version: family.Version},
		Data:   data,
	}, family.ID, netlink.Request|netlink.Acknowledge)
	return err
}

func kernelConfigAttrs(ctx context.Context, tag string, version uint8, cfg wgtypes.Config) ([]byte, error) {
	attrs := netlink.NewAttributeEncoder()
	attrs.String(unix.WGDEVICE_A_IFNAME, tag)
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
					return encodeKernelPeer(ctx, p, version, peer)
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

// Decode the version-specific attributes from the same complete snapshot as its peers.
func (dump *kernelDump) decodeAmnezia(field *netlink.AttributeDecoder) error {
	d := &dump.device
	attr := field.Type()
	switch {
	case attr >= awgDeviceJc && attr < awgDeviceH1:
		values := [...]*int{&d.Jc, &d.Jmin, &d.Jmax, &d.S1, &d.S2}
		*values[attr-awgDeviceJc] = int(field.Uint16())
	case attr >= awgDeviceH1 && attr < awgDeviceH1+4:
		headers := [...]*wgtypes.UintRange{&d.H1, &d.H2, &d.H3, &d.H4}
		r := headers[attr-awgDeviceH1]
		switch dump.version {
		case 1:
			r.Lo = field.Uint32()
			r.Hi = r.Lo
		case 2:
			parsed, err := wgtypes.ParseUintRange(field.String())
			if err != nil {
				return err
			}
			*r = parsed
		default:
			v := field.Uint64()
			r.Lo, r.Hi = uint32(v), uint32(v>>32)
		}
	case attr == awgDeviceS3:
		d.S3 = int(field.Uint16())
	case attr >= awgDeviceI1 && attr < awgDeviceI1+5:
		packets := [...]*string{&d.I1, &d.I2, &d.I3, &d.I4, &d.I5}
		*packets[attr-awgDeviceI1] = field.String()
	case attr == awgDeviceHeaderProtection:
		var key wgtypes.Key
		field.Do(readKernelKey(&key))
		d.HeaderProtectionKey = (*[32]byte)(&key)
	case attr >= awgDeviceContentPadding && attr < awgDeviceRandomTrailers:
		ranges := [...]**wgtypes.UintRange{&d.ContentPaddingAddition, &d.RekeyAfterTime, &d.RekeyTimeout, &d.RejectAfterTime, &d.KeepaliveTimeout, &d.MaxHandshakeAttempts}
		v := field.Uint32()
		*ranges[attr-awgDeviceContentPadding] = &wgtypes.UintRange{Lo: uint32(uint16(v)), Hi: v >> 16}
	case attr == awgDeviceRandomTrailers:
		d.RandomTrailers = field.Uint8() != 0
		d.SawRandomTrailers = true
		d.AmneziaVersion = wgtypes.AWG31
	case attr == awgDeviceRandomTrailers+1:
		d.DisableCookies = field.Uint8() != 0
	}
	return field.Err()
}
