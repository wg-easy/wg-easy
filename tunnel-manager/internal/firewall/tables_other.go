//go:build !linux

package firewall

import (
	"context"
	"errors"
)

var errLinuxRequired = errors.New("per-client filtering requires Linux")

func Check(context.Context, string, bool, uint64) error                 { return errLinuxRequired }
func Guard(context.Context, string, bool) error                         { return errLinuxRequired }
func BlockOwned(context.Context, string, bool, uint64) error            { return errLinuxRequired }
func Matches(context.Context, string, bool, uint64, *Config) bool       { return false }
func Apply(context.Context, string, bool, uint64, *Config) error        { return errLinuxRequired }
func ApplyGuarded(context.Context, string, bool, uint64, *Config) error { return errLinuxRequired }
func Remove(context.Context, string, bool, uint64) error                { return errLinuxRequired }
func CheckReply(context.Context, string) error                          { return errLinuxRequired }
func CheckPostUpGuard(context.Context, bool) error                      { return errLinuxRequired }
func InstallPostUpGuard(context.Context, string, bool, uint64, func() error) error {
	return errLinuxRequired
}
func RemovePostUpGuard(string, bool, uint64) error { return errLinuxRequired }
