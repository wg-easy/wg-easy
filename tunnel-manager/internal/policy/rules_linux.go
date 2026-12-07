package policy

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"slices"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Port masks from linux/fib_rules.h, absent from this version of netlink.
const (
	fraSportMask = 28
	fraDportMask = 29
)

type rule struct {
	destination               netip.Prefix
	terminal                  bool
	priority, table, protocol uint32
	mark, mask, suppress      uint32
	hasMark, invert, extra    bool
	permanent                 bool
	lookup, l3mdev            bool
	ipProtocol                uint8
	sourcePort, destPort      portSelector
	unknownSelector           bool
	unknownFlow               bool // Lookup depends on more than the observed UDP socket tuple.
}

type portSelector struct {
	low, high, mask uint16
}

func (p portSelector) matches(port uint16) bool {
	if port == 0 || p == (portSelector{}) {
		return true
	}
	if p.mask != 0 {
		return port&p.mask == p.low&p.mask
	}
	return port >= p.low && port <= p.high
}

func family(ipv6 bool) int {
	if ipv6 {
		return netlink.FAMILY_V6
	}
	return netlink.FAMILY_V4
}

func familyName(ipv6 bool) string {
	if ipv6 {
		return "IPv6"
	}
	return "IPv4"
}

func occupiedPriority(ipv6 bool, priority uint32) error {
	return fmt.Errorf("%w. %s host rule priority %d is occupied", ErrPriorities, familyName(ipv6), priority)
}

// RuleList drops unknown selectors and the rule action. Preserve their
// presence so a more specific host rule can never look like our plain lookup.
func readRules(ipv6 bool) ([]rule, error) {
	req := nl.NewNetlinkRequest(unix.RTM_GETRULE, unix.NLM_F_DUMP)
	req.AddData(nl.NewIfInfomsg(family(ipv6)))
	msgs, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWRULE)
	if err != nil {
		return nil, err
	}
	var rules []rule
	for _, data := range msgs {
		if len(data) < unix.SizeofRtMsg {
			return nil, io.ErrUnexpectedEOF
		}
		msg := nl.DeserializeRtMsg(data)
		if int(msg.Family) != family(ipv6) {
			continue
		}
		r := rule{table: uint32(msg.Table), mask: math.MaxUint32, suppress: math.MaxUint32}
		r.terminal = msg.Type == nl.FR_ACT_PROHIBIT || msg.Type == nl.FR_ACT_UNREACHABLE || msg.Type == nl.FR_ACT_BLACKHOLE
		r.lookup = msg.Type == nl.FR_ACT_TO_TBL
		r.invert = msg.Flags&netlink.FibRuleInvert != 0
		r.permanent = msg.Flags&unix.FIB_RULE_PERMANENT != 0
		r.unknownFlow = msg.Type != nl.FR_ACT_TO_TBL || msg.Src_len != 0 || msg.Tos != 0 ||
			msg.Flags&^uint32(netlink.FibRuleInvert|unix.FIB_RULE_PERMANENT) != 0
		r.unknownSelector = r.unknownFlow
		otherSelector := r.unknownFlow || msg.Dst_len != 0
		attrs, err := nl.ParseRouteAttr(data[msg.Len():])
		if err != nil {
			return nil, err
		}
		for _, attr := range attrs {
			var dest *uint32
			switch attr.Attr.Type {
			case nl.FRA_TABLE:
				dest = &r.table
			case nl.FRA_PRIORITY:
				dest = &r.priority
			case nl.FRA_SUPPRESS_PREFIXLEN:
				dest = &r.suppress
			case nl.FRA_FWMARK:
				r.hasMark = true
				dest = &r.mark
			case nl.FRA_FWMASK:
				r.hasMark = true
				dest = &r.mask
			case nl.FRA_PROTOCOL:
				if len(attr.Value) != 1 {
					return nil, io.ErrUnexpectedEOF
				}
				r.protocol = uint32(attr.Value[0])
			case nl.FRA_IP_PROTO:
				if len(attr.Value) != 1 {
					return nil, io.ErrUnexpectedEOF
				}
				r.ipProtocol = attr.Value[0]
			case nl.FRA_SUPPRESS_IFGROUP, nl.FRA_FLOW:
				// Interface-group suppression and route realms apply to the
				// lookup result, after Linux evaluates the inverted match.
				r.extra, r.unknownFlow = true, true
			case nl.FRA_L3MDEV:
				r.l3mdev = len(attr.Value) == 1 && attr.Value[0] != 0
				otherSelector, r.unknownFlow = true, true
			case nl.FRA_PAD:
			case nl.FRA_DST:
				addr, ok := netip.AddrFromSlice(attr.Value)
				if !ok || int(msg.Dst_len) > addr.BitLen() {
					return nil, io.ErrUnexpectedEOF
				}
				r.destination = netip.PrefixFrom(addr, int(msg.Dst_len))
				otherSelector = true
			case nl.FRA_SPORT_RANGE, nl.FRA_DPORT_RANGE, fraSportMask, fraDportMask:
				port := &r.sourcePort
				if attr.Attr.Type == nl.FRA_DPORT_RANGE || attr.Attr.Type == fraDportMask {
					port = &r.destPort
				}
				if attr.Attr.Type == fraSportMask || attr.Attr.Type == fraDportMask {
					if len(attr.Value) != 2 {
						return nil, io.ErrUnexpectedEOF
					}
					port.mask = nl.NativeEndian().Uint16(attr.Value)
				} else {
					if len(attr.Value) != 4 {
						return nil, io.ErrUnexpectedEOF
					}
					port.low, port.high = nl.NativeEndian().Uint16(attr.Value), nl.NativeEndian().Uint16(attr.Value[2:])
				}
				r.extra = true
			default:
				r.unknownSelector, otherSelector, r.unknownFlow = true, true, true
			}
			if dest != nil {
				if len(attr.Value) != 4 {
					return nil, io.ErrUnexpectedEOF
				}
				*dest = nl.NativeEndian().Uint32(attr.Value)
			}
		}
		r.extra = r.extra || otherSelector || r.ipProtocol != 0
		rules = append(rules, r)
	}
	return rules, nil
}

