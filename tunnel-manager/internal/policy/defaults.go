package policy

import (
	"errors"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/firewall"
)

const RouteProtocol = 242

var ErrRouteConflict = errors.New("conflicting route")

// AllocationError means existing host policy leaves no room for an automatic gateway.
type AllocationError string

func (e AllocationError) Error() string { return string(e) }

const (
	ErrPriorities AllocationError = "no available routing rule priorities between host policy and the main table"
	ErrMark       AllocationError = "No firewall mark is available for automatic routing"
)

type Families struct {
	IPv4 bool `json:"ipv4,omitempty"`
	IPv6 bool `json:"ipv6,omitempty"`
}

type RoutingRule struct {
	IPv6     bool   `json:"ipv6,omitempty"`
	Priority uint32 `json:"priority"`
	Lookup   bool   `json:"lookup,omitempty"` // Otherwise suppress the main table's default.
}

// Gateway records the policy that survives link deletion. Routes and the VPN
// socket mark belong to the link and disappear with it.
type Gateway struct {
	firewall.GatewayFilter
	Families Families      `json:"families"`
	Table    uint32        `json:"table"`
	Rules    []RoutingRule `json:"rules,omitempty"`
}
