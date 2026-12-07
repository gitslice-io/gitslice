package schema

import (
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"gitslice.io/gitslice/cli/clibase"
)

// HelpTopic describes a CLI help topic included in `gs schema` output.
type HelpTopic struct {
	Name    string
	Summary string
}

// Deps supplies optional root command construction and help topic metadata.
type Deps struct {
	// BuildRoot optionally constructs a fresh root Cobra command tree.
	// When nil, cmd.Root() is inspected directly.
	BuildRoot func() *cobra.Command
	// HelpTopics lists the help topics emitted under "help_topics".
	HelpTopics []HelpTopic
}

// NewCommand builds `gs schema`, which describes every command for agents.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	schemaCmd := &cobra.Command{
		Use:   "schema [command...]",
		Short: "Print the machine-readable CLI schema (optionally filtered to a command prefix)",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			root := cmd.Root()
			if deps.BuildRoot != nil {
				root = deps.BuildRoot()
			}
			payload, err := BuildSchema(root, deps.HelpTopics, args)
			if err != nil {
				return err
			}
			return app.WriteJSONOutput(*opts, payload)
		},
	}

	return schemaCmd
}

// BuildSchema constructs the v1 machine-readable CLI schema payload from root.
func BuildSchema(root *cobra.Command, helpTopics []HelpTopic, filter []string) (map[string]any, error) {
	commands := CommandsFromRoot(root)
	if len(filter) > 0 {
		commands = FilterCommands(commands, filter)
		if len(commands) == 0 {
			return nil, clibase.UserError(
				"not_found",
				"no command matching "+strings.Join(filter, " "),
				"Run gs schema to inspect all available commands.",
			)
		}
	}
	payload := map[string]any{
		"schema_version": "v1",
		"global_flags":   GlobalFlags(root),
		"commands":       commands,
		"help_topics":    helpTopicSchema(helpTopics),
		"error_output": map[string]any{
			"stream": "stderr",
			"shape": map[string]any{
				"error": map[string]string{
					"code":                "stable snake_case error code",
					"message":             "human-readable message",
					"hint":                "optional next action",
					"remediation_command": "optional suggested CLI command to recover",
					"remediation_url":     "optional web URL to recover",
					"retriable":           "boolean",
				},
			},
		},
	}
	if len(filter) > 0 {
		payload["filter"] = strings.Join(filter, " ")
	}
	return payload, nil
}

// FilterCommands filters schema command entries by a command path prefix.
func FilterCommands(commands []map[string]any, filter []string) []map[string]any {
	tokens := make([]string, 0, len(filter))
	for _, f := range filter {
		for _, part := range strings.Fields(strings.ToLower(strings.TrimSpace(f))) {
			tokens = append(tokens, part)
		}
	}
	if len(tokens) > 0 && tokens[0] == "gs" {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return commands
	}
	prefix := "gs " + strings.Join(tokens, " ")
	matchesPath := func(use string) bool {
		// Strip argument placeholders after command tokens by taking leading word tokens.
		lower := strings.ToLower(strings.TrimSpace(use))
		if lower == prefix || strings.HasPrefix(lower, prefix+" ") {
			return true
		}
		return false
	}
	var out []map[string]any
	for _, entry := range commands {
		use, _ := entry["use"].(string)
		if matchesPath(use) {
			out = append(out, entry)
			continue
		}
		if aliases, ok := entry["aliases"].([]string); ok {
			for _, a := range aliases {
				if matchesPath(a) {
					out = append(out, entry)
					break
				}
			}
		}
	}
	return out
}

// GlobalFlags extracts the non-hidden persistent flags declared on root.
func GlobalFlags(root *cobra.Command) []map[string]any {
	var flags []map[string]any
	root.PersistentFlags().VisitAll(func(flag *pflag.Flag) {
		if flag.Hidden || flag.Name == "help" {
			return
		}
		entry := map[string]any{
			"name":        "--" + flag.Name,
			"description": flag.Usage,
		}
		if flag.Shorthand != "" && flag.ShorthandDeprecated == "" {
			entry["shorthand"] = "-" + flag.Shorthand
		}
		if flag.Name == "format" {
			entry["values"] = []string{"text", "json", "medium"}
			entry["default"] = flag.DefValue
		}
		flags = append(flags, entry)
	})
	return flags
}

func helpTopicSchema(topics []HelpTopic) []map[string]string {
	out := make([]map[string]string, 0, len(topics))
	for _, topic := range topics {
		out = append(out, map[string]string{
			"name":    topic.Name,
			"summary": topic.Summary,
		})
	}
	return out
}

