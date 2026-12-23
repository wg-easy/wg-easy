package vpn

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Jipok/wgctrl-go/wgtypes"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/iputil"
)

const controlTimeout = 5 * time.Second

var errUserspaceRejected = errors.New("userspace daemon rejected the request")

type userspaceSocket struct {
	path    string
	timeout time.Duration
	inode   os.FileInfo
}

// UserspaceSocketPath is the private UAPI socket published by the supervisor.
func UserspaceSocketPath(kind, controlName string) string {
	return filepath.Join(socketDirectory(), kind, controlName+".uapi")
}

func (c Control) socket() userspaceSocket {
	return userspaceSocket{UserspaceSocketPath(c.Kind, c.Name), controlTimeout, c.SocketInode}
}

// UserspaceKind recognizes an existing TUN through its public WireGuard control socket.
func UserspaceKind(ctx context.Context, name string) (string, error) {
	for _, kind := range []string{WireGuard, AmneziaWG} {
		path := filepath.Join(socketDirectory(), kind, name+".sock")
		// Only a fresh, unconfigured daemon advertises its default headers.
		socket := userspaceSocket{path: path, timeout: controlTimeout}
		if err := socket.request(ctx, "get=1\n\n", nil); err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
				continue
			}
			return "", err
		}
		return kind, nil
	}
	return "", nil
}

