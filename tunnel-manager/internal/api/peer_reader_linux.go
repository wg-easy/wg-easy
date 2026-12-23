package api

import (
	"errors"
	"runtime"

	"github.com/vishvananda/netns"
)

// Netlink sockets opened by each read worker must see the lifecycle thread's
// namespace. In normal container use both threads are already in that namespace.
func startReadWorker(run func()) error {
	target, err := netns.Get()
	if err != nil {
		return err
	}
	ready := make(chan error)
	go func() {
		runtime.LockOSThread()
		current, err := netns.Get()
		if err != nil || current.Equal(target) {
			defer runtime.UnlockOSThread()
		} else {
			// Keep this thread locked so Go retires it on return.
			err = netns.Set(target)
		}
		if current.IsOpen() {
			err = errors.Join(err, current.Close())
		}
		err = errors.Join(err, target.Close())
		ready <- err
		if err == nil {
			run()
		}
	}()
	return <-ready
}
