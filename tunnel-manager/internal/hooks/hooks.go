// Package hooks runs the administrator's server hooks with wg-easy's Bash environment.
package hooks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ErrNotStarted means the hook supervisor never launched the command.
var ErrNotStarted = errors.New("hook did not start")

// An invalid saved command cannot be retried by a subsequent teardown session.
var ErrInvalidCommand = fmt.Errorf("%w: hook contains a NUL byte", ErrNotStarted)

// ErrUnconfirmedGroup requires the operator to stop any surviving hook processes.
var ErrUnconfirmedGroup = errors.New("hook supervisor stopped before confirming completion. Stop any surviving hook processes, inspect their effects, then explicitly restart the tunnel")

type Commands struct {
	PreUp    string `json:"preUp"`
	PostUp   string `json:"postUp"`
	PreDown  string `json:"preDown"`
	PostDown string `json:"postDown"`
}

type Environment struct {
	Table       string `json:"table"`
	MTU         int    `json:"mtu,omitempty"`
	Amnezia     bool   `json:"amnezia,omitempty"`
	DisableIPv6 bool   `json:"disableIpv6"`
}

// Read the complete script before executing it, so a broken pipe cannot run a
// partial hook. Restore the stdin and command string hooks see under bash -c.
const bashHook = `IFS= read -r -d '' BASH_EXECUTION_STRING && eval "$BASH_EXECUTION_STRING" </dev/null`

func ValidateCommand(command string) error {
	if strings.IndexByte(command, 0) >= 0 {
		return ErrInvalidCommand
	}
	return nil
}

func (e Environment) Run(ctx context.Context, phase, command, name, configDir string, journal *os.File) error {
	if command == "" {
		return nil
	}
	if err := ValidateCommand(command); err != nil {
		return fmt.Errorf("%s for %s: %w", phase, name, err)
	}
	tool := "wg"
	if e.Amnezia {
		tool = "awg"
	}
	// Deprecated wg-quick helpers used by existing administrator hooks.
	preamble := `set -eo pipefail
shopt -s extglob
cmd() { echo "[#] $*" >&2; "$@"; }
get_fwmark() {
	local fwmark
	fwmark=$(` + tool + ` show "$INTERFACE" fwmark) || return 1
	[[ -n $fwmark && $fwmark != off ]] || return 1
	printf -v "$1" '%d' "$fwmark"
}
`
	// Bash uses LF for command boundaries, including for hooks saved by a Windows client.
	script := strings.NewReplacer("\r\n", "\n", "\r", "\n", "%i", name).Replace(command)
	env := append(os.Environ(), "LC_ALL=C", "INTERFACE="+name, "TABLE="+e.Table, "MTU="+configuredMTU(e.MTU), "CONFIG_FILE="+filepath.Join(configDir, name+".conf"))
	if phase == "PreDown" || phase == "PostDown" {
		env = append(env, "DISABLE_IPV6="+strconv.FormatBool(e.DisableIPv6))
	}
	// A custom command may print credentials. Keep its output out of IPC and logs.
	if err := runHook(ctx, strings.NewReader(preamble+script+"\x00"), env, journal); err != nil {
		return fmt.Errorf("%s for %s: %w", phase, name, err)
	}
	return nil
}