// CommandsFromRoot walks root's Cobra command tree and builds schema entries.
func CommandsFromRoot(root *cobra.Command) []map[string]any {
	var commands []map[string]any
	var walk func(ancestors []*cobra.Command, cmd *cobra.Command)
	walk = func(ancestors []*cobra.Command, cmd *cobra.Command) {
		if cmd == nil || cmd.Hidden || clibase.IsSchemaExcludedCommand(cmd) {
			return
		}
		chain := append(append([]*cobra.Command(nil), ancestors...), cmd)
		if !clibase.IsSchemaGroupCommand(cmd) {
			commands = append(commands, buildCommandEntry(root, chain))
		}
		if clibase.IsSchemaCollapsedCommand(cmd) {
			return
		}
		for _, child := range cmd.Commands() {
			walk(chain, child)
		}
	}
	for _, child := range root.Commands() {
		walk(nil, child)
	}
	return commands
}

func buildCommandEntry(root *cobra.Command, chain []*cobra.Command) map[string]any {
	cmd := chain[len(chain)-1]
	use := CommandUse(root, chain)
	summary := strings.TrimSpace(cmd.Short)
	if override := strings.TrimSpace(cmd.Annotations[clibase.SchemaSummaryAnnotation]); override != "" {
		summary = override
	}
	entry := map[string]any{
		"use":           use,
		"summary":       summary,
		"writes_stdout": true,
	}
	if aliases := CommandAliases(root, chain); len(aliases) > 0 {
		entry["aliases"] = aliases
	}
	if args := ParseCommandArgs(cmd, use); len(args) > 0 {
		entry["args"] = args
	}
	if flags := CollectCommandFlags(chain); len(flags) > 0 {
		entry["flags"] = flags
	}
	if output, ok := ResolveMachineOutput(root, chain, cmd); ok {
		entry["machine_output"] = output
	}
	return entry
}

// CommandCanonicalPath returns the space-separated canonical command path starting with root.Name().
func CommandCanonicalPath(root *cobra.Command, chain []*cobra.Command) string {
	parts := make([]string, 0, len(chain)+1)
	parts = append(parts, root.Name())
	for _, c := range chain {
		parts = append(parts, c.Name())
	}
	return strings.Join(parts, " ")
}

// CommandUse returns the full usage string for chain, honoring any SchemaUseAnnotation override.
func CommandUse(root *cobra.Command, chain []*cobra.Command) string {
	cmd := chain[len(chain)-1]
	if override := strings.TrimSpace(cmd.Annotations[clibase.SchemaUseAnnotation]); override != "" {
		return override
	}
	parts := make([]string, 0, len(chain)+1)
	parts = append(parts, root.Name())
	for i := 0; i < len(chain)-1; i++ {
		parts = append(parts, chain[i].Name())
	}
	parts = append(parts, strings.TrimSpace(cmd.Use))
	return strings.Join(parts, " ")
}

// CommandAliases returns all expanded alias invocation strings for chain.
func CommandAliases(root *cobra.Command, chain []*cobra.Command) []string {
	cmd := chain[len(chain)-1]
	if clibase.IsSchemaCollapsedCommand(cmd) {
		return nil
	}
	tail := strings.TrimPrefix(strings.TrimSpace(cmd.Use), cmd.Name())
	tuples := [][]string{{root.Name()}}
	for _, c := range chain {
		names := append([]string{c.Name()}, c.Aliases...)
		next := make([][]string, 0, len(tuples)*len(names))
		for _, prefix := range tuples {
			for _, name := range names {
				row := make([]string, 0, len(prefix)+1)
				row = append(row, prefix...)
				row = append(row, name)
				next = append(next, row)
			}
		}
		tuples = next
	}
	if len(tuples) <= 1 {
		return nil
	}
	aliases := make([]string, 0, len(tuples)-1)
	for _, tuple := range tuples[1:] {
		aliases = append(aliases, strings.Join(tuple, " ")+tail)
	}
	return aliases
}

// CollectCommandFlags gathers all non-hidden local and inherited persistent flags for chain.
func CollectCommandFlags(chain []*cobra.Command) []string {
	var out []string
	seen := make(map[string]bool)
	visit := func(fs *pflag.FlagSet) {
		fs.VisitAll(func(flag *pflag.Flag) {
			if flag.Hidden || flag.Name == "help" {
				return
			}
			longName := "--" + flag.Name
			if !seen[longName] {
				seen[longName] = true
				out = append(out, longName)
			}
			if flag.Shorthand != "" && flag.ShorthandDeprecated == "" {
				shortName := "-" + flag.Shorthand
				if !seen[shortName] {
					seen[shortName] = true
					out = append(out, shortName)
				}
			}
		})
	}
	for i := 0; i < len(chain)-1; i++ {
		visit(chain[i].PersistentFlags())
	}
	last := chain[len(chain)-1]
	visit(last.PersistentFlags())
	visit(last.Flags())
	return out
}
