package shutdown

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// Exercise callback lag deterministically. Hiding the underlying context's
// private values makes context.AfterFunc use this scheduler.
type delayedDisconnect struct{ context.Context }

func (d delayedDisconnect) Value(any) any { return nil }

func (d delayedDisconnect) AfterFunc(f func()) func() bool {
	return context.AfterFunc(d.Context, func() {
		time.Sleep(100 * time.Millisecond)
		f()
	})
}

func TestShareUsesOneDisconnectDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, disconnect := context.WithCancel(t.Context())
		defer disconnect()
		cleanup, finish := WithGrace(session, context.WithoutCancel(session), CleanupGrace)
		defer finish()
		first, stop := Share(delayedDisconnect{session}, cleanup, 2)
		defer stop()
		// No timer should start while connected.
		time.Sleep(time.Second)
		start := time.Now()
		disconnect()
		<-first.Done()
		if got := time.Since(start); got != CleanupGrace/2 {
			t.Fatalf("delayed callback moved first cutoff to %v", got)
		}
		second, release := Share(session, cleanup, 2)
		defer release()
		<-second.Done()
		if got := time.Since(start); got != 3*CleanupGrace/4 {
			t.Fatalf("share did not split remaining time: %v", got)
		}
		<-cleanup.Done()
		if got := time.Since(start); got != CleanupGrace {
			t.Fatalf("total cleanup time: %v", got)
		}
	})
}

func TestShareHonorsEarlierSessionDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		session, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer stop()
		cleanup, finish := WithGrace(session, context.WithoutCancel(session), CleanupGrace)
		defer finish()
		work, release := Share(session, cleanup, 2)
		defer release()
		<-work.Done()
		if got := time.Since(start); got != 50*time.Millisecond {
			t.Fatalf("first explicit deadline: %v", got)
		}
		<-cleanup.Done()
		if got := time.Since(start); got != 100*time.Millisecond {
			t.Fatalf("cleanup explicit deadline: %v", got)
		}
	})
}
