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

// LiveDeviceChecks prepares the link after revocation and verifies the paths
// the driver actually retained before increasing transport padding.
type LiveDeviceChecks struct {
	BeforeDevice          func(device *Device, restart bool) error
	BeforePaddingIncrease func() error
}

// ApplySaved reconciles the complete saved snapshot. Once a backend setting
// requires a fresh link, report the restart even if the remaining updates fail.
// The peer callback guards source ownership before any write.
func ApplySaved(ctx context.Context, manager Controller, name string, settings DeviceSettings, peers []Peer, beforePeers func(ownershipMatches bool) error, checks *LiveDeviceChecks) (restart bool, err error) {
	if peers == nil {
		return false, errors.New("peers must be an array")
	}
	d, err := OpenDevice(ctx, manager, name)
	if err != nil {
		return false, err
	}
	defer d.Release()
	return d.applySaved(ctx, settings, peers, beforePeers, checks)
}

func (d *Device) applySaved(ctx context.Context, settings DeviceSettings, peers []Peer, beforePeers func(bool) error, checks *LiveDeviceChecks) (bool, error) {
	desired, err := d.preparePeers(peers, fullPeerConfig, beforePeers)
	if err != nil {
		return false, err
	}
	// Startup configures a fresh interface. As in the disposable probe,
	// a range-incompatible daemon may reject the write without affecting
	// a serving device. Live changes still require positive evidence.
	if checks == nil {
		d.control.HeaderRanges = true
	}
	cfg, restart, err := d.deviceChanges(settings, desired)
	if err == nil && checks != nil {
		err = checks.BeforeDevice(d, restart)
	}
	if err != nil {
		return restart, err
	}
	// Once planned, the restart requirement is independent of every
	// device write, endpoint resolution and cancellation that follows.
	return restart, d.configureWithPeers(ctx, cfg, peers, desired, checks)
}

func (d *Device) configureWithPeers(ctx context.Context, cfg wgtypes.Config, peers []Peer, desired *desiredPeerSet, checks *LiveDeviceChecks) error {
	var transport *wgtypes.Config
	if checks != nil && cfg.S4 != nil && *cfg.S4 > d.S4 {
		// A new endpoint can support padding that would exceed the old
		// path even at the IPv6 minimum. Move peers at the lower padding.
		// Change the key first in case a peer uses the old device key.
		transport = new(cfg)
		transport.PrivateKey, transport.ListenPort = nil, nil
		cfg = wgtypes.Config{PrivateKey: cfg.PrivateKey, ListenPort: cfg.ListenPort}
	}
	if err := d.configureDevice(ctx, cfg); err != nil {
		return err
	}
	d.control.ResolveEndpoints(ctx, peers)
	if err := ctx.Err(); err != nil {
		return err
	}
	peerErr := d.applyPeers(ctx, desired)
	if transport != nil {
		if err := checks.BeforePaddingIncrease(); err != nil {
			return errors.Join(err, peerErr)
		}
		if err := d.configureDevice(ctx, *transport); err != nil {
			return errors.Join(err, peerErr)
		}
	}
	if peerErr != nil {
		return fmt.Errorf("%w: %w", ErrPartialPeerUpdate, peerErr)
	}
	return nil
}

func (d *Device) deviceChanges(settings DeviceSettings, desired *desiredPeerSet) (cfg wgtypes.Config, restart bool, err error) {
	private, public, err := settings.validate(desired)
	if err != nil {
		return cfg, false, err
	}
	if d.PublicKey != public {
		cfg.PrivateKey = &private
	}
	if port := int(settings.ListenPort); port != d.ListenPort {
		cfg.ListenPort = &port
	}

	if d.IsAmnezia {
		awg := effective(settings.Amnezia, AmneziaSettings{})
		restart, err = d.savedAmneziaChanges(awg, &cfg)
	} else if settings.Amnezia != nil {
		return cfg, false, errPlainWireGuard
	}
	return cfg, restart, err
}

