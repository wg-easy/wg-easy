//go:build simhost

package vpn

import (
	"cmp"
	"context"
	"os"
	"slices"
	"strconv"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func socketDirectory() string { return simhost.Dir }

func (c Control) UserspaceReady(ctx context.Context) bool {
	inode, err := os.Lstat(UserspaceSocketPath(c.Kind, c.Name))
	return ctx.Err() == nil && err == nil && c.SocketInode != nil && os.SameFile(inode, c.SocketInode)
}

func (c Control) Stats(ctx context.Context, name string) (*DeviceStats, error) {
	d, err := c.Open(ctx, name)
	if err != nil {
		return nil, err
	}
	return publicStats(d.Device), nil
}

func (c Control) Open(ctx context.Context, name string) (*Device, error) {
	read := func() (*simhost.Link, error) {
		if err := simhost.Fault("read-device"); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		l, err := simhost.Read()
		if err != nil {
			return nil, err
		}
		if l == nil || l.Device.Name != name || l.Protocol != c.Kind || (l.Device.Type == wgtypes.Userspace) != c.Userspace {
			return nil, errDeviceChanged
		}
		if c.Userspace {
			if !c.UserspaceReady(ctx) {
				return nil, errDeviceChanged
			}
		} else if l.Group != c.Group || l.Index != c.Index {
			return nil, errDeviceChanged
		}
		return l, nil
	}
	l, err := read()
	if err != nil {
		return nil, err
	}
	return &Device{Device: &l.Device, control: c, configure: func(cfg wgtypes.Config) error {
		l, err := read()
		if err != nil {
			return err
		}
		d := &l.Device
		if cfg.PrivateKey != nil {
			d.PrivateKey = *cfg.PrivateKey
			d.PublicKey = cfg.PrivateKey.PublicKey()
		}
		if cfg.ListenPort != nil {
			d.ListenPort = *cfg.ListenPort
		}
		d.FirewallMark = effective(cfg.FirewallMark, d.FirewallMark)
		d.Jc, d.Jmin, d.Jmax = effective(cfg.Jc, d.Jc), effective(cfg.Jmin, d.Jmin), effective(cfg.Jmax, d.Jmax)
		d.S1, d.S2 = effective(cfg.S1, d.S1), effective(cfg.S2, d.S2)
		d.S3, d.S4 = effective(cfg.S3, d.S3), effective(cfg.S4, d.S4)
		headers := [...]*wgtypes.UintRange{&d.H1, &d.H2, &d.H3, &d.H4}
		for i, value := range [...]*string{cfg.H1, cfg.H2, cfg.H3, cfg.H4} {
			if value != nil {
				*headers[i], err = wgtypes.ParseUintRange(*value)
				if err != nil {
					return err
				}
			}
		}
		d.I1, d.I2, d.I3 = effective(cfg.I1, d.I1), effective(cfg.I2, d.I2), effective(cfg.I3, d.I3)
		d.I4, d.I5 = effective(cfg.I4, d.I4), effective(cfg.I5, d.I5)
		d.HeaderProtectionKey = cmp.Or(cfg.HeaderProtectionKey, d.HeaderProtectionKey)
		d.ContentPaddingAddition = cmp.Or(cfg.ContentPaddingAddition, d.ContentPaddingAddition)
		d.RekeyAfterTime = cmp.Or(cfg.RekeyAfterTime, d.RekeyAfterTime)
		d.RekeyTimeout = cmp.Or(cfg.RekeyTimeout, d.RekeyTimeout)
		d.RejectAfterTime = cmp.Or(cfg.RejectAfterTime, d.RejectAfterTime)
		d.KeepaliveTimeout = cmp.Or(cfg.KeepaliveTimeout, d.KeepaliveTimeout)
		d.MaxHandshakeAttempts = cmp.Or(cfg.MaxHandshakeAttempts, d.MaxHandshakeAttempts)
		d.RandomTrailers = effective(cfg.RandomTrailers, d.RandomTrailers)
		d.DisableCookies = effective(cfg.DisableCookies, d.DisableCookies)
		if cfg.ReplacePeers {
			d.Peers = nil
		}
		for _, change := range cfg.Peers {
			i := slices.IndexFunc(d.Peers, func(p wgtypes.Peer) bool { return p.PublicKey == change.PublicKey })
			if i < 0 {
				if change.UpdateOnly || change.Remove {
					continue
				}
				i = len(d.Peers)
				d.Peers = append(d.Peers, wgtypes.Peer{PublicKey: change.PublicKey})
			}
			if change.Remove {
				d.Peers = slices.Delete(d.Peers, i, i+1)
				continue
			}
			peer := &d.Peers[i]
			if change.PresharedKey != nil {
				peer.PresharedKey = *change.PresharedKey
			}
			if change.ReplaceAllowedIPs {
				peer.AllowedIPs = nil
			}
			peer.AllowedIPs = append(peer.AllowedIPs, change.AllowedIPs...)
			if change.Endpoint != nil {
				peer.Endpoint = change.Endpoint
			}
		}
		if cfg.ListenPort != nil && (d.Type == wgtypes.Userspace || l.Up) {
			return l.Bind("configure")
		}
		// A suspended kernel device still accepts peer removals.
		if len(cfg.Peers) > 0 && (l.Up || cfg.Peers[0].Remove) {
			return simhost.Effect("peers", name, l.Write)
		}
		// Initial grants on a down kernel interface precede the bind.
		return simhost.Effect("configure", name+" "+strconv.Itoa(len(d.Peers)), l.Write)
	}}, nil
}
