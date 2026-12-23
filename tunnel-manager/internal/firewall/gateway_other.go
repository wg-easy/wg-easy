//go:build !linux && !simhost

package firewall

import (
	"context"
	"errors"
)

var errLinuxRequired = errors.New("per-client filtering requires Linux")

func CheckPostUpGuard(context.Context, string, bool, bool, uint64) error { return errLinuxRequired }
func CheckGatewayTables(context.Context, bool, bool) error               { return errLinuxRequired }
func (*GatewayFilter) CheckRemoval(context.Context, string) error        { return errLinuxRequired }
func InstallPostUpGuard(context.Context, string, bool, bool, uint64, func() error) error {
	return errLinuxRequired
}
func RemovePostUpGuard(context.Context, string, bool, bool, uint64) error { return errLinuxRequired }
