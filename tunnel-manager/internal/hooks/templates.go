package hooks

import (
	"strconv"
	"strings"
)

type Variables struct {
	Interface string
	Table     string
	Uplink    string
	IPv4CIDR  string
	IPv6CIDR  string
	UIPort    string
	Port      uint16
	MTU       int
}

func configuredMTU(mtu int) string {
	if mtu == 0 {
		return ""
	}
	return strconv.Itoa(mtu)
}

func (v Variables) Expand(commands Commands) Commands {
	replacer := strings.NewReplacer(
		"{{interface}}", v.Interface, "{{table}}", v.Table, "{{device}}", v.Uplink,
		"{{ipv4Cidr}}", v.IPv4CIDR, "{{ipv6Cidr}}", v.IPv6CIDR,
		"{{port}}", strconv.Itoa(int(v.Port)), "{{uiPort}}", v.UIPort,
		"{{mtu}}", configuredMTU(v.MTU),
	)
	expand := func(template string) string {
		return replacer.Replace(lineBreaks.Replace(template))
	}
	return Commands{
		PreUp:    expand(commands.PreUp),
		PostUp:   expand(commands.PostUp),
		PreDown:  expand(commands.PreDown),
		PostDown: expand(commands.PostDown),
	}
}
