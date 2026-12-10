// Package linktag addresses Linux link operations by a temporary alternate name.
package linktag

import (
	"crypto/rand"
	"errors"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Attach selects a candidate by index, or by primary name if index is zero.
// The caller must verify ownership and the new tag together before using it.
func Attach(index int, name string) (string, error) {
	// WireGuard's generic netlink selector is limited to IFNAMSIZ.
	tag := rand.Text()[:unix.IFNAMSIZ-1]
	err := change(unix.RTM_NEWLINKPROP, index, unix.IFLA_IFNAME, name, tag)
	return tag, err
}

// Remove selects the link by its tag so cleanup also works after a rename.
func Remove(tag string) error {
	err := change(unix.RTM_DELLINKPROP, 0, unix.IFLA_ALT_IFNAME, tag, tag)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENODEV) {
		return nil
	}
	return err
}

func change(op, index, selector int, lookupName, tag string) error {
	req := nl.NewNetlinkRequest(op, unix.NLM_F_ACK)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(index)
	req.AddData(msg)
	if index == 0 {
		req.AddData(nl.NewRtAttr(selector, nl.ZeroTerminated(lookupName)))
	}
	props := nl.NewRtAttr(unix.IFLA_PROP_LIST|unix.NLA_F_NESTED, nil)
	props.AddRtAttr(unix.IFLA_ALT_IFNAME, nl.ZeroTerminated(tag))
	req.AddData(props)
	_, err := req.Execute(unix.NETLINK_ROUTE, 0)
	return err
}
