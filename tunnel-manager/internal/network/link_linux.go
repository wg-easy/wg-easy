//go:build !simhost

package network

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"os"
	"os/exec"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/netlinkctx"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/supervisor"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
	"golang.org/x/sys/unix"
)

func lookupContext(ctx context.Context, index int, name string) (*Status, error) {
	link, err := netlinkctx.Link(ctx, index, name)
	if errors.Is(err, unix.ENODEV) {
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
		Name:  attrs.Name,
		Kind:  kind,
		Index: attrs.Index,
		MTU:   attrs.MTU,
		Up:    attrs.Flags&net.FlagUp != 0,
		group: attrs.Group,
	}
}

func userspaceExecutable(kind string) (os.FileInfo, error) {
	path, err := exec.LookPath(supervisor.Executable(kind))
	if err != nil {
		return nil, err
	}
	return os.Stat(path)
}

// Keep ownership of the one nonpersistent queue from the first ioctl. A
// failure setting its owner or group leaves a real, still unmarked link until
// the descriptor is closed. Recovery cannot infer ownership from its name.
func openTUN(name string) (*os.File, error) {
	req, err := unix.NewIfreq(name)
	if err != nil {
		return nil, err
	}
	const path = "/dev/net/tun"
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	req.SetUint16(unix.IFF_TUN | unix.IFF_TUN_EXCL | unix.IFF_NO_PI | unix.IFF_VNET_HDR)
	err = unix.IoctlIfreq(fd, unix.TUNSETIFF, req)
	if err == nil {
		err = unix.IoctlSetInt(fd, unix.TUNSETOWNER, 0)
	}
	if err == nil {
		err = unix.IoctlSetInt(fd, unix.TUNSETGROUP, 0)
	}
	if err == nil {
		err = unix.SetNonblock(fd, true)
	}
	if err != nil {
		return nil, errors.Join(&os.PathError{Op: "create TUN", Path: path, Err: err}, unix.Close(fd))
	}
	return os.NewFile(uintptr(fd), path), nil
}

func checkTUNAccess() error {
	// A runtime can allow TUNGETFEATURES but deny creation, or vice versa.
	// An unnamed exclusive TUN stays down and disappears on close.
	tun, err := openTUN("")
	if err != nil {
		return err
	}
	return tun.Close()
}

func checkUserspaceDriver(kind string) (os.FileInfo, error) {
	binary, err := userspaceExecutable(kind)
	if err != nil {
		return nil, err
	}
	return binary, checkTUNAccess()
}

// A family lookup requests the kernel module and reports which AmneziaWG
// attributes it supports. The high-level genetlink client omits MaxAttr.
func kernelFamily(ctx context.Context, kind string) (uint32, uint32, error) {
	req := nl.NewNetlinkRequest(nl.GENL_ID_CTRL, 0)
	req.AddData(&nl.Genlmsg{Command: nl.GENL_CTRL_CMD_GETFAMILY, Version: nl.GENL_CTRL_VERSION})
	req.AddData(nl.NewRtAttr(nl.GENL_CTRL_ATTR_FAMILY_NAME, nl.ZeroTerminated(kind)))
	replies, err := netlinkctx.Execute(ctx, req, unix.NETLINK_GENERIC, nl.GENL_ID_CTRL)
	if err != nil {
		return 0, 0, err
	}
	return decodeKernelFamily(replies)
}

func decodeKernelFamily(replies [][]byte) (version, maxAttr uint32, err error) {
	if len(replies) != 1 || len(replies[0]) < nl.SizeofGenlmsg {
		return 0, 0, errors.New("invalid generic netlink family response")
	}
	attrs, err := nl.ParseRouteAttr(replies[0][nl.SizeofGenlmsg:])
	if err != nil {
		return 0, 0, err
	}
	var haveVersion, haveMaxAttr bool
	for _, attr := range attrs {
		if attr.Attr.Type != nl.GENL_CTRL_ATTR_VERSION && attr.Attr.Type != nl.GENL_CTRL_ATTR_MAXATTR {
			continue
		}
		if len(attr.Value) != 4 {
			return 0, 0, errors.New("invalid generic netlink family attribute")
		}
		if attr.Attr.Type == nl.GENL_CTRL_ATTR_VERSION {
			version, haveVersion = nl.NativeEndian().Uint32(attr.Value), true
		} else {
			maxAttr, haveMaxAttr = nl.NativeEndian().Uint32(attr.Value), true
		}
	}
	if !haveVersion || !haveMaxAttr {
		return 0, 0, errors.New("incomplete generic netlink family response")
	}
	return version, maxAttr, nil
}