// PrefixLookups records the shortest eligible prefix for ordinary rules and
// l3mdev rules. The latter look up only the table of the socket's VRF.
type PrefixLookups struct {
	tables     map[uint32][]prefixLookup
	mark       *uint32
	sourcePort uint16
}

type prefixLookup struct {
	rule     rule
	shortest uint32
}

const maxSocketMarks = 64

// SocketMarks returns one mark for every possible combination of rule matches.
// The kernel evaluates the other selectors, rule order and route metrics for
// the actual endpoint. Bound both the search and the resulting route lookups.
// A more complex policy falls back to inspecting all candidate tables.
func SocketMarks(ipv4, ipv6 bool) ([]uint32, error) {
	var selectors []markSelector
	for _, v6 := range []bool{false, true} {
		if v6 && !ipv6 || !v6 && !ipv4 {
			continue
		}
		rules, err := readRules(v6)
		if v6 && errors.Is(err, unix.EAFNOSUPPORT) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, rule := range rules {
			// A mark-selected goto can bypass a lookup without its own selector.
			if !rule.hasMark || rule.mask == 0 || rule.ipProtocol != 0 && rule.ipProtocol != unix.IPPROTO_UDP {
				continue
			}
			selector := markSelector{rule.mark & rule.mask, rule.mask}
			if !slices.Contains(selectors, selector) {
				selectors = append(selectors, selector)
				if len(selectors) > maxSocketMarks {
					return nil, nil
				}
			}
		}
	}
	return representativeMarks(selectors), nil
}

func representativeMarks(selectors []markSelector) []uint32 {
	var marks []uint32
	seen := make(map[uint64]bool)
	nodes := 0
	var visit func(uint32, uint32) bool
	visit = func(value, fixed uint32) bool {
		nodes++
		if nodes > 4096 {
			return false
		}
		var matches uint64
		var remaining uint32
		for i, selector := range selectors {
			if (selector.value^value)&selector.mask&fixed != 0 {
				continue
			}
			if undecided := selector.mask &^ fixed; undecided != 0 {
				remaining |= undecided
			} else {
				matches |= uint64(1) << i
			}
		}
		if remaining != 0 {
			bit := remaining & -remaining
			return visit(value, fixed|bit) && visit(value|bit, fixed|bit)
		}
		if !seen[matches] {
			seen[matches] = true
			marks = append(marks, value)
		}
		return len(marks) <= maxSocketMarks
	}
	if !visit(0, 0) {
		return nil
	}
	return marks
}

func (p PrefixLookups) Match(table uint32, bits uint8, endpoint netip.AddrPort, vrf uint32) bool {
	for _, lookup := range p.tables[table] {
		if uint32(bits) < lookup.shortest {
			continue
		}
		if (endpoint.IsValid() && lookup.rule.l3mdev && vrf != table) || !lookup.rule.canMatchUDP(p.mark, p.sourcePort, endpoint) {
			continue
		}
		return true
	}
	return false
}

// A live socket has a known mark even for a passive peer. A startup hook
// can choose any mark on a replacement. Linux inverts the entire match.
func (r rule) canMatchUDP(mark *uint32, sourcePort uint16, endpoint netip.AddrPort) bool {
	matches := (r.ipProtocol == 0 || r.ipProtocol == unix.IPPROTO_UDP) &&
		r.sourcePort.matches(sourcePort) && r.destPort.matches(endpoint.Port()) &&
		(!r.destination.IsValid() || !endpoint.IsValid() || r.destination.Contains(endpoint.Addr())) &&
		(!r.hasMark || mark == nil || (r.mark^*mark)&r.mask == 0)
	if !r.invert {
		return matches
	}
	// An unknown selector may make the combined match false.
	return !matches || r.unknownSelector || r.l3mdev || (r.hasMark && mark == nil && r.mask != 0) ||
		(r.sourcePort != (portSelector{}) && sourcePort == 0) ||
		(!endpoint.IsValid() && (r.destination.IsValid() || r.destPort != (portSelector{})))
}

