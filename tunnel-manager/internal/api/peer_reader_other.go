//go:build !linux

package api

func startPeerReader(run func()) error {
	go run()
	return nil
}
