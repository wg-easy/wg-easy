//go:build !simhost

package network

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

// A broken client deadline must fail the test before the suite timeout.
// Leave the normal cancellation path enough time to close the connection.
const protocolWatchdog = 3 * time.Second

func TestColdRecoveryBoundsProtocolProbeOnDisconnect(t *testing.T) {
	t.Run("disconnect grace", func(t *testing.T) { testColdRecoveryProbe(t, false) })
	t.Run("earlier deadline", func(t *testing.T) { testColdRecoveryProbe(t, true) })
}

func testColdRecoveryProbe(t *testing.T, limited bool) {
	EnterNetworkNamespace(t)
	name := "wgc" + rand.Text()[:10]
	link := &netlink.Tuntap{Name: name, Mode: netlink.TUNTAP_MODE_TUN}
	if err := netlink.LinkAdd(link); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetGroup(link, 19); err != nil {
		t.Fatal(err)
	}
	ns, err := networkNamespace()
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(t.TempDir())
	if _, err := m.owner.Claim(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	}()
	j, err := m.owner.OpenHookJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.Release()
	record := &state.HookRecord{Name: name, Namespace: ns, Index: link.Index, LinkGroup: 19}
	if err := j.Save(record, state.HookStarting); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("/var/run/wireguard", name+".sock")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	parent := t.Context()
	wantErr, limit := context.Canceled, 2*time.Second
	if limited {
		// EOF must not erase a deadline shorter than the disconnect grace.
		var cancel context.CancelFunc
		parent, cancel = context.WithTimeout(parent, 150*time.Millisecond)
		defer cancel()
		wantErr, limit = context.DeadlineExceeded, 400*time.Millisecond
	}
	session, disconnect := context.WithCancel(parent)
	defer disconnect()
	disconnected := make(chan struct{})
	server, shutdown := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for first := true; ; first = false {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			if err := conn.SetDeadline(time.Now().Add(protocolWatchdog)); err != nil {
				_ = conn.Close()
				t.Errorf("bound stalled server: %v", err)
				return
			}
			stop := context.AfterFunc(server, func() { _ = conn.Close() })
			var req [7]byte
			if _, err := io.ReadFull(conn, req[:]); err == nil && string(req[:]) == "get=1\n\n" {
				if first {
					disconnect()
					close(disconnected)
					_, _ = io.Copy(io.Discard, conn)
				} else {
					_, _ = io.WriteString(conn, "errno=0\n\n")
				}
			}
			stop()
			_ = conn.Close()
		}
	}()
	defer func() {
		shutdown()
		_ = listener.Close()
		<-done
	}()
	end := m.BeginSession(session)
	start := time.Now()
	err = m.Recover(name, false)
	end()
	select {
	case <-disconnected:
	default:
		t.Fatal("probe returned before the server observed the request and disconnected")
	}
	if !errors.Is(err, wantErr) || time.Since(start) >= limit {
		t.Errorf("stalled protocol probe took %s and returned %v", time.Since(start), err)
	}
	if r, err := j.Read(name); err != nil || r == nil || r.Phase != state.HookStarting {
		t.Fatalf("journal after unconfirmed protocol: %+v, %v", r, err)
	}
	if now, err := lookup(name); err != nil || now == nil || now.group != record.LinkGroup {
		t.Fatalf("unconfirmed link after disconnect: %+v, %v", now, err)
	}

	// A responsive public socket can still identify the generation so the
	// accepted recovery can complete its journaled teardown after EOF.
	if err := m.owner.Close(); err != nil {
		t.Fatal(err)
	}
	m = NewManager(m.owner.Dir)
	retry, closeInput := context.WithCancel(t.Context())
	closeInput()
	defer m.BeginSession(retry)()
	if err := m.Recover(name, false); err != nil {
		t.Fatal(err)
	}
	if now, err := lookup(name); err != nil || now != nil {
		t.Fatalf("verified link after recovery: %+v, %v", now, err)
	}
	if r, err := j.Read(name); err != nil || r != nil {
		t.Fatalf("journal after teardown = %v, %v", r, err)
	}
}

func TestRecordedDeviceChecksUseStepBudget(t *testing.T) {
	EnterNetworkNamespace(t)
	m := NewManager(t.TempDir())
	name := "wgc" + rand.Text()[:10]
	tun := &netlink.Tuntap{Name: name, Mode: netlink.TUNTAP_MODE_TUN}
	if err := netlink.LinkAdd(tun); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetGroup(tun, 17); err != nil {
		t.Fatal(err)
	}
	ns, err := networkNamespace()
	if err != nil {
		t.Fatal(err)
	}
	record := &state.HookRecord{Name: name, Index: tun.Index, Namespace: ns, LinkGroup: 17, Owner: rand.Text()}
	public := filepath.Join("/var/run/wireguard", name+".sock")
	if err := os.MkdirAll(filepath.Dir(public), 0755); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", public)
	if err != nil {
		t.Fatal(err)
	}
	var server sync.WaitGroup
	defer func() {
		_ = listener.Close()
		server.Wait()
	}()
	private := vpn.UserspaceSocketPath(vpn.WireGuard, ":"+socketID(record.Owner, name)[1:])
	if err := os.Link(public, private); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(private)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = withRecordedDevice(canceled, m, record, func(vpn.Control) (*vpn.DeviceStats, error) {
		t.Fatal("started a device operation after its budget expired")
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("initial ownership check: %v", err)
	}

	// The operation succeeds, but the inherited daemon stops responding
	// during the final ownership probe. Keep the manager's cleanup time.
	step, stop := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer stop()
	probed := make(chan bool, 1)
	server.Go(func() {
		conn, err := listener.Accept()
		if err != nil {
			probed <- false
			return
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(protocolWatchdog)); err != nil {
			t.Errorf("bound stalled server: %v", err)
			return
		}
		var req [7]byte
		_, err = io.ReadFull(conn, req[:])
		probed <- err == nil && string(req[:]) == "get=1\n\n"
		// Only the client should interrupt this read.
		if _, err := io.Copy(io.Discard, conn); errors.Is(err, os.ErrDeadlineExceeded) {
			t.Error("recorded device probe reached the server watchdog")
		}
	})
	used := false
	stats, _, err := withRecordedDevice(step, m, record, func(vpn.Control) (*vpn.DeviceStats, error) {
		used = true
		return &vpn.DeviceStats{}, nil
	})
	if !used || stats != nil || !errors.Is(err, context.DeadlineExceeded) || m.cleanupContext.Err() != nil {
		t.Fatalf("final ownership check: %v, %v", stats, err)
	}
	select {
	case ok := <-probed:
		if !ok {
			t.Fatal("missing ownership request")
		}
	case <-time.After(time.Second):
		t.Fatal("step expired before the final ownership probe")
	}
}
