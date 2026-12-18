package iputil

import (
	"context"
	"errors"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/netlinkctx"
)

// Scope lookups run during admission and again during a device write. Use
// one cancellable lookup instead of a dump of every interface in the namespace.
func zoneIndex(ctx context.Context, index int, name string) (uint32, error) {
	link, err := netlinkctx.Link(ctx, index, name)
	if err != nil {
		return 0, err
	}
	if index == 0 && link.Attrs().Name != name {
		return 0, errors.New("interface zone requires a primary name")
	}
	return uint32(link.Attrs().Index), nil
}
