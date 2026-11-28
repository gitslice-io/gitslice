package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var commonShorthandFallbacks = map[string][]string{
	"n": {"limit", "dry-run"},
	"m": {"message", "title"},
	"r": {"recursive"},
	"R": {"recursive"},
	"l": {"long", "limit"},
	"f": {"force", "follow"},
	"q": {"quiet"},
	"v": {"verbose"},
	"d": {"delete", "description"},
}

// enhanceFlagError turns Cobra's unknown-flag errors into a structured
// invalid_flag user error with a closest-flag suggestion when available.
func enhanceFlagError(root *cobra.Command, args []string, err error) error {
	if err == nil || root == nil {
		return err
	}
	msg := err.Error()
	var unknownLong, unknownShort string
	switch {
	case strings.HasPrefix(msg, "unknown flag: --"):
		unknownLong = strings.TrimPrefix(msg, "unknown flag: --")
		if idx := strings.IndexByte(unknownLong, '='); idx >= 0 {
			unknownLong = unknownLong[:idx]
		}
	case strings.HasPrefix(msg, "unknown shorthand flag: '"):
		rest := strings.TrimPrefix(msg, "unknown shorthand flag: '")
		if idx := strings.IndexByte(rest, '\''); idx > 0 {
			unknownShort = rest[:idx]
		}
	default:
		return err
	}

	target := findTargetCommandForArgs(root, args)
	if target == nil {
		target = root
	}
	cmdPath := target.CommandPath()
	var suggestions []string
	if unknownShort != "" {
		suggestions = suggestForShorthand(target, unknownShort)
	} else if unknownLong != "" {
		suggestions = suggestForLongFlag(target, unknownLong)
	}

	hint := fmt.Sprintf("Run %s --help to list supported flags.", cmdPath)
	if len(suggestions) > 0 {
		hint = fmt.Sprintf("Did you mean %s? Run %s --help to list supported flags.", strings.Join(suggestions, " or "), cmdPath)
	}
	return userError("invalid_flag", msg, hint)
}

func findTargetCommandForArgs(root *cobra.Command, args []string) *cobra.Command {
	cur := root
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		var next *cobra.Command
		for _, sub := range cur.Commands() {
			if sub.Name() == arg {
				next = sub
				break
			}
			for _, alias := range sub.Aliases {
				if alias == arg {
					next = sub
					break
				}
			}
			if next != nil {
				break
			}
		}
		if next == nil {
			break
		}
		cur = next
	}
	return cur
}

func collectCommandFlagNames(cmd *cobra.Command) []string {
	seen := map[string]bool{}
	var names []string
	visit := func(fs *pflag.FlagSet) {
		if fs == nil {
			return
		}
		fs.VisitAll(func(f *pflag.Flag) {
			if f.Hidden || f.Name == "help" || seen[f.Name] {
				return
			}
			seen[f.Name] = true
			names = append(names, f.Name)
		})
	}
	for cur := cmd; cur != nil; cur = cur.Parent() {
		visit(cur.Flags())
		visit(cur.PersistentFlags())
	}
	return names
}

func suggestForShorthand(cmd *cobra.Command, short string) []string {
	available := map[string]bool{}
	for _, name := range collectCommandFlagNames(cmd) {
		available[name] = true
	}
	var out []string
	for _, candidate := range commonShorthandFallbacks[short] {
		if available[candidate] {
			out = append(out, "--"+candidate)
		}
	}
	return out
}

func suggestForLongFlag(cmd *cobra.Command, unknown string) []string {
	names := collectCommandFlagNames(cmd)
	bestDist := 3 // suggest only within edit distance <= 2
	var best []string
	for _, name := range names {
		d := levenshteinDistance(strings.ToLower(unknown), strings.ToLower(name))
		if d < bestDist {
			bestDist = d
			best = []string{"--" + name}
		} else if d == bestDist && d <= 2 {
			best = append(best, "--"+name)
		}
	}
	if len(best) > 2 {
		best = best[:2]
	}
	return best
}

func levenshteinDistance(a, b string) int {
	if a == b {
		return 0
	}
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := 0; j <= len(b); j++ {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}
