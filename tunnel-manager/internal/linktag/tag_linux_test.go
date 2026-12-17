package linktag

import (
	"context"
	"errors"
	"testing"
)

func TestCanceledTagChanges(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tag, err := Attach(ctx, 0, "missing")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("attach: %v", err)
	}
	if err := Remove(ctx, tag); !errors.Is(err, context.Canceled) {
		t.Fatalf("remove: %v", err)
	}
}
