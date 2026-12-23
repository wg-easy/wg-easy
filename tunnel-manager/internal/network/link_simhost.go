//go:build simhost

package network

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"syscall"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/supervisor"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func networkNamespace() (string, error) { return "simulated", nil }

func newLinkGroup() uint32 { return simhost.NextGroup() }

func lookupContext(ctx context.Context, index int, name string) (*Status, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := simhost.Fault("lookup"); err != nil {
		return nil, err
	}
	if index != 0 {
		if err := simhost.Fault("lookup-index"); err != nil {
			return nil, err
		}
	}
	l, err := simhost.Read()
	if err != nil || l == nil || (index != 0 && l.Index != index) || (index == 0 && l.Device.Name != name) {
		return nil, err
	}
	kind := l.Protocol
	if l.Device.Type == wgtypes.Userspace {
		kind = "tuntap"
	}
	return &Status{Name: l.Device.Name, Kind: kind, Index: l.Index, group: l.Group, Up: l.Up, MTU: l.MTU}, nil
}

func CheckListenPort(name string, port uint16) error {
	if err := simhost.Fault("probe"); err != nil {
		return err
	}
	l, err := simhost.Read()
	if err == nil {
		err = simhost.Binding(int(port))
	}
	if err == nil && l != nil && (l.Up || l.Device.Type == wgtypes.Userspace) && l.Device.ListenPort == int(port) {
		err = syscall.EADDRINUSE
	}
	if err != nil {
		return fmt.Errorf("check listen port for %s: %w", name, err)
	}
	return nil
}

func create(ctx context.Context, name, kind, control string, group uint32, driver *restartDriver, _ chan<- error) (*supervisor.Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if driver == nil {
		var err error
		driver, err = newLinkDriver(ctx, kind, nil)
		if err != nil {
			return nil, err
		}
	}
	ns, _ := networkNamespace()
	l := simhost.Link{MTU: 1420, Namespace: ns, Index: int(group) + 1, Group: group, Protocol: kind, Device: wgtypes.Device{Name: name, Type: wgtypes.LinuxKernel}}
	if kind == vpn.AmneziaWG {
		l.Device.IsAmnezia, l.Device.AmneziaVersion = true, wgtypes.AWG31
	}
	if driver.executable != nil {
		if err := driver.checkExecutable(); err != nil {
			return nil, err
		}
		l.Device.Type = wgtypes.Userspace
		return supervisor.StartSimulated(&l, control, driver.executable)
	}
	return nil, l.Create()
}

func deleteLink(ctx context.Context, index int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := linkAt(index); err != nil {
		return err
	}
	return simhost.Remove()
}

func linkAt(index int) (*simhost.Link, error) {
	l, err := simhost.Read()
	if err != nil {
		return nil, err
	}
	if l == nil || l.Index != index {
		return nil, ErrForeignLink
	}
	return l, nil
}

func (*Manager) bringUp(s *Status) error {
	l, err := linkAt(s.Index)
	if err != nil {
		return err
	}
	l.Up = true
	if l.Device.Type == wgtypes.Userspace {
		return l.Write()
	}
	return l.Bind("raise")
}

func (m *Manager) suspendGeneration(name string, r *state.HookRecord) error {
	status, err := m.status(m.cleanupContext, name, r)
	if err != nil || status == nil {
		return err
	}
	if !status.Owned || r != nil && !status.hasRecordMarker(r) {
		return ErrForeignLink
	}
	l, err := linkAt(status.Index)
	if err != nil {
		return err
	}
	if retireInterruptedPeers(r) {
		if daemon := m.generation(name).runtime.daemon; daemon != nil {
			return daemon.Stop(m.cleanupContext)
		}
		if l.Device.Type == wgtypes.LinuxKernel {
			l.Device.Peers = nil
		}
	}
	l.Up = false
	return l.Write()
}

func ensureAddress(ctx context.Context, index int, p netip.Prefix) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l, err := linkAt(index)
	if err != nil {
		return err
	}
	if slices.Contains(l.Addresses, p) {
		return nil
	}
	l.Addresses = append(l.Addresses, p)
	return simhost.Effect("address", p.String(), l.Write)
}