// Generic netlink reports a missing family with ENOENT. Creating a
// link of an unsupported kind reports EOPNOTSUPP.
func kernelDriverUnavailable(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EOPNOTSUPP)
}

func newLinkDriver(ctx context.Context, kind string, settings *vpn.AmneziaSettings) (*restartDriver, error) {
	if !vpn.ValidKind(kind) {
		return nil, errors.New("unsupported tunnel kind")
	}
	version, maxAttr, kernelErr := kernelFamily(ctx, kind)
	if kernelErr == nil {
		if settings != nil {
			if kind != vpn.AmneziaWG {
				return nil, errors.New("AmneziaWG settings require an amneziawg interface")
			}
			if err := vpn.CheckNewKernelAmnezia(*settings, version, maxAttr); err != nil {
				return nil, err
			}
		}
		return &restartDriver{kind: kind}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !kernelDriverUnavailable(kernelErr) {
		return nil, kernelErr
	}
	binary, err := checkUserspaceDriver(kind)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("check userspace %s driver: %w", kind, err), fmt.Errorf("check kernel %s driver: %w", kind, kernelErr))
	}
	return &restartDriver{kind: kind, executable: binary}, nil
}

func (m *Manager) checkReplacementDriver(ctx context.Context, r *state.HookRecord, settings *vpn.AmneziaSettings) (*restartDriver, error) {
	kind := recordedKind(r)
	daemon := m.generation(r.Name).runtime.daemon
	if daemon == nil {
		// The serving kernel link keeps its module loaded.
		return &restartDriver{kind: kind}, m.checkAmnezia(ctx, r.Name, settings)
	}
	driver, err := newLinkDriver(ctx, kind, settings)
	if err != nil {
		return nil, err
	}
	if driver.executable == nil {
		return driver, nil
	}
	if running, err := daemon.RunningExecutable(); err == nil && os.SameFile(running, driver.executable) {
		return driver, m.checkAmnezia(ctx, r.Name, settings)
	}
	// Check a replacement daemon's capabilities on a disposable TUN
	// while the old one still serves.
	return driver, driver.probeReplacement(ctx, m.cleanupContext, replacementProbeName(socketID(r.Owner, r.Name)), settings)
}

func (d *restartDriver) probeReplacement(ctx, cleanupCtx context.Context, name string, settings *vpn.AmneziaSettings) (err error) {
	// A changed executable needs the probe socket now, before any down
	// hook or normal teardown can reclaim a previous probe's aliases.
	if err := supervisor.Recover(name, d.kind, name); err != nil {
		return err
	}
	process, err := d.createUserspace(ctx, name, name, 0, nil)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, process.Stop(cleanupCtx)) }()
	if settings == nil {
		return nil
	}
	device, err := process.Control().Open(ctx, name)
	if err != nil {
		return err
	}
	defer device.Release()
	return device.ProbeAmnezia(*settings)
}

// LinkAdd also performs a separate, uncancellable name lookup. The manager
// verifies the generation itself after the creation acknowledgement.
func addKernelLink(ctx context.Context, name, kind string, group uint32) error {
	req := nl.NewNetlinkRequest(unix.RTM_NEWLINK, unix.NLM_F_CREATE|unix.NLM_F_EXCL|unix.NLM_F_ACK)
	req.AddData(nl.NewIfInfomsg(unix.AF_UNSPEC))
	req.AddData(nl.NewRtAttr(unix.IFLA_IFNAME, nl.ZeroTerminated(name)))
	req.AddData(nl.NewRtAttr(unix.IFLA_GROUP, nl.Uint32Attr(group)))
	info := nl.NewRtAttr(unix.IFLA_LINKINFO, nil)
	info.AddRtAttr(nl.IFLA_INFO_KIND, nl.NonZeroTerminated(kind))
	req.AddData(info)
	_, err := netlinkctx.Execute(ctx, req, unix.NETLINK_ROUTE, 0)
	return err
}

