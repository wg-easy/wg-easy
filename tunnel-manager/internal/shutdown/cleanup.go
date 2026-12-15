// Package shutdown shares the cleanup budget after an IPC disconnect.
package shutdown

import (
	"context"
	"time"
)

const CleanupGrace = 500 * time.Millisecond

// WithGrace gives an in-flight safety operation time to finish after the
// session ends. Keep both deadlines even when the parent detaches cancellation.
func WithGrace(session, parent context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	var ctx context.Context
	var cancel context.CancelFunc
	if deadline, ok := session.Deadline(); ok {
		ctx, cancel = context.WithDeadline(parent, deadline)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	stop := context.AfterFunc(session, func() { time.AfterFunc(grace, cancel) })
	return ctx, func() {
		stop()
		cancel()
	}
}
