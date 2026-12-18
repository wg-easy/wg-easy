package firewall

import (
	"fmt"
	"strconv"
)

// GatewayFilter identifies a generation's raw and mangle rules. The journal
// retains their exact specifications until teardown finishes.
type GatewayFilter struct {
	Tag     string        `json:"tag"`
	Mark    uint32        `json:"mark"`
	Port    uint16        `json:"port"`
	Filters []GatewayRule `json:"filters,omitempty"`
}

// GatewayRule is one generation-tagged rule in the raw or mangle table.
type GatewayRule struct {
	IPv6    bool   `json:"ipv6,omitempty"`
	Kind    string `json:"kind"`
	Address string `json:"address,omitempty"`
}

const (
	ProtectAddress    = "protect"
	MarkListener      = "listener"
	SaveMark          = "save-mark"
	RestoreMark       = "restore-tunnel-mark"
	blockPostUp       = "block-post-up"
	blockPostUpOutput = "block-post-up-output"
)

func (r GatewayRule) args(name string, g *GatewayFilter, action string) ([]string, error) {
	m := strconv.FormatUint(uint64(g.Mark), 10)
	var table, chain string
	var match, target []string
	switch r.Kind {
	case blockPostUp:
		table, chain = "raw", "PREROUTING"
		match = []string{"-i", name}
		target = []string{"DROP"}
	case blockPostUpOutput:
		table, chain = "mangle", "POSTROUTING"
		match = []string{"-o", name}
		target = []string{"DROP"}
	case ProtectAddress:
		table, chain = "raw", "PREROUTING"
		match = []string{"!", "-i", name, "-d", r.Address, "-m", "addrtype", "!", "--src-type", "LOCAL"}
		target = []string{"DROP"}
	case MarkListener:
		table, chain = "mangle", "PREROUTING"
		match = []string{"!", "-i", name, "-p", "udp", "--dport", strconv.Itoa(int(g.Port)), "-m", "addrtype", "--dst-type", "LOCAL", "-m", "mark", "--mark", "0"}
		target = []string{"MARK", "--set-mark", m}
	case SaveMark:
		table, chain = "mangle", "POSTROUTING"
		match = []string{"-p", "udp", "-m", "mark", "--mark", m}
		target = []string{"CONNMARK", "--save-mark"}
	case RestoreMark:
		table, chain = "mangle", "PREROUTING"
		match = []string{"!", "-i", name, "-p", "udp", "--dport", strconv.Itoa(int(g.Port)), "-m", "addrtype", "--dst-type", "LOCAL", "-m", "connmark", "--mark", m, "-m", "mark", "--mark", "0"}
		target = []string{"CONNMARK", "--restore-mark"}
	case "restore-mark": // Earlier journals record the original, unscoped rule for cleanup.
		table, chain = "mangle", "PREROUTING"
		match = []string{"-p", "udp"}
		target = []string{"CONNMARK", "--restore-mark"}
	default:
		return nil, fmt.Errorf("unknown gateway firewall rule %q", r.Kind)
	}
	args := []string{"-t", table, action, chain}
	if action == "-S" {
		return args, nil
	}
	args = append(args, match...)
	args = append(args, "-m", "comment", "--comment", g.Tag, "-j")
	return append(args, target...), nil
}
