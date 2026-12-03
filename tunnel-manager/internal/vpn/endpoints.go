package vpn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
)

const endpointResolutionTimeout = 15 * time.Second

func splitEndpoint(endpoint string) (string, uint16, error) {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", 0, err
	}
	if host == "" || strings.ContainsAny(host, "\x00\r\n") {
		return "", 0, errors.New("invalid endpoint host")
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return "", 0, err
	}
	if n == 0 {
		return "", 0, errors.New("endpoint port must be positive")
	}
	return host, uint16(n), nil
}

type endpointResolution struct {
	addr netip.AddrPort
	err  error
}

// CheckedEndpoint binds a restart preflight's address to the saved endpoint
// it came from. An empty Endpoint carries a learned address for route checks only.
type CheckedEndpoint struct {
	Endpoint string         `json:"endpoint"`
	Address  netip.AddrPort `json:"address"`
}

func (p *Peer) CheckedEndpoint() (CheckedEndpoint, bool) {
	if p.Endpoint == nil || p.resolved == nil || p.resolved.err != nil {
		return CheckedEndpoint{}, false
	}
	return CheckedEndpoint{*p.Endpoint, p.resolved.addr}, true
}

func (p *Peer) UseCheckedEndpoint(checked CheckedEndpoint) error {
	if p.Endpoint == nil || *p.Endpoint != checked.Endpoint || !checked.Address.IsValid() {
		return errors.New("saved endpoint differs from restart preflight")
	}
	_, port, err := splitEndpoint(*p.Endpoint)
	if err != nil || port != checked.Address.Port() {
		return errors.New("invalid checked endpoint port")
	}
	p.resolved = &endpointResolution{addr: checked.Address}
	return nil
}

func (p *Peer) endpointAddress(ctx context.Context) (netip.AddrPort, error) {
	if r := p.resolved; r != nil {
		return r.addr, r.err
	}
	addr, err := resolveEndpoint(ctx, *p.Endpoint, net.DefaultResolver.LookupNetIP)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("resolve endpoint: %w", err)
	}
	return addr, nil
}

// ProposedEndpoints predicts the endpoints of the saved peers and retains each
// DNS result for the ensuing apply. An existing peer keeps its live endpoint
// if its saved endpoint is absent or fails resolution or path validation. Errors
// are also returned because a replacement link cannot use that fallback.
func ProposedEndpoints(ctx context.Context, peers []Peer, live []PeerStat, checkPath func(netip.AddrPort) error) ([]netip.AddrPort, error) {
	ctx, cancel := context.WithTimeout(ctx, endpointResolutionTimeout)
	defer cancel()
	learned := make(map[wgtypes.Key]netip.AddrPort, len(live))
	for _, p := range live {
		if p.Endpoint != nil {
			learned[p.PublicKey] = *p.Endpoint
		}
	}
	var endpoints []netip.AddrPort
	var failures []error
	for i := range peers {
		p := &peers[i]
		if p.Endpoint != nil {
			addr, err := p.endpointAddress(ctx)
			if err == nil && checkPath != nil {
				err = checkPath(addr)
			}
			p.resolved = &endpointResolution{addr, err}
			if err == nil {
				endpoints = append(endpoints, addr)
				continue
			}
			failures = append(failures, fmt.Errorf("peer %s: %w", p.PublicKey, err))
		}
		if len(learned) == 0 {
			continue
		}
		if key, err := wgtypes.ParseKey(p.PublicKey); err == nil {
			if endpoint, ok := learned[key]; ok {
				endpoints = append(endpoints, endpoint)
			}
		}
	}
	return endpoints, errors.Join(failures...)
}

// Take the resolver's first address, as wg(8) does for a dual-stack host.
func resolveEndpoint(ctx context.Context, endpoint string, lookup func(context.Context, string, string) ([]netip.Addr, error)) (netip.AddrPort, error) {
	host, port, err := splitEndpoint(endpoint)
	if err != nil {
		return netip.AddrPort{}, err
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		addrs, err := lookup(ctx, "ip", host)
		if err != nil {
			return netip.AddrPort{}, err
		}
		if len(addrs) == 0 {
			return netip.AddrPort{}, &net.DNSError{Name: host, Err: "no addresses", IsNotFound: true}
		}
		addr = addrs[0]
	}
	if _, err := iputil.ZoneIndex(addr.Zone()); err != nil {
		return netip.AddrPort{}, fmt.Errorf("IPv6 zone %q: %w", addr.Zone(), err)
	}
	// WireGuard transports mapped endpoints over IPv4, which has no scope ID.
	return netip.AddrPortFrom(addr.Unmap(), port), nil
}

func sameEndpoint(live *net.UDPAddr, want netip.AddrPort) bool {
	if live == nil || live.Port != int(want.Port()) || !live.IP.Equal(want.Addr().AsSlice()) {
		return false
	}
	zone := want.Addr().Zone()
	if live.Zone == zone {
		return true
	}
	left, err := iputil.ZoneIndex(live.Zone)
	if err != nil {
		return false
	}
	right, err := iputil.ZoneIndex(zone)
	return err == nil && left == right
}
