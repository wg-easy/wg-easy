package vpn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
)

const (
	endpointResolutionTimeout = 15 * time.Second
	endpointBatchTimeout      = time.Minute
	maxEndpointLookups        = 8
)

var (
	numericHost  = regexp.MustCompile(`(?i)^(?:[0-9]+|0x[0-9a-f]+)(?:\.(?:[0-9]+|0x[0-9a-f]+))*$`)
	hostLabel    = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	endpointZone = regexp.MustCompile(`^[a-zA-Z0-9_=+.-]+$`)
)

func validEndpointHost(host string, bracketed bool) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Is6() == bracketed && (addr.Zone() == "" || endpointZone.MatchString(addr.Zone()))
	}
	name := strings.TrimSuffix(host, ".")
	if bracketed || len(name) > 253 || numericHost.MatchString(name) {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

// SplitEndpoint validates the configured host and port without resolving DNS.
func SplitEndpoint(endpoint string) (string, uint16, error) {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", 0, err
	}
	if !validEndpointHost(host, strings.HasPrefix(endpoint, "[")) {
		return "", 0, errors.New("invalid endpoint host")
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || len(port) > 5 || n == 0 {
		return "", 0, errors.New("invalid endpoint port")
	}
	return host, uint16(n), nil
}

type endpointResolution struct {
	addr netip.AddrPort
	err  error
}

type hostAnswer struct {
	addr netip.Addr
	err  error
}

type endpointHosts map[string]*hostAnswer

type lookupIP func(context.Context, string, string) ([]netip.Addr, error)

// Resolve each distinct hostname once per snapshot, within the manager request deadline.
func lookupEndpointHosts(ctx context.Context, peers []Peer, lookup lookupIP) endpointHosts {
	ctx, cancel := context.WithTimeout(ctx, endpointBatchTimeout)
	defer cancel()
	answers := make(endpointHosts)
	slots := make(chan struct{}, maxEndpointLookups)
	var workers sync.WaitGroup
	for _, peer := range peers {
		if peer.Endpoint == nil || peer.resolved != nil {
			continue
		}
		host, _, err := SplitEndpoint(*peer.Endpoint)
		if err != nil || answers[host] != nil {
			continue
		}
		if _, err := netip.ParseAddr(host); err == nil {
			continue
		}
		answer := new(hostAnswer)
		answers[host] = answer
		slots <- struct{}{}
		workers.Go(func() {
			defer func() { <-slots }()
			query, cancel := context.WithTimeout(ctx, endpointResolutionTimeout)
			defer cancel()
			if answer.err = query.Err(); answer.err != nil {
				return
			}
			addrs, err := lookup(query, "ip", host)
			switch {
			case err != nil:
				answer.err = err
			case len(addrs) == 0:
				answer.err = &net.DNSError{Name: host, Err: "no addresses", IsNotFound: true}
			default:
				answer.addr = addrs[0]
			}
		})
	}
	workers.Wait()
	return answers
}

func (p *Peer) endpointAddress(hosts endpointHosts) (netip.AddrPort, error) {
	addr, err := resolveEndpoint(*p.Endpoint, hosts)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("resolve endpoint: %w", err)
	}
	return addr, nil
}

// ResolveEndpoints completes configured DNS lookups before sampling roaming
// peers. Retain the answer (including errors) for the matching device write.
func (c Control) ResolveEndpoints(ctx context.Context, peers []Peer, newInterface string) {
	hosts := lookupEndpointHosts(ctx, peers, lookupEndpointIP)
	for i := range peers {
		p := &peers[i]
		if p.Endpoint == nil {
			continue
		}
		if p.resolved == nil {
			addr, err := p.endpointAddress(hosts)
			p.resolved = &endpointResolution{addr, err}
		}
		if p.resolved.err == nil {
			p.resolved.err = c.CheckEndpointZone(ctx, p.resolved.addr.Addr(), newInterface)
		}
	}
}

