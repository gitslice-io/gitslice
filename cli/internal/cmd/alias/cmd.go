package alias

import (
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
)

// EntryOutput is the structured JSON representation of a single local command alias.
type EntryOutput struct {
	Name      string `json:"name"`
	Expansion string `json:"expansion"`
}

// NewCommand builds the `gs alias` command group.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	aliasCmd := &cobra.Command{
		Use:   "alias",
		Short: "Manage local command aliases",
		RunE:  clibase.RequireSubcommand("alias"),
	}
	clibase.MarkSchemaGroup(aliasCmd)
	aliasListCmd := &cobra.Command{
		Use:   "list",
		Short: "List local command aliases",
		Args:  clibase.NoArgs("gs alias list"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runList(app, *opts)
		},
	}
	aliasSetCmd := &cobra.Command{
		Use:   "set <name> <command>",
		Short: "Create or update a local command alias",
		Args:  clibase.ExactArgs(2, "gs alias set <name> '<command>'"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSet(app, *opts, cmd.Root(), args[0], args[1])
		},
	}
	aliasDeleteCmd := &cobra.Command{
		Use:     "delete <name>",
		Aliases: []string{"remove", "rm"},
		Short:   "Delete a local command alias",
		Args:    clibase.ExactArgs(1, "gs alias delete <name>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDelete(app, *opts, args[0])
		},
	}
	aliasCmd.AddCommand(aliasListCmd, aliasSetCmd, aliasDeleteCmd)

	return aliasCmd
}

// ExpandArgs expands the first non-global-flag command token in args if it
// matches a user-configured alias and is not a reserved built-in command name.
func ExpandArgs(app clibase.App, args []string) ([]string, error) {
	return ExpandArgsWithReserved(app, args, DefaultReservedNames())
}

// ExpandArgsWithReserved behaves like ExpandArgs using the supplied set of
// reserved built-in command names (falling back to DefaultReservedNames when nil).
func ExpandArgsWithReserved(app clibase.App, args []string, reserved map[string]bool) ([]string, error) {
	idx := ExpansionIndex(args)
	if idx < 0 {
		return args, nil
	}
	if reserved == nil {
		reserved = DefaultReservedNames()
	}
	name := args[idx]
	if reserved[name] {
		return args, nil
	}
	cfg, err := app.ReadPartialUserConfig()
	if err != nil {
		return nil, err
	}
	expansion, ok := cfg.Aliases[name]
	if !ok {
		return args, nil
	}
	parts, err := SplitExpansion(expansion)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, clibase.UserError("invalid_alias", "alias "+name+" has an empty expansion", "Run gs alias set "+name+" '<command>' to replace it.")
	}
	expanded := make([]string, 0, len(args)-1+len(parts))
	expanded = append(expanded, args[:idx]...)
	expanded = append(expanded, parts...)
	expanded = append(expanded, args[idx+1:]...)
	return expanded, nil
}

// ExpansionIndex returns the index of the command token in args after leading
// global flags, or -1 if no command token is present.
func ExpansionIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return i + 1
			}
			return -1
		}
		if !strings.HasPrefix(arg, "-") {
			return i
		}
		switch {
		case arg == "--format" || arg == "--json" || arg == "--jq" || arg == "--template":
			i++
		case strings.HasPrefix(arg, "--format=") || strings.HasPrefix(arg, "--json=") || strings.HasPrefix(arg, "--jq=") || strings.HasPrefix(arg, "--template=") || strings.HasPrefix(arg, "--insecure="):
		case arg == "--quiet" || arg == "--non-interactive" || arg == "--no-color" || arg == "--verbose" || arg == "--debug" || arg == "--trace" || arg == "--insecure":
		default:
			return i
		}
	}
	return -1
}

func runList(app clibase.App, opts clibase.Options) error {
	cfg, err := app.ReadPartialUserConfig()
	if err != nil {
		return err
	}
	entries := aliasEntries(cfg.Aliases)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"aliases": entries})
	}
	if opts.Quiet {
		return nil
	}
	if len(entries) == 0 {
		fmt.Fprintln(app.Stdout(), "no aliases configured")
		return nil
	}
	for _, entry := range entries {
		fmt.Fprintf(app.Stdout(), "%s: %s\n", entry.Name, entry.Expansion)
	}
	return nil
}

