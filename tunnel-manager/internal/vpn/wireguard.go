package vpn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"slices"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
)

type Controller interface {
	WireGuardControl(string) (Control, error)
}

// ErrPartialPeerUpdate means at least one peer update failed after the
// device settings were checked. Other peers may already match the snapshot.
var ErrPartialPeerUpdate = errors.New("could not reconcile all WireGuard peers")

// ApplySaved reconciles the complete saved snapshot. A backend setting that
// requires a fresh link requests a restart after the peer updates finish. The
// first callback guards source ownership before any write. The second checks
// the proposed device settings after revoked peers have been removed.
func ApplySaved(ctx context.Context, manager Controller, name string, settings DeviceSettings, peers []Peer, beforePeers func(ownershipMatches bool) error, checkDevice func() error) (restart bool, err error) {
	if peers == nil {
		return false, errors.New("peers must be an array")
	}
	d, err := OpenDevice(manager, name)
	if err != nil {
		if validationErr := ValidatePeers(peers); validationErr != nil {
			return false, validationErr
		}
		return false, err
	}
	defer d.Release()
	desired, err := d.preparePeers(peers, fullPeerConfig, beforePeers)
	if err != nil {
		return false, err
	}
	restart, err = d.applyDevice(settings, desired, checkDevice)
	if err != nil {
		return false, err
	}
	if err := d.restoreEndpointZones(name, desired); err != nil {
		return false, err
	}
	// One DNS deadline covers every hostname in the saved snapshot.
	ctx, cancel := context.WithTimeout(ctx, endpointResolutionTimeout)
	defer cancel()
	if err := d.applyPeers(ctx, desired); err != nil {
		return restart, fmt.Errorf("%w: %w", ErrPartialPeerUpdate, err)
	}
	return restart, nil
}

func (d *Device) applyDevice(settings DeviceSettings, desired *desiredPeerSet, checkDevice func() error) (restart bool, err error) {
	private, public, err := settings.validate(desired)
	if err != nil {
		return false, err
	}
	var cfg wgtypes.Config
	if d.PublicKey != public {
		cfg.PrivateKey = &private
	}
	if port := int(settings.ListenPort); port != d.ListenPort {
		cfg.ListenPort = &port
	}

	if d.IsAmnezia {
		awg := effective(settings.Amnezia, AmneziaSettings{})
		restart, err = d.savedAmneziaChanges(awg, &cfg)
		if err != nil {
			return false, err
		}
	} else if settings.Amnezia != nil {
		return false, errPlainWireGuard
	}
	if checkDevice != nil {
		if err := checkDevice(); err != nil {
			return false, err
		}
	}
	// All fields in the zero wgtypes.Config leave the device untouched.
	if !reflect.ValueOf(cfg).IsZero() {
		if err := d.configure(cfg); err != nil {
			return false, fmt.Errorf("configure WireGuard device: %w", err)
		}
	}
	return restart, nil
}

func (d *Device) applyPeers(ctx context.Context, desired *desiredPeerSet) error {
	batch, endpointErr := desired.peerUpdates(ctx)
	return errors.Join(endpointErr, d.configurePeerBatch(batch))
}

func (desired *desiredPeerSet) peerUpdates(ctx context.Context) ([]wgtypes.PeerConfig, error) {
	var failures []error
	var batch []wgtypes.PeerConfig
	for i := range desired.ordered {
		want := &desired.ordered[i]
		update, changed, err := want.changes(ctx)
		if err != nil {
			failures = append(failures, fmt.Errorf("peer %s: %w", want.key, err))
		}
		if changed {
			batch = append(batch, update)
		}
	}
	return batch, errors.Join(failures...)
}

func (desired *desiredPeerSet) ownershipMatches(liveCount int) bool {
	if len(desired.ordered) != liveCount {
		return false
	}
	for i := range desired.ordered {
		want := &desired.ordered[i]
		if want.live == nil || want.psk != want.live.PresharedKey || !want.matchesAllowedIPs(want.live.AllowedIPs) {
			return false
		}
	}
	return true
}

func (d *Device) preparePeers(peers []Peer, scope peerScope, beforePeers func(bool) error) (*desiredPeerSet, error) {
	desired, validationErr := desiredPeers(peers, scope)
	removals := d.matchLivePeers(peers, desired)
	if beforePeers != nil {
		matches := validationErr == nil && desired.ownershipMatches(len(d.Peers))
		if err := beforePeers(matches); err != nil {
			return nil, err
		}
	}
	// A malformed retained peer cannot delay removal of a different key.
	if err := d.configurePeerBatch(removals); err != nil {
		return nil, errors.Join(validationErr, fmt.Errorf("remove WireGuard peers: %w", err))
	}
	return desired, validationErr
}

func needsExplicitAttributes(update wgtypes.PeerConfig) bool {
	return (update.Endpoint != nil && update.Endpoint.Zone != "") || slices.ContainsFunc(update.AllowedIPs, isMappedIPv6)
}

func isMappedIPv6(ip net.IPNet) bool {
	return iputil.PrefixFromIPNet(ip).Addr().Is4In6()
}

