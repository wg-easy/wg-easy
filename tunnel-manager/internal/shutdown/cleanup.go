// Package shutdown shares the cleanup budget after an IPC disconnect.
package shutdown

import (
	"context"
	"sync/atomic"
	"time"
)

const CleanupGrace = 500 * time.Millisecond

type graceDeadline struct{}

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
	// A later step may need to reserve part of the grace for another
	// operation. The absolute end is only known once the session ends.
	end := new(atomic.Pointer[time.Time])
	stop := context.AfterFunc(session, func() {
		deadline := time.Now().Add(grace)
		end.Store(&deadline)
		time.AfterFunc(grace, cancel)
	})
	return context.WithValue(ctx, graceDeadline{}, end), func() {
		stop()
		cancel()
	}
}

// Share reserves time for the rest of a sequential cleanup. While connected,
// only an explicit deadline limits the operation. After a disconnect, divide
// the remaining grace instead of restarting the whole allowance.
func Share(session, parent context.Context, remaining int) (context.Context, context.CancelFunc) {
	grace := CleanupGrace
	if end, ok := parent.Value(graceDeadline{}).(*atomic.Pointer[time.Time]); ok {
		if deadline := end.Load(); deadline != nil {
			grace = time.Until(*deadline)
		}
	}
	parts := time.Duration(remaining)
	ctx, release := WithGrace(session, parent, grace/parts)
	if deadline, ok := ctx.Deadline(); ok && remaining > 1 {
		step, cancel := context.WithTimeout(ctx, time.Until(deadline)/parts)
		return step, func() { cancel(); release() }
	}
	return ctx, release
}