func runSet(app clibase.App, opts clibase.Options, root *cobra.Command, name, expansion string) error {
	name = strings.TrimSpace(name)
	expansion = strings.TrimSpace(expansion)
	if err := ValidateName(name); err != nil {
		return err
	}
	if ReservedNames(root)[name] {
		return clibase.UserError("reserved_alias", "alias "+name+" conflicts with a built-in command", "Choose a different alias name.")
	}
	if parts, err := SplitExpansion(expansion); err != nil {
		return err
	} else if len(parts) == 0 {
		return clibase.UserError("invalid_alias", "alias expansion cannot be empty", "Pass a command such as 'status --json'.")
	}
	cfg, err := app.ReadPartialUserConfig()
	if err != nil {
		return err
	}
	if cfg.Aliases == nil {
		cfg.Aliases = map[string]string{}
	}
	cfg.Aliases[name] = expansion
	if err := app.WriteUserConfig(cfg); err != nil {
		return err
	}
	entry := EntryOutput{Name: name, Expansion: expansion}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, entry)
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "set alias %s: %s\n", name, expansion)
	return nil
}

func runDelete(app clibase.App, opts clibase.Options, name string) error {
	name = strings.TrimSpace(name)
	if err := ValidateName(name); err != nil {
		return err
	}
	cfg, err := app.ReadPartialUserConfig()
	if err != nil {
		return err
	}
	if _, ok := cfg.Aliases[name]; !ok {
		return clibase.UserError("unknown_alias", "unknown alias "+name, "Run gs alias list to inspect configured aliases.")
	}
	delete(cfg.Aliases, name)
	if len(cfg.Aliases) == 0 {
		cfg.Aliases = nil
	}
	if err := app.WriteUserConfig(cfg); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"name": name, "deleted": true})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "deleted alias %s\n", name)
	return nil
}

func aliasEntries(aliases map[string]string) []EntryOutput {
	entries := make([]EntryOutput, 0, len(aliases))
	for name, expansion := range aliases {
		entries = append(entries, EntryOutput{Name: name, Expansion: expansion})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})
	return entries
}

// ValidateName verifies that an alias name is non-empty and uses only allowed characters.
func ValidateName(name string) error {
	if name == "" {
		return clibase.UserError("invalid_alias", "alias name cannot be empty", "Use letters, numbers, dash, or underscore.")
	}
	if strings.HasPrefix(name, "-") {
		return clibase.UserError("invalid_alias", "alias name cannot start with '-'", "Use letters, numbers, dash, or underscore.")
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return clibase.UserError("invalid_alias", "alias name contains unsupported characters: "+name, "Use letters, numbers, dash, or underscore.")
	}
	return nil
}

var baseReservedAliasNames = []string{
	"account", "agent", "alias", "auth", "auto", "automation", "blame", "bottom",
	"browse", "cache", "cfg", "changeset", "checkpoint", "ci", "claims", "completion",
	"config", "context", "create", "cs", "ctx", "deps", "detach", "diff", "doctor",
	"down", "feedback", "fetch", "file", "fork", "fs", "group", "help", "hooks",
	"import", "init", "insert", "intent", "log", "mcp", "migrate", "modify", "mount",
	"mountd", "move", "onboard", "policy", "reorder", "repo", "repository", "restore",
	"rewind", "rpc", "runner", "schema", "search", "secret", "shell", "show", "skill",
	"slice", "slices", "st", "status", "submit", "switch", "sync", "tag", "top",
	"unmount", "up", "update-dependents", "upgrade", "validate", "version",
	"workspace", "ws", "__complete", "__completeNoDesc",
}

// DefaultReservedNames returns a fresh map of baseline built-in command names
// that cannot be shadowed by user aliases.
func DefaultReservedNames() map[string]bool {
	reserved := make(map[string]bool, len(baseReservedAliasNames)+16)
	for _, name := range baseReservedAliasNames {
		reserved[name] = true
	}
	return reserved
}

// ReservedNames returns the baseline built-in command names merged with all
// command names and aliases registered on root (when non-nil).
func ReservedNames(root *cobra.Command) map[string]bool {
	reserved := DefaultReservedNames()
	if root == nil {
		return reserved
	}
	for _, cmd := range root.Commands() {
		if n := strings.TrimSpace(cmd.Name()); n != "" {
			reserved[n] = true
		}
		for _, a := range cmd.Aliases {
			if trimmed := strings.TrimSpace(a); trimmed != "" {
				reserved[trimmed] = true
			}
		}
	}
	return reserved
}

// SplitExpansion tokenizes an alias expansion string using shell-like quoting.
func SplitExpansion(value string) ([]string, error) {
	var parts []string
	var current strings.Builder
	var quote rune
	escaped := false
	flush := func() {
		if current.Len() == 0 {
			return
		}
		parts = append(parts, current.String())
		current.Reset()
	}
	for _, r := range strings.TrimSpace(value) {
		if escaped {
			current.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
				continue
			}
			current.WriteRune(r)
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
		case ' ', '\t', '\n', '\r':
			flush()
		default:
			current.WriteRune(r)
		}
	}
	if escaped {
		current.WriteRune('\\')
	}
	if quote != 0 {
		return nil, clibase.UserError("invalid_alias", "alias expansion has an unterminated quote", "Close the quote or remove it.")
	}
	flush()
	return parts, nil
}
