//go:build !linux

package api

func startReadWorker(run func()) error {
	go run()
	return nil
}
