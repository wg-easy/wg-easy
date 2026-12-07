package vpn

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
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

const ipv4Component = `(?:[0-9]+|0[xX][[:xdigit:]]+)`

var numericIPv4Host = regexp.MustCompile("^" + ipv4Component + `(?:\.` + ipv4Component + `)*$`)
var endpointZone = regexp.MustCompile(`^[a-zA-Z0-9_=+.-]+$`)

// wg(8) used libc's inet_aton for numeric IPv4 hosts. Each component
// uses C integer notation, and the final one fills the remaining bytes.
func parseSavedIPv4(host string) (netip.Addr, error) {
	parts := strings.SplitN(host, ".", 5)
	if len(parts) > 4 {
		return netip.Addr{}, errors.New("too many IPv4 components")
	}
	var packed uint32
	for i, part := range parts {
		bits := 8
		if i == len(parts)-1 {
			bits = (4 - i) * 8
		}
		n, err := strconv.ParseUint(part, 0, bits)
		if err != nil {
			return netip.Addr{}, err
		}
		packed = packed<<bits | uint32(n)
	}
	var addr [4]byte
	binary.BigEndian.PutUint32(addr[:], packed)
	return netip.AddrFrom4(addr), nil
}

func splitEndpoint(endpoint string) (string, uint16, error) {
	if strings.ContainsFunc(endpoint, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", 0, errors.New("invalid endpoint")
	}
	endpoint, _, _ = strings.Cut(endpoint, "#")
	endpoint = strings.ReplaceAll(endpoint, " ", "")
	// wg(8) took the final colon as the port separator even for bare IPv6.
	separator := strings.LastIndexByte(endpoint, ':')
	if separator <= 0 {
		return "", 0, errors.New("invalid endpoint")
	}
	host, port := endpoint[:separator], endpoint[separator+1:]
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if host == "" || strings.ContainsAny(host, "[]") {
		return "", 0, errors.New("invalid endpoint host")
	}
	if strings.Contains(host, ":") {
		addr, err := netip.ParseAddr(host)
		if err != nil || (addr.Zone() != "" && !endpointZone.MatchString(addr.Zone())) {
			return "", 0, errors.New("invalid IPv6 endpoint host")
		}
	} else if numericIPv4Host.MatchString(host) {
		addr, err := parseSavedIPv4(host)
		// An alphanumeric name outside the IPv4 range can be a DNS alias.
		if err == nil {
			host = addr.String()
		} else if !strings.ContainsAny(host, "xX") {
			return "", 0, fmt.Errorf("invalid IPv4 endpoint host: %w", err)
		}
	}
	// Legacy wg(8) configurations can name a UDP service from /etc/services.
	n, err := net.LookupPort("udp", port)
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

type hostAnswer struct {
	addr netip.Addr
	err  error
}

type endpointHosts map[string]*hostAnswer

func endpointRetries() (int, error) {
	value, set := os.LookupEnv("WG_ENDPOINT_RESOLUTION_RETRIES")
	switch {
	case !set:
		return 15, nil
	case value == "infinity":
		return -1, nil
	case value == "":
		return 0, nil
	}
	n, err := strconv.ParseInt(strings.TrimLeft(value, " \t\r\n\v\f"), 10, 32)
	if err != nil || n < 0 {
		return 0, errors.New("WG_ENDPOINT_RESOLUTION_RETRIES must be a nonnegative integer or infinity")
	}
	return int(n), nil
}

type lookupIP func(context.Context, string, string) ([]netip.Addr, error)

func lookupEndpointHost(ctx context.Context, host string, retries int, lookup lookupIP) hostAnswer {
	for delay := time.Second; ; delay = min(20*time.Second, delay*6/5) {
		if err := ctx.Err(); err != nil {
			return hostAnswer{err: err}
		}
		addrs, err := lookup(ctx, "ip", host)
		if err == nil {
			if len(addrs) == 0 {
				return hostAnswer{err: &net.DNSError{Name: host, Err: "no addresses", IsNotFound: true}}
			}
			// Take the resolver's first address, as wg(8) does.
			return hostAnswer{addr: addrs[0]}
		}
		dnsErr, ok := errors.AsType[*net.DNSError](err)
		if retries == 0 || !ok || dnsErr.IsNotFound || !dnsErr.Temporary() {
			return hostAnswer{err: err}
		}
		if retries > 0 {
			retries--
		}
		select {
		case <-ctx.Done():
			return hostAnswer{err: errors.Join(err, ctx.Err())}
		case <-time.After(delay):
		}
	}
}

// Share the DNS budget among distinct hosts in saved order. This leaves time
// for peer reconciliation and restart checks within the five-minute manager RPC.
func lookupEndpointHosts(ctx context.Context, peers []Peer, lookup lookupIP) endpointHosts {
	answers := make(endpointHosts)
	var pending []string
	for _, p := range peers {
		if p.Endpoint == nil || p.resolved != nil {
			continue
		}
		host, _, err := splitEndpoint(*p.Endpoint)
		if err != nil || answers[host] != nil {
			continue
		}
		if _, err := netip.ParseAddr(host); err == nil {
			continue
		}
		answers[host] = new(hostAnswer)
		pending = append(pending, host)
	}
	if len(pending) == 0 {
		return answers
	}
	retries, err := endpointRetries()
	if err != nil {
		for _, answer := range answers {
			answer.err = err
		}
		return answers
	}
	deadline := time.Now().Add(endpointBatchTimeout)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var workers sync.WaitGroup
	slots := make(chan struct{}, maxEndpointLookups)
	for i, host := range pending {
		answer := answers[host]
		slots <- struct{}{}
		if answer.err = ctx.Err(); answer.err != nil {
			<-slots
			continue
		}
		// Reserve a window for hosts still waiting behind slow lookups.
		waves := (len(pending) - i + maxEndpointLookups - 1) / maxEndpointLookups
		window := min(endpointResolutionTimeout, time.Until(deadline)/time.Duration(waves))
		workers.Go(func() {
			defer func() { <-slots }()
			query, cancel := context.WithTimeout(ctx, window)
			defer cancel()
			*answer = lookupEndpointHost(query, host, retries, lookup)
		})
	}
	workers.Wait()
	return answers
}

func (p *Peer) endpointAddress(hosts endpointHosts) (netip.AddrPort, error) {
	if r := p.resolved; r != nil {
		return r.addr, r.err
	}
	addr, err := resolveEndpoint(*p.Endpoint, hosts)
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
	hosts := lookupEndpointHosts(ctx, peers, net.DefaultResolver.LookupNetIP)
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
			addr, err := p.endpointAddress(hosts)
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

func resolveEndpoint(endpoint string, hosts endpointHosts) (netip.AddrPort, error) {
	host, port, err := splitEndpoint(endpoint)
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
