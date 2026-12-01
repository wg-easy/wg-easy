package network

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"slices"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/supervisor"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"golang.org/x/sys/unix"
)

func linkByName(name string) (netlink.Link, error) {
	link, err := netlink.LinkByName(name)
	if _, missing := errors.AsType[netlink.LinkNotFoundError](err); missing {
		return nil, nil
	}
	return link, err
}

func lookup(name string) (*Status, error) {
	link, err := linkByName(name)
	if err != nil || link == nil {
		return nil, err
	}
	return linkStatus(link), nil
}

func lookupIndex(index int) (*Status, error) {
	link, err := netlink.LinkByIndex(index)
	if _, missing := errors.AsType[netlink.LinkNotFoundError](err); missing {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return linkStatus(link), nil
}

func linkStatus(link netlink.Link) *Status {
	attrs := link.Attrs()
	kind := link.Type()
	if _, physical := link.(*netlink.Device); physical {
		kind = "" // No IFLA_INFO_KIND on a plain device.
	}
	return &Status{
		Name:     attrs.Name,
		Kind:     kind,
		Index:    attrs.Index,
		MTU:      attrs.MTU,
		Up:       attrs.Flags&net.FlagUp != 0,
		group:    attrs.Group,
		altNames: attrs.AltNames,
	}
}

// Older managers could crash between creating a kernel link under this private
// name and renaming it. Only remove a link with their staging group or tag.
func recoverLegacyStagedLink(owner, name string) error {
	temporary := socketID(owner, name)
	link, err := linkByName(temporary)
	if err != nil || link == nil {
		return err
	}
	attrs := link.Attrs()
	if attrs.Name != temporary || !vpn.ValidKind(link.Type()) {
		return nil
	}
	tag := "wg-easy-go-" + owner + "-" + name
	hash := sha256.Sum256([]byte(tag))
	if attrs.Group == max(1, binary.BigEndian.Uint32(hash[6:10])) || slices.Contains(attrs.AltNames, tag) {
		return remove(attrs.Index)
	}
	return nil
}

func recoverSockets(name, control string) error {
	for _, backend := range []string{vpn.WireGuard, vpn.AmneziaWG} {
		if err := supervisor.Recover(name, backend, control); err != nil {
			return err
		}
	}
	return nil
}

func create(name, kind, control string, group uint32, crashes chan<- error) (*supervisor.Process, error) {
	attrs := netlink.NewLinkAttrs()
	attrs.Name, attrs.Group = name, group
	link := &netlink.GenericLink{LinkAttrs: attrs, LinkType: kind}
	if err := netlink.LinkAdd(link); !errors.Is(err, unix.EOPNOTSUPP) {
		if errors.Is(err, unix.EEXIST) {
			return nil, ErrLinkExists
		}
		return nil, err
	}
	tun := &netlink.Tuntap{
		Name: name, Mode: netlink.TUNTAP_MODE_TUN,
		Flags:  netlink.TUNTAP_TUN_EXCL | netlink.TUNTAP_NO_PI | netlink.TUNTAP_VNET_HDR,
		Queues: 1, NonPersist: true,
	}
	if err := netlink.LinkAdd(tun); err != nil {
		return nil, err
	}
	// The daemon inherits its own descriptor. Closing the last one removes the TUN.
	defer func() {
		if err := tun.Fds[0].Close(); err != nil {
			slog.Warn("close manager TUN descriptor", "interface", name, "error", err)
		}
	}()
	if err := netlink.LinkSetGroup(tun, int(group)); err != nil {
		return nil, err
	}
	return supervisor.Start(name, kind, control, tun.Fds[0], crashes)
}

func setMTU(index, mtu int) error { return netlink.LinkSetMTU(&netlink.Device{Index: index}, mtu) }
func bringUp(index int) error     { return netlink.LinkSetUp(&netlink.Device{Index: index}) }
func suspend(index int) error     { return netlink.LinkSetDown(&netlink.Device{Index: index}) }

func remove(index int) error {
	err := netlink.LinkDel(&netlink.Device{Index: index})
	if errors.Is(err, unix.ENODEV) {
		return nil
	}
	return err
}
