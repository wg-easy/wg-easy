package network

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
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
	tag := "wg-easy-go-" + owner + "-" + name
	hash := sha256.Sum256([]byte(tag))
	return removeCheckedLink(temporary, func() (*Status, error) {
		link, err := lookup(temporary)
		if err != nil || link == nil {
			return nil, err
		}
		if link.Name == temporary && vpn.ValidKind(link.Kind) &&
			(link.group == max(1, binary.BigEndian.Uint32(hash[6:10])) || slices.Contains(link.altNames, tag)) {
			return link, nil
		}
		return nil, nil
	})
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
	// With no properties to set this is a capability check on loopback.
	// Older kernels can still remove a userspace TUN by closing its fd.
	probe := nl.NewNetlinkRequest(unix.RTM_NEWLINKPROP, unix.NLM_F_ACK)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = 1 // LOOPBACK_IFINDEX
	probe.AddData(msg)
	_, probeErr := probe.Execute(unix.NETLINK_ROUTE, 0)
	if probeErr == nil {
		attrs := netlink.NewLinkAttrs()
		attrs.Name, attrs.Group = name, group
		link := &netlink.GenericLink{LinkAttrs: attrs, LinkType: kind}
		if err := netlink.LinkAdd(link); !errors.Is(err, unix.EOPNOTSUPP) {
			if errors.Is(err, unix.EEXIST) {
				return nil, ErrLinkExists
			}
			return nil, err
		}
	} else if !errors.Is(probeErr, unix.EOPNOTSUPP) {
		return nil, fmt.Errorf("check support for interface alternate names: %w", probeErr)
	}
	tun := &netlink.Tuntap{
		Name: name, Mode: netlink.TUNTAP_MODE_TUN,
		Flags:  netlink.TUNTAP_TUN_EXCL | netlink.TUNTAP_NO_PI | netlink.TUNTAP_VNET_HDR,
		Queues: 1, NonPersist: true,
	}
	if err := netlink.LinkAdd(tun); err != nil {
		if errors.Is(probeErr, unix.EOPNOTSUPP) {
			return nil, fmt.Errorf("kernel lacks interface alternate names; userspace tunnel needs /dev/net/tun: %w", err)
		}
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

func (m *Manager) setMTU(link *Status, mtu int) error {
	return m.updateLink(link, func(req *nl.NetlinkRequest, msg *nl.IfInfomsg) {
		req.AddData(nl.NewRtAttr(unix.IFLA_MTU, nl.Uint32Attr(uint32(mtu))))
	})
}

func (m *Manager) bringUp(link *Status) error {
	return m.updateLink(link, func(_ *nl.NetlinkRequest, msg *nl.IfInfomsg) {
		msg.Change, msg.Flags = unix.IFF_UP, unix.IFF_UP
	})
}

func (m *Manager) updateLink(link *Status, update func(*nl.NetlinkRequest, *nl.IfInfomsg)) error {
	inspect := func() (*Status, error) { return m.activeLink(link.Name) }
	err := changeTaggedLink(link, inspect, unix.RTM_SETLINK, update)
	if errors.Is(err, unix.EOPNOTSUPP) && m.tunnels[link.Name].daemon != nil {
		// Old kernels have no alternate names. The supervised daemon owns
		// the nonpersistent TUN descriptor for the lifetime of this link.
		if _, err := inspect(); err != nil {
			return err
		}
		req := nl.NewNetlinkRequest(unix.RTM_SETLINK, unix.NLM_F_ACK)
		msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
		msg.Index = int32(link.Index)
		req.AddData(msg)
		update(req, msg)
		_, err = req.Execute(unix.NETLINK_ROUTE, 0)
	}
	return err
}

// Select the candidate by name and attach a one-use tag in one kernel
// operation, before inspecting its ownership. This also covers old links
// whose reserved name and VPN kind are the only evidence we have.
func removeCheckedLink(name string, inspect func() (*Status, error)) (err error) {
	candidate, err := lookup(name)
	if err != nil {
		return err
	}
	if candidate == nil || candidate.Name != name || !vpn.ValidKind(candidate.Kind) {
		// Only a TUN from a recognized local VPN generation is eligible. Let the
		// journal distinguish an absent link from a rename or a collision.
		current, err := inspect()
		if err != nil || current == nil {
			return err
		}
		if candidate == nil || candidate.Name != name || candidate.Kind != "tuntap" {
			return fmt.Errorf("%s changed before teardown: %w", name, ErrForeignLink)
		}
	}
	return changeTaggedLink(candidate, inspect, unix.RTM_DELLINK, nil)
}

// Kernel backends support alternate names. Recheck the generation after
// tagging and select only the tag for the final DOWN or DELETE operation.
func changeTaggedLink(candidate *Status, inspect func() (*Status, error), op int, update func(*nl.NetlinkRequest, *nl.IfInfomsg)) (err error) {
	name := candidate.Name
	var index int
	if op == unix.RTM_SETLINK {
		index = candidate.Index // Follow the tracked link across a concurrent rename.
	}
	tag := "wg-easy-link-" + rand.Text()
	if err := changeLinkTag(unix.RTM_NEWLINKPROP, index, unix.IFLA_IFNAME, name, tag); err != nil {
		current, inspectErr := inspect()
		if inspectErr != nil || current == nil {
			return inspectErr
		}
		return fmt.Errorf("mark interface %s: %w", name, err)
	}
	deleted := false
	defer func() {
		if !deleted {
			cleanup := changeLinkTag(unix.RTM_DELLINKPROP, 0, unix.IFLA_ALT_IFNAME, tag, tag)
			if cleanup != nil && !errors.Is(cleanup, unix.ENOENT) && !errors.Is(cleanup, unix.ENODEV) {
				err = errors.Join(err, cleanup)
			}
		}
	}()
	checked, err := inspect()
	if err != nil || checked == nil {
		return err
	}
	unconfirmed := func() error {
		if op == unix.RTM_DELLINK {
			return fmt.Errorf("%s changed during deletion: %w", name, ErrForeignLink)
		}
		// Inspection still recognizes the generation. Retry its firewall
		// fallback if another process removed only the temporary tag.
		return fmt.Errorf("could not confirm link change for %s", name)
	}
	if !slices.Contains(checked.altNames, tag) {
		return unconfirmed()
	}
	req := nl.NewNetlinkRequest(op, unix.NLM_F_ACK)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	req.AddData(msg)
	if update != nil {
		update(req, msg)
	}
	req.AddData(nl.NewRtAttr(unix.IFLA_ALT_IFNAME, nl.ZeroTerminated(tag)))
	_, err = req.Execute(unix.NETLINK_ROUTE, 0)
	if errors.Is(err, unix.ENODEV) || errors.Is(err, unix.EINVAL) {
		// Older kernels return EINVAL for a missing alternate name. Check
		// whether the link vanished, changed, or rejected deletion itself.
		current, inspectErr := inspect()
		if inspectErr != nil || current == nil {
			return inspectErr
		}
		if !slices.Contains(current.altNames, tag) {
			return unconfirmed()
		}
	}
	deleted = err == nil && op == unix.RTM_DELLINK
	return err
}

// Suspend even if the primary name lookup failed. A reused index must still
// match the tracked generation and backend, both before and after tagging.
func (m *Manager) suspendGeneration(name string, record *state.HookRecord) error {
	if !m.owner.Held() {
		return fmt.Errorf("interface %s is not running under this manager", name)
	}
	expected := m.configured[name].kind
	if record == nil {
		tracked := m.active[name]
		if tracked.index == 0 || tracked.group == 0 {
			return fmt.Errorf("no tracked generation for %s", name)
		}
		record = &state.HookRecord{Name: name, Index: tracked.index, LinkGroup: tracked.group}
	} else {
		namespace, err := networkNamespace()
		if err != nil {
			return err
		}
		if record.Namespace != namespace || record.Name != name {
			return fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
		expected = vpn.WireGuard
		if record.Env.Amnezia {
			expected = vpn.AmneziaWG
		}
	}
	daemon := m.tunnels[name].daemon
	inspect := func() (*Status, error) {
		current, err := lookupIndex(record.Index)
		if err != nil || current == nil {
			return nil, err
		}
		if !current.hasRecordMarker(record) {
			return nil, fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
		kind := current.Kind
		if kind == "tuntap" {
			if daemon != nil {
				kind = daemon.Kind
			} else {
				kind, err = vpn.UserspaceKind(current.Name)
				if err != nil {
					return nil, err
				}
			}
		}
		if !vpn.ValidKind(kind) || (expected != "" && kind != expected) {
			return nil, fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
		return current, nil
	}
	link, err := inspect()
	if err == nil && link != nil && link.Up {
		err = changeTaggedLink(link, inspect, unix.RTM_SETLINK, func(_ *nl.NetlinkRequest, msg *nl.IfInfomsg) { msg.Change = unix.IFF_UP })
	}
	if err != nil && daemon != nil && !errors.Is(err, ErrForeignLink) {
		// Its TUN is fd-owned, including on kernels without alternate names.
		return errors.Join(err, daemon.Stop())
	}
	return err
}

func changeLinkTag(op, index, selector int, lookupName, tag string) error {
	req := nl.NewNetlinkRequest(op, unix.NLM_F_ACK)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(index)
	req.AddData(msg)
	if index == 0 {
		req.AddData(nl.NewRtAttr(selector, nl.ZeroTerminated(lookupName)))
	}
	props := nl.NewRtAttr(unix.IFLA_PROP_LIST|unix.NLA_F_NESTED, nil)
	props.AddRtAttr(unix.IFLA_ALT_IFNAME, nl.ZeroTerminated(tag))
	req.AddData(props)
	_, err := req.Execute(unix.NETLINK_ROUTE, 0)
	return err
}
