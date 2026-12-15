package network

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/state"
)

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
	j, err := m.owner.OpenHookJournal()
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
	done := make(chan struct{})
	go func() {
		defer close(done)
		for first := true; ; first = false {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			var req [7]byte
			if _, err := io.ReadFull(conn, req[:]); err == nil && string(req[:]) == "get=1\n\n" {
				if first {
					disconnect()
					_, _ = io.Copy(io.Discard, conn)
				} else {
					_, _ = io.WriteString(conn, "errno=0\n\n")
				}
			}
			_ = conn.Close()
		}
	}()
	defer func() {
		_ = listener.Close()
		<-done
	}()
	end := m.BeginSession(session)
	start := time.Now()
	err = m.Recover(name, false)
	end()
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
