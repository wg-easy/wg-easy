//go:build simhost

// Package simhost implements a single-link network namespace for process
// tests. It knows only OS resources, never lifecycle phases or outcomes.
package simhost

import (
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/Jipok/wgctrl-go/wgtypes"
)

var Dir = os.Getenv("WG_TEST_HOST")

type Link struct {
	Namespace string
	Index     int
	Group     uint32
	Protocol  string
	Up        bool
	MTU       int
	Addresses []netip.Prefix
	Defaults  map[netip.Prefix]uint32 `json:",omitempty"`
	Device    wgtypes.Device
}

func DisableIPv6(name string) (string, error) {
	value, err := control(name + ".disable_ipv6")
	if value == "" {
		value = "0"
	}
	return value, err
}

func (l *Link) Create() error {
	return Effect("create", l.Device.Name, func() error {
		if err := initialize(l.Device.Name); err != nil {
			return err
		}
		return l.Write()
	})
}

func initialize(name string) error {
	// Each interface inherits the namespace default only at creation.
	value, err := DisableIPv6("default")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(Dir, name+".disable_ipv6"), []byte(value), 0600); err != nil {
		return err
	}
	// Another process may occupy the export path as the link appears.
	// The manager must still perform its actual atomic rename.
	block, err := control("block-export-on-create")
	if err != nil || block == "" {
		return err
	}
	return os.Mkdir(filepath.Join(Dir, name+".conf"), 0700)
}

func Read() (*Link, error) {
	data, err := os.ReadFile(filepath.Join(Dir, "link.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var link Link
	if err := json.Unmarshal(data, &link); err != nil {
		return nil, err
	}
	return &link, nil
}

func (l *Link) Write() error {
	path := filepath.Join(Dir, "link.json")
	data, err := json.Marshal(l)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func Remove() error {
	if err := os.Remove(filepath.Join(Dir, "link.json")); err != nil {
		return err
	}
	// A competing listener can win the socket immediately on release,
	// independent of whether a hook runs after deletion.
	err := os.Rename(filepath.Join(Dir, "occupy-after-delete"), filepath.Join(Dir, "occupied"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func control(name string) (string, error) {
	data, err := os.ReadFile(filepath.Join(Dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), err
}

// Selecting a backend and replacing a daemon binary are independent
// host changes. A running process keeps the inode it started with.
func Userspace() (bool, error) {
	backend, err := control("driver")
	return backend == "userspace", err
}

func Executable() (os.FileInfo, error) {
	return os.Stat(filepath.Join(Dir, "executable"))
}

func ProbeExecutable() error {
	daemon, err := control("executable")
	if err == nil && daemon != "daemon" {
		return errors.New("userspace executable did not respond")
	}
	return err
}

func (l *Link) Bind(operation string) error {
	// Emulate a successful write to an unexpected socket, so tests
	// can distinguish a verified listener from an acknowledgement.
	if value, err := control("bound-port"); err != nil {
		return err
	} else if value != "" {
		port, err := strconv.Atoi(value)
		if err != nil {
			return err
		}
		l.Device.ListenPort = port
	}
	return Effect("bind", operation+" "+strconv.Itoa(l.Device.ListenPort), func() error {
		if err := Binding(l.Device.ListenPort); err != nil {
			return err
		}
		return l.Write()
	})
}

func (l *Link) AddDefault(prefix netip.Prefix, table uint32) error {
	if l.Defaults[prefix] == table {
		return nil
	}
	if l.Defaults == nil {
		l.Defaults = make(map[netip.Prefix]uint32)
	}
	l.Defaults[prefix] = table
	return Effect("default-route", prefix.String()+" "+strconv.Itoa(int(table)), l.Write)
}

// DefaultTable returns the table containing the operator's IPv4 default.
func DefaultTable() (uint32, error) {
	value, err := control("default-table")
	if err != nil || value == "" {
		return 0, err
	}
	id, err := strconv.ParseUint(value, 10, 32)
	return uint32(id), err
}

func Binding(port int) error {
	occupied, err := control("occupied")
	if err != nil {
		return err
	}
	if occupied == strconv.Itoa(port) {
		return syscall.EADDRINUSE
	}
	return nil
}

func Fault(name string) error {
	fault, err := control("fault")
	if err != nil {
		return err
	}
	// A sweep targets one attempt in a successful trace. Cleanup can then
	// use the same resource without triggering the fault a second time.
	if index, ok := strings.CutPrefix(fault, name+"@"); ok {
		attempts, err := control("attempts")
		if err != nil {
			return err
		}
		if index == strconv.Itoa(1+strings.Count(attempts, "\n")) {
			// Separate the completed writes before the fault from cleanup.
			if err := trace("effects", "fault", fault); err != nil {
				return err
			}
			return errors.New("simulated failure: " + fault)
		}
	}
	if fault == name {
		return errors.New("simulated failure: " + name)
	}
	if name == "probe" && fault == "lookup-after-probe" || name == "lookup-index" && fault == "lookup-after-index" {
		return os.WriteFile(filepath.Join(Dir, "fault"), []byte("lookup"), 0600)
	}
	if (name == "read-addresses" && fault == "change-peer-on-address-read") ||
		(name == "after:iptables" && fault == "change-peer-on-release") {
		link, err := Read()
		if err != nil || link == nil || len(link.Device.Peers) == 0 {
			return err
		}
		link.Device.Peers[0].AllowedIPs = nil
		return link.Write()
	}
	return nil
}

// A fresh test process can recover a generation on the same host. Keep
// its identity sequence independent of the lifetime of the manager.
func NextGroup() uint32 {
	f, err := os.OpenFile(filepath.Join(Dir, "groups"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	_, err = f.WriteString(".")
	info, statErr := f.Stat()
	if err := errors.Join(err, statErr, f.Close()); err != nil {
		panic(err)
	}
	return uint32(info.Size())
}

// Keep attempts separate from completed changes, including lost acknowledgements.
func Effect(name, detail string, apply func() error) error {
	if err := trace("attempts", name, detail); err != nil {
		return err
	}
	if err := Fault("before:" + name); err != nil {
		return err
	}
	if err := apply(); err != nil {
		return err
	}
	return errors.Join(trace("effects", name, detail), Fault("after:"+name))
}

func trace(file, name, detail string) error {
	f, err := os.OpenFile(filepath.Join(Dir, file), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(name + " " + detail + "\n")
	return errors.Join(err, f.Close())
}

// A single operator route in addition to the namespace's default uplink.
// Optional socket selectors model a policy rule for a specific tunnel.
type Uplink struct {
	Prefix   netip.Prefix
	PeerPort int
	Port     int
	Mark     int
	MTU      int
}

func ReadUplink() (Uplink, error) {
	var route Uplink
	value, err := control("uplink")
	if err == nil && value != "" {
		err = json.Unmarshal([]byte(value), &route)
	}
	return route, err
}

func (r Uplink) Matches(endpoint netip.AddrPort, port, mark int) bool {
	return r.Prefix.Contains(endpoint.Addr().WithZone("")) &&
		(r.PeerPort == 0 || r.PeerPort == int(endpoint.Port())) &&
		(r.Port == 0 || r.Port == port) && (r.Mark == 0 || r.Mark == mark)
}