// CheckEndpointZone checks the scope the driver will use. A cold preflight
// may supply the name of the interface that startup creates before resolving peers.
func (c Control) CheckEndpointZone(ctx context.Context, addr netip.Addr, newInterface string) error {
	zone := addr.Zone()
	// Userspace sends global IPv6 traffic using the host route, even when
	// the saved endpoint names an interface that has since disappeared.
	if zone == "" || c.Userspace && !iputil.RequiresIPv6Scope(addr) {
		return nil
	}
	// A numeric zone always selects by index, even for a numeric name.
	if _, err := strconv.ParseUint(zone, 10, 32); err == nil || zone != newInterface {
		index, err := iputil.ZoneIndex(ctx, zone)
		if err != nil {
			return fmt.Errorf("resolve endpoint: IPv6 zone %q: %w", zone, err)
		}
		if index == 0 {
			return nil
		}
	}
	if c.Userspace && c.Kind == AmneziaWG {
		return errors.New("userspace AmneziaWG cannot send to this IPv6 interface zone. Use a routable peer endpoint")
	}
	return nil
}

// ConfiguredEndpoints returns the saved peers' resolved transports. A new
// link cannot fall back to learned addresses if any resolution failed.
func ConfiguredEndpoints(peers []Peer) ([]netip.AddrPort, error) {
	var addresses []netip.AddrPort
	var failures []error
	for i := range peers {
		p := &peers[i]
		if p.Endpoint == nil {
			continue
		}
		if p.resolved == nil {
			return nil, fmt.Errorf("peer %s: missing endpoint resolution", p.PublicKey)
		}
		if err := p.resolved.err; err != nil {
			failures = append(failures, fmt.Errorf("peer %s: %w", p.PublicKey, err))
			continue
		}
		addresses = append(addresses, p.resolved.addr)
	}
	return addresses, errors.Join(failures...)
}

// LiveEndpoints predicts the endpoints of the saved peers for an update.
// Keep an existing peer's learned address when the saved endpoint is absent
// or unusable. The device write reports the failure stored on that peer.
func (c Control) LiveEndpoints(ctx context.Context, peers []Peer, live []PeerStat, checkPath func(netip.AddrPort) error) []netip.AddrPort {
	c.ResolveEndpoints(ctx, peers, "")
	learned := make(map[wgtypes.Key]netip.AddrPort, len(live))
	for _, p := range live {
		if p.Endpoint != nil {
			learned[p.PublicKey] = *p.Endpoint
		}
	}
	var endpoints []netip.AddrPort
	for i := range peers {
		p := &peers[i]
		if p.Endpoint != nil && p.resolved.err == nil {
			addr := p.resolved.addr
			err := checkPath(addr)
			if err == nil {
				endpoints = append(endpoints, addr)
				continue
			}
			p.resolved = &endpointResolution{addr, err}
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
	return endpoints
}

func resolveEndpoint(endpoint string, hosts endpointHosts) (netip.AddrPort, error) {
	host, port, err := SplitEndpoint(endpoint)
	if err != nil {
		return netip.AddrPort{}, err
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		answer := hosts[host]
		if answer == nil {
			return netip.AddrPort{}, fmt.Errorf("missing DNS result for %q", host)
		}
		if answer.err != nil {
			return netip.AddrPort{}, answer.err
		}
		addr = answer.addr
	}
	// WireGuard transports mapped endpoints over IPv4, which has no scope ID.
	return netip.AddrPortFrom(addr.Unmap(), port), nil
}

func sameEndpoint(ctx context.Context, live *net.UDPAddr, want netip.AddrPort) bool {
	if live == nil || live.Port != int(want.Port()) || !live.IP.Equal(want.Addr().AsSlice()) {
		return false
	}
	zone := want.Addr().Zone()
	if live.Zone == zone {
		return true
	}
	left, err := iputil.ZoneIndex(ctx, live.Zone)
	if err != nil {
		return false
	}
	right, err := iputil.ZoneIndex(ctx, zone)
	return err == nil && left == right
}
