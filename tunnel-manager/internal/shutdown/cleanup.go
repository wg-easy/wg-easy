// Package shutdown shares the cleanup budget after an IPC disconnect.
package shutdown

import (
	"context"
	"time"
)

const CleanupGrace = 500 * time.Millisecond

// WithGrace gives an in-flight safety operation time to finish after the
// session ends. The parent can impose an earlier deadline on all such work.
func WithGrace(session, parent context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(session, func() { time.AfterFunc(grace, cancel) })
	return ctx, func() {
		stop()
		cancel()
	}
}
