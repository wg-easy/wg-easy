//go:build !simhost

package network

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"strings"
	"syscall"
)

func newLinkGroup() uint32 { return max(1, rand.Uint32()) }

func networkNamespace() (string, error) {
	ns, err := os.Readlink("/proc/thread-self/ns/net")
	if err != nil {
		return "", err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(boot)) + "/" + ns, err
}

// CheckListenPort probes a port that no serving generation needs to retain.
func CheckListenPort(name string, port uint16) error {
	// WireGuard binds both available outer families even on IPv4-only tunnels.
	// Startup binds again after the old generation releases its sockets.
	for _, family := range []string{"udp4", "udp6"} {
		conn, err := net.ListenUDP(family, &net.UDPAddr{Port: int(port)})
		if errors.Is(err, syscall.EAFNOSUPPORT) {
			continue
		}
		if err != nil {
			return fmt.Errorf("check listen port for %s: %w", name, err)
		}
		if err := conn.Close(); err != nil {
			return err
		}
	}
	return nil
}