// wgctrl reads the device to select its netlink family before each write.
// Submit ordinary peer changes together to avoid a full dump per peer.
func (d *Device) configurePeerBatch(batch []wgtypes.PeerConfig) error {
	if len(batch) == 0 {
		return nil
	}
	err := d.writePeers(batch)
	if err == nil {
		return nil
	}
	if len(batch) == 1 {
		return fmt.Errorf("configure peer %s: %w", batch[0].PublicKey, err)
	}
	if d.control.Userspace && !errors.Is(err, errUserspaceRejected) {
		return err // Reconnecting once per peer cannot repair a stalled socket.
	}
	// A backend error may have applied part of the batch. These updates are
	// idempotent; retry individually so a rejected peer cannot block the rest.
	var failures []error
	for _, peer := range batch {
		if err := d.writePeers([]wgtypes.PeerConfig{peer}); err != nil {
			failures = append(failures, fmt.Errorf("configure peer %s: %w", peer.PublicKey, err))
			if d.control.Userspace && !errors.Is(err, errUserspaceRejected) {
				break
			}
		}
	}
	return errors.Join(failures...)
}

func (d *Device) writePeers(peers []wgtypes.PeerConfig) error {
	if !d.control.Userspace && slices.ContainsFunc(peers, needsExplicitAttributes) {
		return d.configureExplicitPeers(peers)
	}
	return d.configure(wgtypes.Config{Peers: peers})
}

func (p *desiredPeer) changes(ctx context.Context) (wgtypes.PeerConfig, bool, error) {
	update := wgtypes.PeerConfig{PublicKey: p.key}
	live := p.live
	if live == nil {
		live = &wgtypes.Peer{}
	}
	if live.PresharedKey != p.psk {
		update.PresharedKey = &p.psk
	}
	if !p.matchesAllowedIPs(live.AllowedIPs) {
		update.ReplaceAllowedIPs = true
		for _, prefix := range p.prefixes {
			update.AllowedIPs = append(update.AllowedIPs, iputil.IPNetFromPrefix(prefix))
		}
	}
	changed := p.live == nil || update.PresharedKey != nil || update.ReplaceAllowedIPs
	if p.endpoint != nil {
		endpoint, err := p.endpoint.endpointAddress(ctx)
		if err != nil {
			// A retained peer can still receive access changes. A new
			// peer must wait for a usable endpoint.
			return update, p.live != nil && changed, err
		}
		if !sameEndpoint(live.Endpoint, endpoint) {
			update.Endpoint = net.UDPAddrFromAddrPort(endpoint)
			changed = true
		}
	}
	return update, changed, nil
}

// ApplyPeerAccess publishes the saved keys and source ownership while a
// restart is blocked. It leaves the running device and its endpoints alone.
func (d *Device) ApplyPeerAccess(ctx context.Context, peers []Peer, beforePeers func(bool) error) error {
	desired, err := d.preparePeers(peers, peerAccessOnly, beforePeers)
	if err != nil {
		return err
	}
	if desired.byKey[d.PublicKey] != nil {
		return errors.New("device public key cannot be a peer")
	}
	return d.applyPeers(ctx, desired)
}

func (p *desiredPeer) matchesAllowedIPs(ips []net.IPNet) bool {
	if len(ips) != len(p.prefixes) {
		return false
	}
	// Most peers already have their one or two addresses in the desired order.
	if slices.EqualFunc(ips, p.prefixes, func(ip net.IPNet, prefix netip.Prefix) bool {
		return iputil.PrefixFromIPNet(ip).Masked() == prefix
	}) {
		return true
	}
	if len(ips) == 1 {
		return false
	}
	live := make([]netip.Prefix, len(ips))
	for i, ip := range ips {
		live[i] = iputil.PrefixFromIPNet(ip).Masked()
	}
	slices.SortFunc(live, netip.Prefix.Compare)
	return slices.Equal(live, p.prefixes)
}

// SourceOwners maps verified WireGuard prefixes to their authenticated peers.
type SourceOwners map[netip.Prefix]wgtypes.Key

// ForPeer decodes the peer's public key once for all of its host and site prefixes.
func (owners SourceOwners) ForPeer(public string) func(netip.Prefix) bool {
	key, err := wgtypes.ParseKey(public)
	return func(prefix netip.Prefix) bool {
		owner, ok := owners[prefix.Masked()]
		return err == nil && ok && owner == key
	}
}

// VerifiedSources checks the live cryptokey routing table after a partial apply.
// A mismatched more-specific prefix can authenticate traffic inside a wider site.
func VerifiedSources(manager Controller, name string, peers []Peer) (SourceOwners, error) {
	d, err := OpenDevice(manager, name)
	if err != nil {
		return nil, err
	}
	// Open has already read the peer snapshot into memory.
	d.Release()
	desired, err := desiredPeers(peers, fullPeerConfig)
	if err != nil {
		return nil, err
	}
	return desired.verifiedSources(d.Peers)
}

func (desired *desiredPeerSet) verifiedSources(live []wgtypes.Peer) (SourceOwners, error) {
	verified := make(SourceOwners)
	changed := make(map[netip.Prefix]bool)
	for _, p := range live {
		want := desired.byKey[p.PublicKey]
		for _, ip := range p.AllowedIPs {
			prefix := iputil.PrefixFromIPNet(ip).Masked()
			if !prefix.IsValid() {
				return nil, errors.New("invalid live WireGuard address")
			}
			if want != nil && want.psk == p.PresharedKey && desired.owners[prefix] == p.PublicKey {
				verified[prefix] = p.PublicKey
			} else {
				changed[prefix] = true
			}
		}
	}
	for prefix := range desired.owners {
		if _, ok := verified[prefix]; !ok {
			changed[prefix] = true
		}
	}
	// A changed prefix invalidates itself and every covering grant in its
	// family. Prune those grants once for all firewall and route checks.
	for prefix := range changed {
		if len(verified) == 0 {
			break
		}
		for bits := prefix.Bits(); bits >= 0; bits-- {
			delete(verified, netip.PrefixFrom(prefix.Addr(), bits).Masked())
		}
	}
	return verified, nil
}