func (d *Device) configureDevice(ctx context.Context, cfg wgtypes.Config) error {
	// All fields in the zero wgtypes.Config leave the device untouched.
	if !reflect.ValueOf(cfg).IsZero() {
		if err := d.configure(cfg); err != nil {
			return fmt.Errorf("configure WireGuard device: %w", err)
		}
		// A smaller S4 may authorize a larger link MTU. Confirm the
		// effective transport before treating this as a completed write.
		if cfg.S4 != nil && *cfg.S4 != d.S4 {
			live, err := d.control.Stats(ctx, d.Name)
			if err != nil {
				return fmt.Errorf("verify transport padding: %w", err)
			}
			if live.TransportPadding != *cfg.S4 {
				return errors.New("driver did not apply the requested transport padding")
			}
		}
	}
	return nil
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

func (p *desiredPeer) matchesAccess() bool {
	return p.live != nil && p.psk == p.live.PresharedKey && p.matchesAllowedIPs(p.live.AllowedIPs)
}

func (desired *desiredPeerSet) ownershipMatches(liveCount int) bool {
	if len(desired.ordered) != liveCount {
		return false
	}
	for i := range desired.ordered {
		if !desired.ordered[i].matchesAccess() {
			return false
		}
	}
	return true
}

// MatchingPeerAccess identifies transfers already applied on this device.
// An invalid proposal cannot establish that an old grant has been replaced.
func (d *Device) MatchingPeerAccess(peers []Peer) map[wgtypes.Key]bool {
	desired, err := desiredPeers(peers, peerAccessOnly)
	if err != nil {
		return nil
	}
	d.matchLivePeers(peers, desired)
	matches := make(map[wgtypes.Key]bool)
	for key, want := range desired.byKey {
		if want.matchesAccess() {
			matches[key] = true
		}
	}
	return matches
}

// VerifyPeerAccess checks the exact grants selected for this refresh.
func (d *Device) VerifyPeerAccess(peers []Peer) error {
	desired, err := desiredPeers(peers, peerAccessOnly)
	if err != nil {
		return err
	}
	d.matchLivePeers(peers, desired)
	if !desired.ownershipMatches(len(d.Peers)) {
		return errors.New("live peer access differs from the refreshed grants")
	}
	return nil
}

// VerifyActivation checks the device after up hooks, including unfiltered
// peers. A successful write alone cannot confirm a replacement allocation.
func (d *Device) VerifyActivation(settings DeviceSettings, peers []Peer) error {
	desired, err := desiredPeers(peers, fullPeerConfig)
	if err != nil {
		return err
	}
	_, public, err := settings.validate(desired)
	if err != nil {
		return err
	}
	d.matchLivePeers(peers, desired)
	if d.PublicKey != public || d.ListenPort != int(settings.ListenPort) || !desired.ownershipMatches(len(d.Peers)) {
		return errors.New("replacement device or peer grants differ from the prepared addresses")
	}
	return nil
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

// RemovePeers accepts only identities. Unlike ApplyPeerAccess, this cannot
// change the credentials or source prefixes of a retained peer.
func (d *Device) RemovePeers(keys []wgtypes.Key) error {
	batch := make([]wgtypes.PeerConfig, len(keys))
	for i, key := range keys {
		batch[i] = wgtypes.PeerConfig{PublicKey: key, Remove: true}
	}
	return d.configurePeerBatch(batch)
}

func (d *Device) configurePeerBatch(batch []wgtypes.PeerConfig) error {
	if len(batch) == 0 {
		return nil
	}
	err := d.configure(wgtypes.Config{Peers: batch})
	if err == nil || errors.Is(err, errDeviceChanged) {
		return err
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
		if err := d.configure(wgtypes.Config{Peers: []wgtypes.PeerConfig{peer}}); err != nil {
			failures = append(failures, fmt.Errorf("configure peer %s: %w", peer.PublicKey, err))
			if errors.Is(err, errDeviceChanged) || (d.control.Userspace && !errors.Is(err, errUserspaceRejected)) {
				break
			}
		}
	}
	return errors.Join(failures...)
}

func (p *desiredPeer) accessChanges() (wgtypes.PeerConfig, bool) {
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
	return update, p.live == nil || update.PresharedKey != nil || update.ReplaceAllowedIPs
}

func (p *desiredPeer) changes(ctx context.Context) (wgtypes.PeerConfig, bool, error) {
	update, changed := p.accessChanges()
	if p.endpoint != nil {
		endpoint, err := p.endpoint.resolved.addr, p.endpoint.resolved.err
		if err != nil {
			// A retained peer can still receive access changes. A new
			// peer must wait for a usable endpoint.
			return update, p.live != nil && changed, err
		}
		if p.live == nil || !sameEndpoint(ctx, p.live.Endpoint, endpoint) {
			update.Endpoint = net.UDPAddrFromAddrPort(endpoint)
			changed = true
		}
	}
	return update, changed, nil
}

// ApplyPeerAccess publishes the saved keys and source ownership while a
// restart is blocked. A rejected live update only changes retained peers.
func (d *Device) ApplyPeerAccess(peers []Peer, beforePeers func(bool) error, retainedOnly bool) error {
	desired, err := d.preparePeers(peers, peerAccessOnly, beforePeers)
	if err != nil {
		return err
	}
	if self := desired.byKey[d.PublicKey]; self != nil && (!retainedOnly || self.live != nil) {
		return errors.New("device public key cannot be a peer")
	}
	var batch []wgtypes.PeerConfig
	for i := range desired.ordered {
		p := &desired.ordered[i]
		if retainedOnly && p.live == nil {
			continue
		}
		if update, changed := p.accessChanges(); changed {
			update.UpdateOnly = retainedOnly
			batch = append(batch, update)
		}
	}
	return d.configurePeerBatch(batch)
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
func VerifiedSources(ctx context.Context, manager Controller, name string, peers []Peer) (SourceOwners, error) {
	d, err := OpenDevice(ctx, manager, name)
	if err != nil {
		return nil, err
	}
	d.Release()
	return d.VerifiedSources(peers)
}

// ObservedAccess returns source ownership and the requested peers present
// in the same snapshot. Keep the requested grants for each present key so
// a later VerifyPeerAccess still rejects an incorrect PSK or AllowedIPs.
func (d *Device) ObservedAccess(peers []Peer) (SourceOwners, []Peer, error) {
	desired, err := desiredPeers(peers, peerAccessOnly)
	if err != nil {
		return nil, nil, err
	}
	sources, err := desired.verifiedSources(d.Peers)
	if err != nil {
		return nil, nil, err
	}
	d.matchLivePeers(peers, desired)
	present := make([]Peer, 0, len(d.Peers))
	for i := range desired.ordered {
		if desired.ordered[i].live != nil {
			present = append(present, peers[i])
		}
	}
	return sources, present, nil
}

// VerifiedSources checks peer ownership in this device snapshot.
func (d *Device) VerifiedSources(peers []Peer) (SourceOwners, error) {
	desired, err := desiredPeers(peers, peerAccessOnly)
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
