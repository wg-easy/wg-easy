package network

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/linktag"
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

// Keep the volume and interface hash from socketID in a separate probe name.
// The daemon needs a public socket even for an unconfigured probe TUN.
func replacementProbeName(control string) string {
	return "wgp" + strings.TrimPrefix(control, "wgt")
}

func recoverSockets(name, control string) error {
	return visitSocketNames(name, control, supervisor.Recover)
}

func checkSocketSlots(name, owner string, serving vpn.Control) error {
	return visitSocketNames(name, socketID(owner, name), func(name, kind, control string) error {
		return supervisor.CheckRecovery(name, kind, control, serving)
	})
}

func visitSocketNames(name, control string, visit func(name, kind, control string) error) error {
	probe := replacementProbeName(control)
	for _, backend := range []string{vpn.WireGuard, vpn.AmneziaWG} {
		if err := visit(name, backend, control); err != nil {
			return err
		}
		if err := visit(probe, backend, probe); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) checkSocketPublication(r *state.HookRecord, d *restartDriver, serving bool) error {
	control := socketID(r.Owner, r.Name)
	if !serving {
		// Startup recovers private names on both backends before creating a link.
		if err := recoverSockets(r.Name, control); err != nil {
			return err
		}
	}
	if d.executable == nil {
		return nil
	}
	if serving {
		if err := supervisor.CheckPublicHandoff(r.Name, d.kind, control, m.generation(r.Name).runtime.daemon); err != nil {
			return err
		}
		probe := replacementProbeName(control)
		if err := supervisor.Recover(probe, d.kind, probe); err != nil {
			return err
		}
		return supervisor.CheckSocketPublication(probe, d.kind, probe, true)
	}
	return supervisor.CheckSocketPublication(r.Name, d.kind, control, false)
}

func checkAlternateNames() error {
	// With no properties to set this is a capability check on loopback.
	// Older kernels can still remove a userspace TUN by closing its fd.
	probe := nl.NewNetlinkRequest(unix.RTM_NEWLINKPROP, unix.NLM_F_ACK)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = 1 // LOOPBACK_IFINDEX
	probe.AddData(msg)
	if _, err := probe.Execute(unix.NETLINK_ROUTE, 0); err != nil {
		return fmt.Errorf("check support for interface alternate names: %w", err)
	}
	return nil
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

func newLinkDriver(kind string, settings *vpn.AmneziaSettings) (*restartDriver, error) {
	if !vpn.ValidKind(kind) {
		return nil, errors.New("unsupported tunnel kind")
	}
	kernelErr := checkAlternateNames()
	if kernelErr == nil {
		// Looking up the named family also requests an available kernel module.
		var family *netlink.GenlFamily
		family, kernelErr = netlink.GenlFamilyGet(kind)
		if kernelErr == nil {
			if settings != nil {
				if kind != vpn.AmneziaWG {
					return nil, errors.New("AmneziaWG settings require an amneziawg interface")
				}
				if err := vpn.CheckNewKernelAmnezia(*settings, family.Version, family.MaxAttr); err != nil {
					return nil, err
				}
			}
			return &restartDriver{kind: kind}, nil
		}
	} else if !errors.Is(kernelErr, unix.EOPNOTSUPP) {
		return nil, kernelErr
	}
	binary, err := checkUserspaceDriver(kind)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("check userspace %s driver: %w", kind, err), fmt.Errorf("check kernel %s driver: %w", kind, kernelErr))
	}
	return &restartDriver{kind: kind, executable: binary}, nil
}

func (d *restartDriver) checkExecutable() error {
	binary, err := userspaceExecutable(d.kind)
	if err != nil {
		return err
	}
	if !os.SameFile(binary, d.executable) || binary.Size() != d.executable.Size() || !binary.ModTime().Equal(d.executable.ModTime()) {
		return fmt.Errorf("userspace %s executable changed after restart preflight", d.kind)
	}
	return nil
}

func (d *restartDriver) recheck(settings *vpn.AmneziaSettings) error {
	if d.executable != nil {
		if err := d.checkExecutable(); err != nil {
			return err
		}
		return checkTUNAccess()
	}
	driver, err := newLinkDriver(d.kind, settings)
	if err != nil {
		return err
	}
	if driver.executable != nil {
		return fmt.Errorf("kernel %s driver unavailable after restart preflight", d.kind)
	}
	return nil
}

func (m *Manager) checkReplacementDriver(ctx context.Context, r *state.HookRecord, settings *vpn.AmneziaSettings) (*restartDriver, error) {
	kind := recordedKind(r)
	daemon := m.generation(r.Name).runtime.daemon
	if daemon == nil {
		// The serving kernel link keeps its module loaded.
		return &restartDriver{kind: kind}, m.checkAmnezia(ctx, r.Name, settings)
	}
	driver, err := newLinkDriver(kind, settings)
	if err != nil {
		return nil, err
	}
	if driver.executable == nil {
		return driver, nil
	}
	if running, err := daemon.RunningExecutable(); err == nil && os.SameFile(running, driver.executable) {
		return driver, m.checkAmnezia(ctx, r.Name, settings)
	}
	// A changed executable can speak a different packet grammar. Probe the
	// candidate on a separate, unconfigured, fd-owned TUN while the old one serves.
	return driver, probeUserspaceReplacement(ctx, m.cleanupContext, replacementProbeName(socketID(r.Owner, r.Name)), kind, settings)
}

