package linktag

import (
	"context"
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCanceledTagChanges(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tag, err := Attach(ctx, t.Context(), 0, "missing")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("attach: %v", err)
	}
	if err := Remove(ctx, tag); !errors.Is(err, context.Canceled) {
		t.Fatalf("remove: %v", err)
	}
}

func TestAttachFailureCleansUpOnlyUnconfirmedTags(t *testing.T) {
	cleanupErr := errors.New("cleanup failed")
	remove := func(ctx context.Context, tag string) error {
		if ctx.Err() != nil || tag != "generated" {
			t.Fatalf("unexpected cleanup of %q: %v", tag, ctx.Err())
		}
		return cleanupErr
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		err := attachFailure(t.Context(), "generated", cause, remove)
		if !errors.Is(err, cause) || !errors.Is(err, cleanupErr) {
			t.Fatalf("lost acknowledgement: %v", err)
		}
	}
	collision := errors.Join(context.Canceled, unix.EEXIST)
	if err := attachFailure(t.Context(), "foreign", collision, remove); !errors.Is(err, unix.EEXIST) {
		t.Fatalf("name collision: %v", err)
	}
}