// ProbeUserspace checks the freshly launched daemon before any configuration.
// Modern AmneziaWG daemons advertise H1=1 even at their defaults.
func ProbeUserspace(ctx context.Context, path string, inode os.FileInfo, kind string) error {
	socket := userspaceSocket{path, controlTimeout, inode}
	var reportsDefaultHeader bool
	err := socket.request(ctx, "get=1\n\n", func(key, value string) error {
		if key == "h1" && value == "1" {
			reportsDefaultHeader = true
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("probe userspace daemon: %w", err)
	}
	if kind == AmneziaWG && !reportsDefaultHeader {
		return fmt.Errorf("%w: userspace daemon does not report the default H1 header, %s", ErrAmneziaSettings, upgradeAmnezia)
	}
	return nil
}

// Bound the connect, write and complete reply on the private socket together.
func (s userspaceSocket) request(ctx context.Context, request string, field func(key, value string) error) error {
	deadline := time.Now().Add(s.timeout)
	dialer := net.Dialer{Deadline: deadline}
	path := s.path
	if s.inode != nil {
		file, err := pinSocket(path, s.inode)
		if err != nil {
			return err
		}
		defer releaseControl(file, path)
		path = fmt.Sprintf("/proc/self/fd/%d", file.Fd())
	}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer releaseControl(conn, s.path)
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	// DialContext only covers the connect. Wake a blocked read or write too.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	if _, err = io.WriteString(conn, request); err == nil {
		err = readUserspaceReply(conn, field)
	}
	if errors.Is(err, os.ErrDeadlineExceeded) && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func readUserspaceReply(input io.Reader, field func(key, value string) error) error {
	success := false
	scanner := bufio.NewScanner(input)
	// A custom Amnezia packet can fill a 16-bit attribute before its UAPI
	// field name and newline are added.
	scanner.Buffer(nil, 128*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" && success {
			return nil
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || success {
			return errors.New("invalid userspace control reply")
		}
		if key == "errno" {
			code, err := strconv.Atoi(value)
			if err != nil {
				return errors.New("invalid userspace result code")
			}
			if code == -int(syscall.EADDRINUSE) || code == int(syscall.EADDRINUSE) {
				return fmt.Errorf("%w (errno %d): %w", errUserspaceRejected, code, syscall.EADDRINUSE)
			}
			if code != 0 {
				return fmt.Errorf("%w (errno %d)", errUserspaceRejected, code)
			}
			success = true
		} else if field != nil {
			if err := field(key, value); err != nil {
				// Daemon values can contain the server or peer's secret keys.
				return fmt.Errorf("invalid userspace field %s", key)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func uapiKey(value string) (wgtypes.Key, error) {
	var key wgtypes.Key
	if len(value) != hex.EncodedLen(len(key)) {
		return key, errors.New("invalid key length")
	}
	_, err := hex.Decode(key[:], []byte(value))
	return key, err
}

type userspaceDump struct {
	device       wgtypes.Device
	config       bool // Statistics skip secrets, AllowedIPs and unused Amnezia settings.
	amneziaField func(key, value string) error
}

func newUserspaceDump(control Control, config bool) *userspaceDump {
	dump := &userspaceDump{device: wgtypes.Device{Name: control.Name, Type: wgtypes.Userspace, IsAmnezia: control.Kind == AmneziaWG}, config: config}
	if config && dump.device.IsAmnezia {
		// The startup probe established modern UAPI support. Timing fields
		// are absent at their defaults, even on a 3.0 daemon.
		dump.device.AmneziaVersion = wgtypes.AWG30
		dump.amneziaField = amneziaFields(&dump.device)
	}
	return dump
}

func (s userspaceSocket) readDevice(ctx context.Context, control Control, config bool) (*userspaceDump, error) {
	dump := newUserspaceDump(control, config)
	if err := s.request(ctx, "get=1\n\n", dump.field); err != nil {
		return nil, err
	}
	if dump.device.PrivateKey != (wgtypes.Key{}) {
		dump.device.PublicKey = dump.device.PrivateKey.PublicKey()
	}
	return dump, nil
}

func (dump *userspaceDump) field(key, value string) error {
	d := &dump.device
	var err error
	if key == "public_key" {
		var public wgtypes.Key
		public, err = uapiKey(value)
		d.Peers = append(d.Peers, wgtypes.Peer{PublicKey: public})
		return err
	}
	if len(d.Peers) > 0 {
		return dump.peerField(&d.Peers[len(d.Peers)-1], key, value)
	}
	switch key {
	case "listen_port":
		port, err := strconv.ParseUint(value, 10, 16)
		d.ListenPort = int(port)
		return err
	case "fwmark":
		mark, err := strconv.ParseUint(value, 10, 32)
		d.FirewallMark = int(mark)
		return err
	case "s4":
		if d.IsAmnezia {
			padding, err := strconv.ParseUint(value, 10, 16)
			d.S4 = int(padding)
			return err
		}
	case "private_key":
		if dump.config {
			d.PrivateKey, err = uapiKey(value)
		}
	default:
		if dump.amneziaField != nil {
			err = dump.amneziaField(key, value)
		}
	}
	return err
}

func (dump *userspaceDump) peerField(p *wgtypes.Peer, key, value string) error {
	var err error
	switch key {
	case "endpoint":
		endpoint, err := netip.ParseAddrPort(value)
		if err == nil {
			p.Endpoint = net.UDPAddrFromAddrPort(endpoint)
		}
		return err
	case "rx_bytes", "tx_bytes":
		n, err := strconv.ParseUint(value, 10, 64)
		if key == "rx_bytes" {
			p.ReceiveBytes = int64(n)
		} else {
			p.TransmitBytes = int64(n)
		}
		return err
	case "last_handshake_time_sec":
		seconds, err := strconv.ParseInt(value, 10, 64)
		if seconds != 0 {
			p.LastHandshakeTime = time.Unix(seconds, 0)
		}
		return err
	case "preshared_key":
		if dump.config {
			p.PresharedKey, err = uapiKey(value)
		}
	case "allowed_ip":
		if dump.config {
			prefix, err := netip.ParsePrefix(value)
			if err != nil {
				return err
			}
			p.AllowedIPs = append(p.AllowedIPs, iputil.IPNetFromPrefix(prefix.Masked()))
		}
	}
	return err
}

// Keep the UAPI field names next to their destinations. Only fields actually
// advertised by the daemon raise the version used for compatibility checks.
func amneziaFields(d *wgtypes.Device) func(string, string) error {
	numbers := map[string]*int{
		"jc": &d.Jc, "jmin": &d.Jmin, "jmax": &d.Jmax,
		"s1": &d.S1, "s2": &d.S2, "s3": &d.S3,
	}
	headers := map[string]*wgtypes.UintRange{"h1": &d.H1, "h2": &d.H2, "h3": &d.H3, "h4": &d.H4}
	packets := map[string]*string{"i1": &d.I1, "i2": &d.I2, "i3": &d.I3, "i4": &d.I4, "i5": &d.I5}
	timing := map[string]**wgtypes.UintRange{
		"content_padding_addition": &d.ContentPaddingAddition, "rekey_after_time": &d.RekeyAfterTime,
		"rekey_timeout": &d.RekeyTimeout, "reject_after_time": &d.RejectAfterTime,
		"keepalive_timeout": &d.KeepaliveTimeout, "max_handshake_attempts": &d.MaxHandshakeAttempts,
	}
	return func(key, value string) error {
		var err error
		switch {
		case numbers[key] != nil:
			*numbers[key], err = strconv.Atoi(value)
		case headers[key] != nil:
			*headers[key], err = wgtypes.ParseUintRange(value)
		case packets[key] != nil:
			*packets[key] = value
		case timing[key] != nil:
			r, err := wgtypes.ParseUintRange(value)
			*timing[key] = &r
			return err
		case key == "header_protection_key":
			headerKey, err := uapiKey(value)
			d.HeaderProtectionKey = (*[32]byte)(&headerKey)
			return err
		case key == "random_trailers":
			d.RandomTrailers, err = strconv.ParseBool(value)
			d.SawRandomTrailers = true
			d.AmneziaVersion = wgtypes.AWG31
		case key == "disable_cookies":
			d.DisableCookies, err = strconv.ParseBool(value)
		}
		return err
	}
}
