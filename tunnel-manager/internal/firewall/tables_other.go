//go:build !linux && !simhost

package firewall

import "context"

func Check(context.Context, string, bool, uint64) error        { return errLinuxRequired }
func CheckRemoval(context.Context, string, bool, uint64) error { return errLinuxRequired }
func CheckRules(context.Context, string, bool, *Config) error  { return errLinuxRequired }
func ReleaseGuards(context.Context, string, bool) error        { return errLinuxRequired }
func Guard(context.Context, string, bool) error                { return errLinuxRequired }
func BlockOwned(context.Context, context.Context, string, bool, uint64) error {
	return errLinuxRequired
}
func Matches(context.Context, string, bool, uint64, *Config) bool       { return false }
func Apply(context.Context, string, bool, uint64, *Config) error        { return errLinuxRequired }
func ApplyGuarded(context.Context, string, bool, uint64, *Config) error { return errLinuxRequired }
func Remove(context.Context, string, bool, uint64) error                { return errLinuxRequired }
func RemoveGuarded(context.Context, string, bool, uint64) error         { return errLinuxRequired }
func CheckReply(context.Context, context.Context, string, func(string) error) error {
	return errLinuxRequired
}
func RecoverReply(context.Context, string, string) error { return errLinuxRequired }
