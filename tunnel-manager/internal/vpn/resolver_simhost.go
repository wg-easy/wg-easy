//go:build simhost

package vpn

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

// Only the fixture hostname is simulated. Let the usual resolver handle
// local names in existing tests. No lookup result is cached here.
func lookupEndpointIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	if host != "peer.test" {
		return net.DefaultResolver.LookupNetIP(ctx, network, host)
	}
	data, err := os.ReadFile(filepath.Join(simhost.Dir, "dns"))
	if err != nil {
		return nil, err
	}
	address := strings.TrimSpace(string(data))
	if address == "" {
		return nil, &net.DNSError{Name: host, Err: "no such host", IsNotFound: true}
	}
	ip, err := netip.ParseAddr(address)
	if err != nil {
		return nil, err
	}
	return []netip.Addr{ip}, nil
}
