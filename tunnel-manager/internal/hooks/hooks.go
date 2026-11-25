// Package hooks runs the administrator's server hooks with wg-easy's Bash environment.
package hooks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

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

var lineBreaks = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func (e Environment) Run(ctx context.Context, phase, command, name, configDir string, journal *os.File) error {
	if command == "" {
		return nil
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
	// Bash receives one configuration line, including for journaled down hooks.
	line := strings.ReplaceAll(lineBreaks.Replace(command), "%i", name)
	env := append(os.Environ(), "LC_ALL=C", "INTERFACE="+name, "TABLE="+e.Table, "MTU="+configuredMTU(e.MTU), "CONFIG_FILE="+filepath.Join(configDir, name+".conf"))
	if phase == "PreDown" || phase == "PostDown" {
		env = append(env, "DISABLE_IPV6="+strconv.FormatBool(e.DisableIPv6))
	}
	// A custom command may print credentials. Keep its output out of IPC and logs.
	if err := runHook(ctx, preamble+line, env, journal); err != nil {
		return fmt.Errorf("%s for %s: %w", phase, name, err)
	}
	return nil
}
