//go:build simhost

package firewall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wg-easy/wg-easy/tunnel-manager/internal/simhost"
)

func checkTool(binary string) error { return simhost.Fault(binary) }

// Keep the filter table as the literal -S listing. The same code that
// reads Linux listings determines ownership, guard order and client policy.
// Unsupported xtables commands fail instead of reaching the real host.
func command(ctx context.Context, binary, input string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := checkTool(binary); err != nil {
		return "", err
	}
	tool := strings.TrimSuffix(binary, "-restore")
	if len(args) >= 4 && args[0] == "-t" && (args[1] == "raw" || args[1] == "mangle") {
		tool += "-" + args[1]
		binary, args = tool, args[2:]
	}
	path := filepath.Join(simhost.Dir, tool)
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	lines := strings.FieldsFunc(string(data), func(r rune) bool { return r == '\n' })
	if len(args) > 1 && args[0] == "-C" {
		if !slices.Contains(lines, "-A "+strings.Join(args[1:], " ")) {
			return "", errRuleMissing
		}
		return "", nil
	}
	if len(args) == 2 && args[0] == "-S" {
		var listing []string
		for _, line := range lines {
			if strings.HasPrefix(line, "-A "+args[1]+" ") {
				listing = append(listing, line)
			}
		}
		return strings.Join(listing, "\n"), nil
	}
	if slices.Equal(args, []string{"-S"}) {
		return string(data), nil
	}
	if len(args) == 3 && args[0] == "-n" && args[1] == "-L" {
		refs := 0
		for _, line := range lines {
			if strings.HasSuffix(line, " -j "+args[2]) || strings.HasSuffix(line, " -g "+args[2]) {
				refs++
			}
		}
		return fmt.Sprintf("Chain %s (%d references)", args[2], refs), nil
	}
	if binary == tool {
		input = strings.Join(args, " ")
	}
	effect := tool
	for line := range strings.SplitSeq(input, "\n") {
		if line == "" || line == "*filter" || line == "COMMIT" || strings.HasPrefix(line, ":") {
			continue
		}
		action, rest, _ := strings.Cut(line, " ")
		switch action {
		case "-A":
			lines = append(lines, line)
		case "-I":
			lines = slices.Insert(lines, 0, "-A "+rest)
		case "-N":
			effect = tool + "-new-chain"
			lines = append(lines, line)
		case "-F":
			lines = slices.DeleteFunc(lines, func(s string) bool { return strings.HasPrefix(s, "-A "+rest+" ") })
		case "-D", "-X":
			target := "-A " + rest
			if action == "-X" {
				if err := simhost.Fault(tool + "-delete-chain"); err != nil {
					return "", err
				}
				target = "-N " + rest
			}
			index := slices.Index(lines, target)
			if index < 0 {
				return "", fmt.Errorf("%s missing %s", tool, target)
			}
			lines = slices.Delete(lines, index, index+1)
		default:
			return "", fmt.Errorf("unsupported %s command %q", binary, line)
		}
	}
	if slices.Contains(args, "--test") {
		return "", nil
	}
	return "", simhost.Effect(effect, "commit", func() error {
		return os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0600)
	})
}