func create(ctx context.Context, name, kind, control string, group uint32, driver *restartDriver, crashes chan<- error) (*supervisor.Process, error) {
	if driver != nil && driver.executable != nil {
		return driver.createUserspace(ctx, name, control, group, crashes)
	}
	err := addKernelLink(ctx, name, kind, group)
	if errors.Is(err, unix.EEXIST) {
		return nil, ErrLinkExists
	}
	if driver != nil || !kernelDriverUnavailable(err) {
		return nil, err
	}
	return (&restartDriver{kind: kind}).createUserspace(ctx, name, control, group, crashes)
}

// Pin the inode before touching the TUN. Both probes and real starts execute
// the descriptor we checked, even if an upgrade replaces the path meanwhile.
func (d *restartDriver) openExecutable() (*os.File, error) {
	executable := supervisor.Executable(d.kind)
	path, err := exec.LookPath(executable)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), executable)
	if d.executable != nil {
		info, err := file.Stat()
		if err == nil {
			err = d.verifyExecutable(info)
		}
		if err != nil {
			return nil, errors.Join(err, file.Close())
		}
	}
	return file, nil
}

func (d *restartDriver) createUserspace(ctx context.Context, name, control string, group uint32, crashes chan<- error) (*supervisor.Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	binary, err := d.openExecutable()
	if err != nil {
		return nil, err
	}
	defer binary.Close()
	tun, err := openTUN(name)
	if err != nil {
		return nil, err
	}
	// The daemon inherits its own descriptor. Closing the last one removes the TUN.
	defer func() {
		if err := tun.Close(); err != nil {
			slog.Warn("close manager TUN descriptor", "interface", name, "error", err)
		}
	}()
	link, err := netlinkctx.Link(ctx, 0, name)
	if err != nil {
		return nil, err
	}
	// The open descriptor pins the exclusive TUN. Check its current
	// kernel name after resolving the index and write only by that index.
	if err := verifyTUN(tun, link, name); err != nil {
		return nil, err
	}
	req := nl.NewNetlinkRequest(unix.RTM_SETLINK, unix.NLM_F_ACK)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(link.Attrs().Index)
	req.AddData(msg)
	req.AddData(nl.NewRtAttr(unix.IFLA_GROUP, nl.Uint32Attr(group)))
	if _, err := netlinkctx.Execute(ctx, req, unix.NETLINK_ROUTE, 0); err != nil {
		return nil, err
	}
	return supervisor.Start(ctx, name, d.kind, control, tun, binary, crashes)
}

func verifyTUN(tun *os.File, link netlink.Link, name string) error {
	req, err := unix.NewIfreq("")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(int(tun.Fd()), unix.TUNGETIFF, req); err != nil {
		return err
	}
	if req.Name() != name || link.Attrs().Name != name || link.Type() != "tuntap" {
		return ErrForeignLink
	}
	return nil
}

func (m *Manager) setMTU(link *Status, mtu int) error {
	if mtu < 0 || uint64(mtu) > math.MaxUint32 {
		return fmt.Errorf("MTU %d does not fit the netlink MTU field", mtu)
	}
	return updateLink(m.sessionContext, link.Index, func(req *nl.NetlinkRequest, msg *nl.IfInfomsg) {
		req.AddData(nl.NewRtAttr(unix.IFLA_MTU, nl.Uint32Attr(uint32(mtu))))
	})
}

func (m *Manager) bringUp(link *Status) error {
	return updateLink(m.sessionContext, link.Index, func(_ *nl.NetlinkRequest, msg *nl.IfInfomsg) {
		msg.Change, msg.Flags = unix.IFF_UP, unix.IFF_UP
	})
}

func updateLink(ctx context.Context, index int, update func(*nl.NetlinkRequest, *nl.IfInfomsg)) error {
	req := nl.NewNetlinkRequest(unix.RTM_SETLINK, unix.NLM_F_ACK)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(index)
	req.AddData(msg)
	update(req, msg)
	_, err := netlinkctx.Execute(ctx, req, unix.NETLINK_ROUTE, 0)
	return err
}

