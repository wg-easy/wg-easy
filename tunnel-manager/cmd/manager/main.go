package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/api"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/hooks"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/network"
	"github.com/wg-easy/wg-easy/tunnel-manager/internal/vpn"
)

func main() {
	hooks.MaybeRunSupervisor()
	// Linux delivers Pdeathsig when the OS thread that started a daemon exits.
	runtime.LockOSThread()
	parent := flag.Int("parent-pid", 0, "exit when the wg-easy server dies")
	detect := flag.Bool("detect-kind", false, "print the detected tunnel kind and exit")
	flag.Parse()
	if *detect {
		fmt.Println(detectTunnelKind("/sys/module/amneziawg"))
		return
	}
	if *parent != 0 {
		if err := watchParent(*parent); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	// A broken stdout must reach Serve as EPIPE so the manager tears down its
	// tunnels. Catching SIGPIPE also preserves the default signal in exec'd hooks.
	brokenPipe := make(chan os.Signal, 1)
	signal.Notify(brokenPipe, syscall.SIGPIPE)
	defer signal.Stop(brokenPipe)
	manager := network.NewManager("/etc/wireguard")
	err := api.Serve(os.Stdin, os.Stdout, manager)
	if err := errors.Join(err, manager.Close()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func detectTunnelKind(modulePath string) string {
	// A container can see the loaded module even without the host's module tree.
	if _, err := os.Stat(modulePath); err == nil {
		return vpn.AmneziaWG
	}
	// Reap modinfo before the server's five second probe deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if exec.CommandContext(ctx, "modinfo", vpn.AmneziaWG).Run() == nil {
		return vpn.AmneziaWG
	}
	return vpn.WireGuard
}
