// Package shutdown shares the cleanup budget after an IPC disconnect.
package shutdown

import (
	"context"
	"sync/atomic"
	"time"
)

const CleanupGrace = 500 * time.Millisecond

type graceDeadline struct{}

type budget struct {
	session context.Context
	grace   time.Duration
	end     atomic.Pointer[time.Time]
}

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
	b := &budget{session: session, grace: grace}
	stop := context.AfterFunc(session, func() {
		deadline := time.Now().Add(grace)
		b.end.Store(&deadline)
		time.AfterFunc(grace, cancel)
	})
	return context.WithValue(ctx, graceDeadline{}, b), func() {
		stop()
		cancel()
	}
}

// Share reserves time for the rest of a sequential cleanup. While connected,
// only an explicit deadline limits the operation. After a disconnect, divide
// the remaining grace instead of restarting the whole allowance.
func Share(session, parent context.Context, remaining int) (context.Context, context.CancelFunc) {
	grace := CleanupGrace
	if b, ok := parent.Value(graceDeadline{}).(*budget); ok {
		// Nested operations can split a share before disconnect, when
		// the parent has an allowance but no absolute end time yet.
		grace = b.grace
		if deadline := b.end.Load(); deadline != nil {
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

// ReserveCleanup leaves part of an existing shutdown budget for undoing
// a temporary mutation. An ordinary session can be canceled at any time,
// so its cleanup alone gets a bounded grace period.
func ReserveCleanup(ctx context.Context) (work, cleanup context.Context, release func()) {
	if b, ok := ctx.Value(graceDeadline{}).(*budget); ok {
		step, cancel := Share(b.session, ctx, 2)
		return step, ctx, cancel
	}
	cleanup, finish := WithGrace(ctx, context.WithoutCancel(ctx), CleanupGrace)
	if end, ok := ctx.Deadline(); ok {
		reserve := min(CleanupGrace, time.Until(end)/2)
		step, cancel := context.WithDeadline(ctx, end.Add(-reserve))
		return step, cleanup, func() { cancel(); finish() }
	}
	return ctx, cleanup, finish
}