func probeUserspaceReplacement(ctx, cleanupCtx context.Context, name, kind string, settings *vpn.AmneziaSettings) (err error) {
	process, err := createUserspace(ctx, name, kind, name, 0, nil)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, process.Stop(cleanupCtx)) }()
	if settings == nil {
		return nil
	}
	d, err := process.Control().Open(ctx, name)
	if err != nil {
		return err
	}
	defer d.Release()
	return d.ProbeAmnezia(*settings)
}

func create(ctx context.Context, name, kind, control string, group uint32, driver *restartDriver, crashes chan<- error) (*supervisor.Process, error) {
	if driver != nil && driver.executable != nil {
		if err := driver.checkExecutable(); err != nil {
			return nil, err
		}
		return createUserspace(ctx, name, kind, control, group, crashes)
	}
	probeErr := checkAlternateNames()
	if probeErr == nil {
		attrs := netlink.NewLinkAttrs()
		attrs.Name, attrs.Group = name, group
		link := &netlink.GenericLink{LinkAttrs: attrs, LinkType: kind}
		if err := netlink.LinkAdd(link); driver != nil || !errors.Is(err, unix.EOPNOTSUPP) {
			if errors.Is(err, unix.EEXIST) {
				return nil, ErrLinkExists
			}
			return nil, err
		}
	} else if driver != nil || !errors.Is(probeErr, unix.EOPNOTSUPP) {
		return nil, probeErr
	}
	process, err := createUserspace(ctx, name, kind, control, group, crashes)
	if err != nil && errors.Is(probeErr, unix.EOPNOTSUPP) {
		return nil, fmt.Errorf("kernel lacks interface alternate names; userspace tunnel needs /dev/net/tun: %w", err)
	}
	return process, err
}

func createUserspace(ctx context.Context, name, kind, control string, group uint32, crashes chan<- error) (*supervisor.Process, error) {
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
	link, err := netlink.LinkByName(name)
	if err != nil {
		return nil, err
	}
	if err := netlink.LinkSetGroup(link, int(group)); err != nil {
		return nil, err
	}
	return supervisor.Start(ctx, name, kind, control, tun, crashes)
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
	err := changeTaggedLink(link, inspect, unix.RTM_SETLINK, update, false)
	if errors.Is(err, unix.EOPNOTSUPP) && m.generation(link.Name).runtime.daemon != nil {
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
	return changeTaggedLink(candidate, inspect, unix.RTM_DELLINK, nil, false)
}

// Kernel backends support alternate names. Recheck the generation after
// tagging and select only the tag for the final DOWN or DELETE operation.
func changeTaggedLink(candidate *Status, inspect func() (*Status, error), op int, update func(*nl.NetlinkRequest, *nl.IfInfomsg), clearPeers bool) (err error) {
	name := candidate.Name
	var index int
	if op == unix.RTM_SETLINK {
		index = candidate.Index // Follow the tracked link across a concurrent rename.
	}
	tag, err := linktag.Attach(index, name)
	if err != nil {
		current, inspectErr := inspect()
		if inspectErr != nil || current == nil {
			return inspectErr
		}
		return fmt.Errorf("mark interface %s: %w", name, err)
	}
	deleted := false
	defer func() {
		if !deleted {
			if cleanup := linktag.Remove(tag); cleanup != nil {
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
	if clearPeers {
		// Retire peer access even if the interrupted hook later changes link flags.
		// Still attempt DOWN if the device rejects the peer update.
		clearErr := vpn.ClearTaggedKernelPeers(checked.Kind, tag)
		defer func() { err = errors.Join(err, clearErr) }()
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
	inspect := func() (*Status, error) {
		current, err := lookupIndex(record.Index)
		if err != nil || current == nil {
			return nil, err
		}
		if !current.hasRecordMarker(record) || (tracked.device != nil && current.Kind != tracked.device.linkType()) {
			return nil, fmt.Errorf("%s: %w", name, ErrForeignLink)
		}
		kind := current.Kind
		if kind == "tuntap" {
			if daemon != nil {
				kind = daemon.Kind
			} else {
				kind, err = vpn.UserspaceKind(m.cleanupContext, current.Name)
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
	retirePeers := record.Phase == state.HookPreDown && !record.Filtering
	link, err := inspect()
	if err == nil && link != nil {
		if retirePeers && link.Kind == "tuntap" && daemon != nil {
			// Its private TUN descriptor owns this generation and its peer set.
			return daemon.Stop(m.cleanupContext)
		}
		clearPeers := retirePeers && vpn.ValidKind(link.Kind)
		if link.Up || clearPeers {
			err = changeTaggedLink(link, inspect, unix.RTM_SETLINK, func(_ *nl.NetlinkRequest, msg *nl.IfInfomsg) { msg.Change = unix.IFF_UP }, clearPeers)
		}
	}
	if err != nil && daemon != nil && !errors.Is(err, ErrForeignLink) {
		// Its TUN is fd-owned, including on kernels without alternate names.
		return errors.Join(err, daemon.Stop(m.cleanupContext))
	}
	return err
}