func LookupPrefixes(ipv6 bool, vrfs []uint32, mark *uint32, sourcePort uint16) (PrefixLookups, error) {
	rules, err := readRules(ipv6)
	if err != nil {
		return PrefixLookups{}, err
	}
	lookups := PrefixLookups{tables: make(map[uint32][]prefixLookup), mark: mark, sourcePort: sourcePort}
	for _, rule := range rules {
		if !rule.lookup || !rule.canMatchUDP(mark, sourcePort, netip.AddrPort{}) {
			continue
		}
		shortest := uint32(0)
		if rule.suppress != math.MaxUint32 {
			shortest = rule.suppress + 1
		}
		ids := []uint32{rule.table}
		if rule.l3mdev {
			ids = vrfs
		}
		for _, id := range ids {
			if id != 0 {
				lookups.tables[id] = append(lookups.tables[id], prefixLookup{rule, shortest})
			}
		}
	}
	return lookups, nil
}

// TablesBefore identifies tables for which a successful socket route
// lookup must already have finished before a new route in target can match.
// The kernel evaluates the actual UDP/mark/destination selectors. A later
// lookup of the same table makes the winning rule ambiguous.
func TablesBefore(ipv6 bool, target uint32) map[uint32]bool {
	rules, err := readRules(ipv6)
	if err != nil {
		return nil
	}
	boundary := uint32(math.MaxUint32)
	latest := make(map[uint32]uint32)
	for _, r := range rules {
		if r.terminal {
			continue
		}
		if r.table == 0 {
			// A dynamic table (l3mdev) or a control-flow action has no
			// fixed table from which we can identify the winning rule.
			return nil
		}
		latest[r.table] = max(latest[r.table], r.priority)
		if r.table == target || r.unknownFlow || r.suppress != math.MaxUint32 {
			boundary = min(boundary, r.priority)
		}
	}
	tables := make(map[uint32]bool)
	for table, priority := range latest {
		if priority < boundary {
			tables[table] = true
		}
	}
	return tables
}

func (g *Gateway) matches(r rule, want RoutingRule) bool {
	if r.extra || r.permanent || r.priority != want.Priority || r.protocol != RouteProtocol {
		return false
	}
	if want.Lookup {
		return r.table == g.Table && r.invert && r.hasMark && r.mark == g.Mark && r.mask == math.MaxUint32 && r.suppress == math.MaxUint32
	}
	return r.table == unix.RT_TABLE_MAIN && !r.invert && !r.hasMark && r.suppress == 0
}

// Keep every host rule, including a duplicate at a recorded priority.
func (g *Gateway) hostRules(rules []rule, ipv6 bool) []rule {
	if g == nil {
		return rules
	}
	for _, owned := range g.Rules {
		if owned.IPv6 == ipv6 {
			i := slices.IndexFunc(rules, func(r rule) bool { return g.matches(r, owned) })
			if i >= 0 {
				rules = slices.Delete(rules, i, i+1)
			}
		}
	}
	return rules
}

// Only the two slots immediately before the unconditional main lookup leave
// all earlier host policy ahead of the tunnel.
func priorities(rules []rule, ipv6 bool) ([]RoutingRule, error) {
	for i, main := range rules {
		if main.table != unix.RT_TABLE_MAIN || main.extra || main.hasMark || main.invert || main.suppress != math.MaxUint32 {
			continue
		}
		if main.priority <= 2 {
			return nil, fmt.Errorf("%w. The %s main table lookup at priority %d leaves fewer than two usable priorities", ErrPriorities, familyName(ipv6), main.priority)
		}
		for j, r := range rules {
			if (j < i && r.priority == main.priority) || r.priority == main.priority-2 || r.priority == main.priority-1 {
				return nil, occupiedPriority(ipv6, r.priority)
			}
		}
		return []RoutingRule{{IPv6: ipv6, Priority: main.priority - 2}, {IPv6: ipv6, Priority: main.priority - 1, Lookup: true}}, nil
	}
	return nil, fmt.Errorf("%w. No unconditional %s main table lookup was found", ErrPriorities, familyName(ipv6))
}

func (g *Gateway) selector(r RoutingRule) *netlink.Rule {
	n := netlink.NewRule()
	n.Family, n.Priority, n.Protocol, n.Type = family(r.IPv6), int(r.Priority), RouteProtocol, nl.FR_ACT_TO_TBL
	n.Table = unix.RT_TABLE_MAIN
	if r.Lookup {
		n.Table, n.Mark, n.Mask, n.Invert = int(g.Table), g.Mark, new(uint32(math.MaxUint32)), true
	} else {
		n.SuppressPrefixlen = 0
	}
	return n
}

func (g *Gateway) removeRule(want RoutingRule) error {
	rules, err := readRules(want.IPv6)
	if err != nil {
		return err
	}
	count, owned := 0, false
	for _, r := range rules {
		if r.priority == want.Priority && r.protocol == RouteProtocol {
			count++
			owned = owned || g.matches(r, want)
		}
	}
	if !owned {
		return nil
	}
	if count > 1 {
		return fmt.Errorf("ambiguous routing rule priority %d", want.Priority)
	}
	err = netlink.RuleDel(g.selector(want))
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}