func deleteLink(ctx context.Context, index int) error {
	req := nl.NewNetlinkRequest(unix.RTM_DELLINK, unix.NLM_F_ACK)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(index)
	req.AddData(msg)
	_, err := netlinkctx.Execute(ctx, req, unix.NETLINK_ROUTE, 0)
	if errors.Is(err, unix.ENODEV) {
		return nil
	}
	return err
}

// An interrupted hook may have renamed the interface. Check the recorded
// generation by index before suspending it, even if name lookup failed.
func (m *Manager) suspendGeneration(name string, record *state.HookRecord) error {
	if !m.owner.Held() {
		return fmt.Errorf("interface %s is not running under this manager", name)
	}
	expected := m.generation(name).base.kind
	tracked := m.generation(name).link
	if record == nil {
		if tracked.index == 0 || tracked.group == 0 {
			return fmt.Errorf("no tracked generation for %s", name)
		}
		record = &state.HookRecord{Name: name, Index: tracked.index, LinkGroup: tracked.group}
		if tracked.device != nil {
			expected = tracked.device.link.Kind
		}
	} else {
		namespace, err := networkNamespace()
		if err != nil {
			return err
		}
		if record.Namespace != namespace || record.Name != name {
			return fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
		expected = recordedKind(record)
	}
	daemon := m.generation(name).runtime.daemon
	inspect := func(ctx context.Context) (*Status, error) {
		current, err := lookupContext(ctx, record.Index, "")
		if err != nil || current == nil {
			return nil, err
		}
		if !current.hasRecordMarker(record) || (tracked.device != nil && current.Kind != tracked.device.linkType()) {
			return nil, fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
		kind := current.Kind
		if kind == "tuntap" {
			// A renamed TUN no longer matches the original firewall jumps.
			// Only a previously tracked index and nonzero generation marker
			// authorize DOWN without a working UAPI alias. Never use this
			// weaker test for adoption, configuration or deletion.
			if current.Name != name && daemon == nil && tracked.group != 0 &&
				tracked.index == current.Index && tracked.group == current.group && tracked.inheritedTUN {
				return current, nil
			}
			if daemon != nil {
				kind = daemon.Kind
			} else {
				kind, err = vpn.UserspaceKind(ctx, current.Name)
				if err != nil {
					return nil, err
				}
				// An interrupted hook may have replaced a control alias.
				// Without our own TUN descriptor, authenticate the inherited
				// socket before changing the link.
				if current.Name != name || record.Owner == "" || !vpn.ValidKind(expected) {
					return nil, ErrForeignLink
				}
				_, _, err = supervisor.RecoveryControl(name, expected, socketID(record.Owner, name))
				if err != nil {
					return nil, errors.Join(ErrForeignLink, err)
				}
			}
		}
		if !vpn.ValidKind(kind) || (expected != "" && kind != expected) {
			return nil, fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
		return current, nil
	}
	retirePeers := retireInterruptedPeers(record)
	link, err := inspect(m.cleanupContext)
	if err == nil && link != nil {
		if retirePeers && link.Kind == "tuntap" && daemon != nil {
			// Its private TUN descriptor owns this generation and its peer set.
			return daemon.Stop(m.cleanupContext)
		}
		if retirePeers && vpn.ValidKind(link.Kind) {
			err = vpn.ClearKernelPeers(m.cleanupContext, link.Kind, link.Index)
		}
		// Still attempt DOWN if clearing peers failed.
		if link.Up {
			err = errors.Join(err, updateLink(m.cleanupContext, link.Index, func(_ *nl.NetlinkRequest, msg *nl.IfInfomsg) {
				msg.Change = unix.IFF_UP
			}))
		}
	}
	if link != nil && link.Name != name && tracked.inheritedTUN {
		// Suspension cannot authorize any further work on the old name.
		return errors.Join(err, ErrForeignLink)
	}
	if err != nil && daemon != nil && !errors.Is(err, ErrForeignLink) {
		// Stopping our daemon releases its nonpersistent TUN.
		return errors.Join(err, daemon.Stop(m.cleanupContext))
	}
	return err
}
