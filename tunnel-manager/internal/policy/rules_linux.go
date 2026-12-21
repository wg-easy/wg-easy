package policy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/netlinkctx"
	"golang.org/x/sys/unix"
)

// Port masks from linux/fib_rules.h, absent from this version of netlink.
const (
	fraSportMask = 28
	fraDportMask = 29
)

type rule struct {
	destination               netip.Prefix
	ipv4Source                netip.Prefix
	gotoPriority              uint32
	terminal                  bool
	priority, table, protocol uint32
	mark, mask, suppress      uint32
	hasMark, invert, extra    bool
	permanent                 bool
	lookup, l3mdev, nop       bool
	departing                 bool
	ipProtocol                uint8
	sourcePort, destPort      portSelector
	uidRange                  *netlink.RuleUIDRange
	excludesInitialSocket     bool
	unknownSelector           bool
	ipv4Output                bool
	suppressGroup             *uint32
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
func readRules(ctx context.Context, ipv6 bool) ([]rule, error) {
	return readSocketRules(ctx, ipv6, false)
}

func readSocketRules(ctx context.Context, ipv6, initialSocket bool) ([]rule, error) {
	// Linux sets the input interface of locally generated traffic to
	// LOOPBACK_IFINDEX. Its name can change inside the network namespace.
	loopback := sync.OnceValue(func() string {
		link, err := netlinkctx.Link(ctx, 1, "")
		if err != nil {
			return ""
		}
		return link.Attrs().Name
	})
	req := nl.NewNetlinkRequest(unix.RTM_GETRULE, unix.NLM_F_DUMP)
	req.AddData(nl.NewIfInfomsg(family(ipv6)))
	msgs, err := netlinkctx.Execute(ctx, req, unix.NETLINK_ROUTE, unix.RTM_NEWRULE)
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
		r.nop = msg.Type == nl.FR_ACT_NOP
		r.invert = msg.Flags&netlink.FibRuleInvert != 0
		r.permanent = msg.Flags&unix.FIB_RULE_PERMANENT != 0
		knownFlags := uint32(netlink.FibRuleInvert | unix.FIB_RULE_PERMANENT)
		if initialSocket {
			knownFlags |= unix.FIB_RULE_IIF_DETACHED
		}
		r.excludesInitialSocket = initialSocket && msg.Tos != 0
		r.unknownSelector = !r.lookup && !r.terminal && !r.nop && msg.Type != nl.FR_ACT_GOTO || msg.Src_len != 0 && (!initialSocket || ipv6) ||
			msg.Tos != 0 && !initialSocket || msg.Flags&^knownFlags != 0
		otherSelector := !r.lookup || r.unknownSelector || msg.Dst_len != 0 || msg.Src_len != 0 || msg.Tos != 0
		attrs, err := nl.ParseRouteAttr(data[msg.Len():])
		if err != nil {
			return nil, err
		}
		for _, attr := range attrs {
			var dest *uint32
			switch attr.Attr.Type {
			case nl.FRA_TABLE:
				dest = &r.table
			case nl.FRA_GOTO:
				dest = &r.gotoPriority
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
			case nl.FRA_UID_RANGE:
				if len(attr.Value) != 8 {
					return nil, io.ErrUnexpectedEOF
				}
				r.uidRange = &netlink.RuleUIDRange{Start: nl.NativeEndian().Uint32(attr.Value), End: nl.NativeEndian().Uint32(attr.Value[4:])}
				otherSelector = true
			case nl.FRA_SUPPRESS_IFGROUP:
				r.extra = true
				r.suppressGroup = new(uint32)
				dest = r.suppressGroup
			case nl.FRA_FLOW:
				r.extra = true // A realm labels the result without suppressing it.
			case nl.FRA_OIFNAME:
				otherSelector = true
				if initialSocket && !ipv6 {
					r.ipv4Output = true // The first IPv4 lookup is unbound.
				} else {
					r.unknownSelector = true
				}
			case nl.FRA_L3MDEV:
				r.l3mdev = len(attr.Value) == 1 && attr.Value[0] != 0
				otherSelector = true
			case nl.FRA_PAD:
			case nl.FRA_IIFNAME:
				otherSelector = true
				if initialSocket && loopback() != "" {
					r.excludesInitialSocket = r.excludesInitialSocket || unix.ByteSliceToString(attr.Value) != loopback()
				} else {
					r.unknownSelector = true
				}
			case nl.FRA_DST, nl.FRA_SRC:
				bits := msg.Dst_len
				if attr.Attr.Type == nl.FRA_SRC {
					bits = msg.Src_len
				}
				addr, ok := netip.AddrFromSlice(attr.Value)
				if !ok || int(bits) > addr.BitLen() {
					return nil, io.ErrUnexpectedEOF
				}
				prefix := netip.PrefixFrom(addr, int(bits))
				if attr.Attr.Type == nl.FRA_DST {
					r.destination = prefix
				} else if initialSocket && !ipv6 {
					// The first IPv4 route lookup precedes source selection.
					// Later replies can retain the received local address.
					r.ipv4Source = prefix
				} else {
					r.unknownSelector = true
				}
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
				r.unknownSelector, otherSelector = true, true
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

// PrefixLookups includes ordinary lookup rules and the socket's VRF tables.
type PrefixLookups struct {
	tables     map[uint32][]rule
	mark       *uint32
	sourcePort uint16
}

// Lookup applies suppression only after the table selects a successful route.
type Lookup struct {
	Table         uint32
	suppress      uint32
	suppressGroup *uint32
}

func (r rule) action(table uint32) Lookup {
	return Lookup{Table: table, suppress: r.suppress, suppressGroup: r.suppressGroup}
}

// Accepts distinguishes a possible result from one that ends the lookup
// even when the selected nexthop's interface group is unknown.
func (l Lookup) Accepts(bits int, group *uint32) (possible, certain bool) {
	if l.suppress != math.MaxUint32 && uint32(bits) <= l.suppress {
		return false, false
	}
	if l.suppressGroup == nil {
		return true, true
	}
	if group == nil {
		return true, false
	}
	allowed := *group != *l.suppressGroup
	return allowed, allowed
}

const maxSocketMarks = 64

// SocketMarks returns one mark for every possible combination of rule matches.
// The kernel evaluates the other selectors, rule order and route metrics for
// the actual endpoint. Bound both the search and the resulting route lookups.
// A more complex policy falls back to inspecting all candidate tables.
func SocketMarks(ctx context.Context, ipv4, ipv6 bool) ([]uint32, error) {
	var selectors []markSelector
	for _, v6 := range []bool{false, true} {
		if v6 && !ipv6 || !v6 && !ipv4 {
			continue
		}
		rules, err := readRules(ctx, v6)
		if v6 && errors.Is(err, unix.EAFNOSUPPORT) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, rule := range rules {
			// A mark-selected goto can bypass a lookup without its own selector.
			if !rule.usesUDPMark() {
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

// Match keeps suppressed prefixes until winner selection. A suppressed
// winner can hide a less specific terminal route.
func (p PrefixLookups) Match(table uint32, endpoint netip.AddrPort, vrf uint32, accept func(Lookup) bool) bool {
	for _, r := range p.tables[table] {
		if (endpoint.IsValid() && r.l3mdev && vrf != table) || !r.canMatchUDP(p.mark, p.sourcePort, endpoint, nil) {
			continue
		}
		if accept == nil || accept(r.action(table)) {
			return true
		}
	}
	return false
}

// A live socket has a known mark even for a passive peer. A startup hook
// can choose any mark on a replacement. Linux inverts the entire match.
func (r rule) canMatchUDP(mark *uint32, sourcePort uint16, endpoint netip.AddrPort, uid *uint32) bool {
	// A no-op keeps its priority as a jump target but always falls through.
	if r.nop {
		return false
	}
	matches := !r.excludesInitialSocket && !r.ipv4Output && (!r.ipv4Source.IsValid() || r.ipv4Source.Contains(netip.IPv4Unspecified())) &&
		(r.ipProtocol == 0 || r.ipProtocol == unix.IPPROTO_UDP) &&
		r.sourcePort.matches(sourcePort) && r.destPort.matches(endpoint.Port()) &&
		(!r.destination.IsValid() || !endpoint.IsValid() || r.destination.Contains(endpoint.Addr())) &&
		(r.uidRange == nil || uid == nil || *uid >= r.uidRange.Start && *uid <= r.uidRange.End) &&
		(!r.hasMark || mark == nil || (r.mark^*mark)&r.mask == 0)
	if !r.invert {
		return matches
	}
	// An unknown selector may make the combined match false.
	return !matches || r.unknownSelector || r.uidRange != nil && uid == nil || r.l3mdev || (r.hasMark && mark == nil && r.mask != 0) ||
		(r.sourcePort != (portSelector{}) && sourcePort == 0) ||
		(!endpoint.IsValid() && (r.destination.IsValid() || r.destPort != (portSelector{})))
}

// A hook may route its own mark through a host table. Reject only a
// definitive mark-based denial of nonlocal UDP traffic before any such
// lookup. Inverting the entire selector tests whether an exception exists.
func checkSocketMark(ctx context.Context, mark uint32, rules []rule, ipv6 bool, removingIndex int) error {
	var lookups []rule
	for i := 0; i < len(rules); i++ {
		r := rules[i]
		if !r.canMatchUDP(&mark, 0, netip.AddrPort{}, nil) || r.lookup && r.table == unix.RT_TABLE_LOCAL {
			continue
		}
		if r.lookup && !r.l3mdev {
			lookups = append(lookups, r)
			continue
		}
		// An unconditional forward jump is deterministic. A conditional
		// jump can still bypass the terminal rule for some destinations.
		if !r.terminal {
			r.invert = !r.invert
			if r.gotoPriority <= r.priority || r.canMatchUDP(&mark, 0, netip.AddrPort{}, nil) {
				return nil
			}
			next, _ := forwardJump(rules, i)
			i = next - 1
			continue
		}
		if !r.usesUDPMark() {
			continue
		}
		r.invert = !r.invert
		if !r.canMatchUDP(&mark, 0, netip.AddrPort{}, nil) {
			// Only inspect earlier lookups if the alternative is a definite
			// denial. A missing or empty table falls through to this rule.
			for _, lookup := range lookups {
				possible := false
				err := walkTable(ctx, family(ipv6), lookup.table, func(route *nl.RtMsg, index int) bool {
					possible = route.Type == unix.RTN_UNICAST && (removingIndex == 0 || index != removingIndex) &&
						(lookup.suppress == math.MaxUint32 || uint32(route.Dst_len) > lookup.suppress)
					return !possible
				})
				if err != nil && !errors.Is(err, unix.ENOENT) {
					return err
				}
				if possible {
					return nil
				}
			}
			return fmt.Errorf("%w: %s rule at priority %d blocks UDP mark %d", ErrMark, familyName(ipv6), r.priority, mark)
		}
	}
	return nil
}

func LookupPrefixes(ctx context.Context, ipv6 bool, vrfs []uint32, mark *uint32, sourcePort uint16) (PrefixLookups, error) {
	rules, err := readRules(ctx, ipv6)
	if err != nil {
		return PrefixLookups{}, err
	}
	lookups := PrefixLookups{tables: make(map[uint32][]rule), mark: mark, sourcePort: sourcePort}
	for _, rule := range rules {
		if !rule.lookup || !rule.canMatchUDP(mark, sourcePort, netip.AddrPort{}, nil) {
			continue
		}
		ids := []uint32{rule.table}
		if rule.l3mdev {
			ids = vrfs
		}
		for _, id := range ids {
			if id != 0 {
				lookups.tables[id] = append(lookups.tables[id], rule)
			}
		}
	}
	return lookups, nil
}

// TablesBefore identifies tables for which a successful socket route
// lookup must already have finished before a new route in target can match.
// The kernel evaluates the actual UDP/mark/destination selectors. A later
// lookup of the same table makes the winning rule ambiguous.
func TablesBefore(ctx context.Context, ipv6 bool, target, vrf uint32) map[uint32]bool {
	rules, err := readRules(ctx, ipv6)
	if err != nil {
		return nil
	}
	boundary := uint32(math.MaxUint32)
	latest := make(map[uint32]uint32)
	for _, r := range rules {
		if r.terminal || r.nop {
			continue
		}
		if r.l3mdev {
			// A socket scoped to a VRF resolves the dynamic table ID.
			r.table = vrf
		}
		if r.table == 0 {
			// A dynamic table (l3mdev) or a control-flow action has no
			// fixed table from which we can identify the winning rule.
			return nil
		}
		latest[r.table] = max(latest[r.table], r.priority)
		if r.table == target || r.unknownSelector || r.suppressGroup != nil || r.uidRange != nil || r.suppress != math.MaxUint32 {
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

// SocketRules retain the kernel's evaluation order for a specific family.
type SocketRules struct {
	ordered []rule
	uid     *uint32
}

// Once a rule can match, check whether it must. A single known mismatch
// guarantees an inverted selector, even if the other fields are unknown.
// Suppression of the lookup result is independent of selector inversion.
func (rules SocketRules) knownFlow(r rule, endpoint netip.AddrPort, mark uint32, sourcePort uint16) bool {
	if r.invert {
		r.invert = false
		return !r.canMatchUDP(&mark, sourcePort, endpoint, rules.uid)
	}
	return !r.unknownSelector && (r.uidRange == nil || rules.uid != nil) &&
		(sourcePort != 0 || r.sourcePort == (portSelector{}))
}

func (g *Gateway) SocketRules(ctx context.Context, ipv6 bool) (SocketRules, error) {
	rules, err := readSocketRules(ctx, ipv6, true)
	g.markOwnedRules(rules, ipv6)
	result := SocketRules{ordered: rules}
	if slices.ContainsFunc(rules, func(r rule) bool { return r.uidRange != nil }) && os.Getuid() == 0 && os.Geteuid() == 0 {
		// In the packaged rootful deployment both the manager's route
		// lookup and both drivers' outgoing sockets use host UID zero.
		// A mapped root can differ from the kernel driver's flow UID.
		mapping, err := os.ReadFile("/proc/thread-self/uid_map")
		if err == nil && slices.Equal(strings.Fields(string(mapping)), []string{"0", "0", "4294967295"}) {
			result.uid = new(uint32)
		}
	}
	return result, err
}

// Replies can have a selected source and output interface. Keep the initial
// unbound lookup intact for proving the first packet can reach the peer.
func (rules SocketRules) IncludingReplies(ctx context.Context, departing int) (SocketRules, error) {
	hasSource := slices.ContainsFunc(rules.ordered, func(r rule) bool { return r.ipv4Source.IsValid() })
	if !hasSource && !slices.ContainsFunc(rules.ordered, func(r rule) bool { return r.ipv4Output }) {
		return rules, nil
	}
	var addresses []netlinkctx.Address
	if hasSource {
		var err error
		addresses, err = netlinkctx.AddrList(ctx, 0, unix.AF_INET)
		if err != nil {
			return SocketRules{}, err
		}
	}
	rules.ordered = slices.Clone(rules.ordered)
	for i := range rules.ordered {
		r := &rules.ordered[i]
		if r.ipv4Output {
			r.ipv4Output, r.unknownSelector = false, true
		}
		if !r.ipv4Source.IsValid() {
			continue
		}
		initial := r.ipv4Source.Contains(netip.IPv4Unspecified())
		for _, addr := range addresses {
			if addr.LinkIndex != departing && addr.Flags&(unix.IFA_F_TENTATIVE|unix.IFA_F_DADFAILED) == 0 && r.ipv4Source.Contains(addr.Addr()) != initial {
				r.ipv4Source = netip.Prefix{}
				r.unknownSelector = true
				break
			}
		}
	}
	return rules, ctx.Err()
}

// An unresolved jump falls through. Report whether removing the live
// target changes the jump, even if another rule has the same priority.
func forwardJump(rules []rule, i int) (next int, changed bool) {
	target := rules[i].gotoPriority
	for j := i + 1; j < len(rules) && rules[j].priority <= target; j++ {
		if rules[j].priority != target {
			continue
		}
		if !rules[j].departing {
			return j, changed
		}
		changed = true
	}
	return i + 1, changed
}

// VisitLookups follows the replacement socket's policy after the owned rules
// depart. A true result from visit ends the matching branch. Terminal rules
// visit table zero. The walk returns true if every branch ended in a lookup
// or terminal action, with none falling off the end of the policy.
func (rules SocketRules) VisitLookups(endpoint netip.AddrPort, mark uint32, sourcePort uint16, vrf uint32, visit func(Lookup) bool) bool {
	// Linux jumps only forward. Keep both outcomes of uncertain selectors
	// until the branches rejoin or their lookups finish independently.
	jumps := make(map[int]bool)
	active, knownActions := true, true
	for i, r := range rules.ordered {
		if !active && len(jumps) == 0 {
			return true
		}
		if jumps[i] {
			active = true
			delete(jumps, i)
		}
		if !active || r.departing || !r.canMatchUDP(&mark, sourcePort, endpoint, rules.uid) {
			continue
		}
		known := knownActions && rules.knownFlow(r, endpoint, mark, sourcePort)
		if !r.lookup && !r.terminal {
			if r.gotoPriority <= r.priority {
				knownActions = false // An unrecognized action leaves later paths uncertain.
			} else if target, _ := forwardJump(rules.ordered, i); target > i+1 {
				jumps[target] = true
				active = !known || r.l3mdev
			}
			continue
		}
		table := r.table
		if r.l3mdev {
			if vrf == 0 {
				continue
			}
			table = vrf
		}
		if r.terminal {
			table = 0
		}
		if visit(r.action(table)) && known && (!r.l3mdev || !r.invert) {
			active = false
		}
	}
	return !active
}

// SelectsBefore reports whether the proposed prefix must or might satisfy
// a rule before the current route wins. Unknown selectors can leave both
// paths possible. A missing current FIB entry leaves its position unknown.
func (rules SocketRules) SelectsBefore(target, current uint32, currentBits int, prefix netip.Prefix, endpoint netip.AddrPort, mark uint32, sourcePort uint16, vrf uint32) (certain, possible bool) {
	certainPath := current != 0
	var uncertainJump, passedWinner bool
	for i := 0; i < len(rules.ordered); i++ {
		r := rules.ordered[i]
		if !r.canMatchUDP(&mark, sourcePort, endpoint, rules.uid) {
			continue
		}
		if r.terminal {
			// A successful lookup ruled out earlier terminal actions. A
			// suppressed replacement can now reach a later action.
			if passedWinner {
				certainPath = false
			}
			continue
		}
		if !r.lookup {
			// A prior uncertain jump can land inside the skipped range.
			if !uncertainJump && r.gotoPriority > r.priority {
				next, changed := forwardJump(rules.ordered, i)
				// A conditional jump to the next rule has the same outcome either way.
				if !changed && (next == i+1 || !r.l3mdev && rules.knownFlow(r, endpoint, mark, sourcePort)) {
					i = next - 1
					continue
				}
			}
			certainPath, uncertainJump = false, true
			continue
		}
		if r.l3mdev {
			if r.invert {
				return false, true
			}
			if vrf == 0 {
				continue
			}
			r.table = vrf
		}
		known := r.suppressGroup == nil && rules.knownFlow(r, endpoint, mark, sourcePort)
		acceptsCurrent := r.suppress == math.MaxUint32 || currentBits >= 0 && uint32(currentBits) > r.suppress
		if r.departing {
			// A replacement can reuse the old automatic table. Its owned
			// rules disappear, but one may explain the current winner.
			passedWinner = passedWinner || r.table == current && acceptsCurrent
			continue
		}
		if r.table == target {
			acceptsProposed := r.suppress == math.MaxUint32 || uint32(prefix.Bits()) > r.suppress
			if acceptsProposed {
				possible = true
				if certainPath && known {
					return true, true
				}
			}
			if target == current && acceptsCurrent && (!known || !acceptsProposed) {
				passedWinner = true
			}
			continue
		}
		if r.table == current && acceptsCurrent {
			if known && !uncertainJump {
				return false, possible
			}
			certainPath = false
		}
		if passedWinner {
			// A different table may succeed after the old winner falls through.
			certainPath = false
		}
	}
	return false, possible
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
	g.markOwnedRules(rules, ipv6)
	return slices.DeleteFunc(rules, func(r rule) bool { return r.departing })
}

func (g *Gateway) markOwnedRules(rules []rule, ipv6 bool) {
	if g == nil {
		return
	}
	for _, owned := range g.Rules {
		if owned.IPv6 == ipv6 {
			i := slices.IndexFunc(rules, func(r rule) bool { return !r.departing && g.matches(r, owned) })
			if i >= 0 {
				rules[i].departing = true
			}
		}
	}
}

// Adding a rule also resolves any pending jump to its priority. Such a jump
// would bypass host rules that currently run before the gateway.
func checkPriority(rules []rule, ipv6 bool, priority uint32) error {
	for _, r := range rules {
		if r.priority == priority {
			return occupiedPriority(ipv6, priority)
		}
		if r.gotoPriority == priority {
			return fmt.Errorf("%w. %s host rule at priority %d jumps to priority %d", ErrPriorities, familyName(ipv6), r.priority, priority)
		}
	}
	return nil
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
		if slices.ContainsFunc(rules[:i], func(r rule) bool { return r.priority == main.priority }) {
			return nil, occupiedPriority(ipv6, main.priority)
		}
		pair := []RoutingRule{{IPv6: ipv6, Priority: main.priority - 2}, {IPv6: ipv6, Priority: main.priority - 1, Lookup: true}}
		for _, r := range pair {
			if err := checkPriority(rules, ipv6, r.Priority); err != nil {
				return nil, err
			}
		}
		return pair, nil
	}
	return nil, fmt.Errorf("%w. No unconditional %s main table lookup was found", ErrPriorities, familyName(ipv6))
}

func (g *Gateway) changeRule(ctx context.Context, op int, r RoutingRule) error {
	flags := unix.NLM_F_ACK
	if op == unix.RTM_NEWRULE {
		flags |= unix.NLM_F_CREATE | unix.NLM_F_EXCL
	}
	req := nl.NewNetlinkRequest(op, flags)
	msg := &nl.RtMsg{Family: uint8(family(r.IPv6)), Type: nl.FR_ACT_TO_TBL}
	req.AddData(msg)
	req.AddData(nl.NewRtAttr(nl.FRA_PRIORITY, nl.Uint32Attr(r.Priority)))
	req.AddData(nl.NewRtAttr(nl.FRA_PROTOCOL, nl.Uint8Attr(RouteProtocol)))
	if r.Lookup {
		msg.Flags = netlink.FibRuleInvert
		req.AddData(nl.NewRtAttr(nl.FRA_TABLE, nl.Uint32Attr(g.Table)))
		req.AddData(nl.NewRtAttr(nl.FRA_FWMARK, nl.Uint32Attr(g.Mark)))
		req.AddData(nl.NewRtAttr(nl.FRA_FWMASK, nl.Uint32Attr(math.MaxUint32)))
	} else {
		msg.Table = unix.RT_TABLE_MAIN
		req.AddData(nl.NewRtAttr(nl.FRA_SUPPRESS_PREFIXLEN, nl.Uint32Attr(0)))
	}
	_, err := netlinkctx.Execute(ctx, req, unix.NETLINK_ROUTE, 0)
	return err
}

func (g *Gateway) removableRule(ctx context.Context, want RoutingRule) (bool, error) {
	rules, err := readRules(ctx, want.IPv6)
	if err != nil {
		return false, err
	}
	count, owned := 0, false
	for _, r := range rules {
		if r.priority == want.Priority && r.protocol == RouteProtocol {
			count++
			owned = owned || g.matches(r, want)
		}
	}
	if owned && count > 1 {
		return false, fmt.Errorf("ambiguous routing rule priority %d", want.Priority)
	}
	return owned, nil
}

func (g *Gateway) removeRule(ctx context.Context, want RoutingRule) error {
	owned, err := g.removableRule(ctx, want)
	if err != nil || !owned {
		return err
	}
	err = g.changeRule(ctx, unix.RTM_DELRULE, want)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}