func verifyGateways(ctx context.Context, index int, p []netip.Prefix) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := simhost.Fault("read-addresses"); err != nil {
		return err
	}
	l, err := linkAt(index)
	if err != nil {
		return err
	}
	for _, prefix := range p {
		if !slices.Contains(l.Addresses, prefix) {
			return errMissingGateway
		}
	}
	return nil
}

func (*Manager) checkReplacementDriver(ctx context.Context, r *state.HookRecord, _ *vpn.AmneziaSettings) (*restartDriver, error) {
	return newLinkDriver(ctx, recordedKind(r), nil)
}

func userspaceExecutable(string) (os.FileInfo, error) { return simhost.Executable() }
func checkTUNAccess() error                           { return simhost.Fault("tun") }

func newLinkDriver(ctx context.Context, kind string, _ *vpn.AmneziaSettings) (*restartDriver, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	driver := &restartDriver{kind: kind}
	userspace, err := simhost.Userspace()
	if err != nil || !userspace {
		return driver, err
	}
	if driver.executable, err = userspaceExecutable(kind); err != nil {
		return nil, err
	}
	if err := checkTUNAccess(); err != nil {
		return nil, err
	}
	return driver, simhost.ProbeExecutable()
}

func (*Manager) observePoolBroadcast(string, []netip.Prefix) func() { return func() {} }
func (*Manager) watchHookRoutes(string) func()                      { return func() {} }
func readDisableIPv6(name string) (string, error)                   { return simhost.DisableIPv6(name) }
func (p *routePlan) syncRoutes(link *linkBatch, _ routeState, desired routeState, _ routeEndpoints) (error, error) {
	if err := link.ctx.Err(); err != nil {
		return nil, err
	}
	if err := simhost.Fault("read-routes"); err != nil {
		return nil, err
	}
	if err := p.checkNumericDefaults(link.ctx, 0); err != nil {
		return nil, err
	}
	// Defaults installed through the tunnel disappear with that link.
	// An operator's default belongs to a different device and survives.
	l, err := linkAt(link.index)
	if err != nil {
		return nil, err
	}
	for _, prefix := range []netip.Prefix{defaultIPv4, defaultIPv6} {
		table, installed := l.Defaults[prefix]
		if installed && !desired[routeTable{table, prefix.Addr().Is6()}][prefix] {
			if err := link.ctx.Err(); err != nil {
				return nil, err
			}
			delete(l.Defaults, prefix)
			if err := simhost.Effect("remove-default", prefix.String()+" "+strconv.Itoa(int(table)), l.Write); err != nil {
				return nil, err
			}
		}
	}
	for _, table := range desired.sortedTables() {
		prefix := table.defaultPrefix()
		if !desired[table][prefix] {
			continue
		}
		if err := link.ctx.Err(); err != nil {
			return nil, err
		}
		if err := l.AddDefault(prefix, table.id); err != nil {
			return nil, err
		}
	}
	return simhost.Fault("pending-route"), nil
}
func (*Manager) filterServingRoutes(*routePlan, *state.HookRecord, vpn.SourceOwners) error {
	return simhost.Fault("read-routes")
}

// A metric-zero default on the operator's uplink survives tunnel removal.
// The production admission check decides whether this blocks the proposal.
func (t routeTable) read(ctx context.Context, _ int, _ bool) (routeSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, err := simhost.DefaultTable()
	if err != nil || id == 0 || t.ipv6 || id != t.id {
		return nil, err
	}
	return routeSnapshot{defaultIPv4: {{metric: 0, offTunnel: true}}}, nil
}

func nexthopsRemovedWithLink(context.Context, int) (map[uint32]bool, error) { return nil, nil }

func (*routePlan) checkLearnedSites(context.Context, int, routeEndpoints, hookRouteChanges) error {
	return nil
}
func (paths routeEndpoints) checkPoolEndpoint(ctx context.Context, index int, addresses []netip.Prefix, ep netip.AddrPort) error {
	paths.endpoints = []netip.AddrPort{ep}
	return paths.checkStartedPools(ctx, index, addresses)
}

func (*Manager) setMTU(link *Status, mtu int) error {
	l, err := linkAt(link.Index)
	if err != nil {
		return err
	}
	if err := simhost.Fault("mtu"); err != nil {
		return err
	}
	l.MTU = mtu
	return simhost.Effect("mtu", strconv.Itoa(mtu), l.Write)
}
