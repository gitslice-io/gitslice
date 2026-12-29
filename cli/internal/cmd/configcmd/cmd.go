package configcmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/friction"
	"gitslice.io/gitslice/cli/internal/transcripts"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/workflowspec"
)

// Output is the structured JSON representation of `gs config list` / `gs config set`.
type Output = output

type output struct {
	ConfigPath          string `json:"config_path"`
	ServerAddr          string `json:"server_addr,omitempty"`
	SubjectID           string `json:"subject_id,omitempty"`
	TokenPresent        bool   `json:"token_present"`
	AttachConversation  *bool  `json:"attach_conversation,omitempty"`
	ConversationMode    string `json:"conversation_mode,omitempty"`
	ConversationHarness string `json:"conversation_harness,omitempty"`
	LocalCI             *bool  `json:"local_ci,omitempty"`
	LocalCICPUs         string `json:"local_ci_cpus,omitempty"`
	LocalCIMemory       string `json:"local_ci_memory,omitempty"`
	FeedbackPrompt      string `json:"feedback_prompt,omitempty"`
}

// NewCommand builds the `gs config` command group.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	configCmd := &cobra.Command{
		Use:     "config",
		Aliases: []string{"cfg"},
		Short:   "Manage local CLI configuration",
		RunE:    clibase.RequireSubcommand("config"),
	}
	clibase.MarkSchemaGroup(configCmd)
	configListCmd := &cobra.Command{
		Use:   "list",
		Short: "List local CLI configuration",
		Args:  clibase.NoArgs("gs config list"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runList(app, *opts)
		},
	}
	configGetCmd := &cobra.Command{
		Use:   "get <key>",
		Short: "Get one local CLI configuration value",
		Args:  clibase.ExactArgs(1, "gs config get <key>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGet(app, *opts, args[0])
		},
	}
	configSetCmd := &cobra.Command{
		Use:   "set <key> <value>",
		Short: "Set one local CLI configuration value",
		Args:  clibase.ExactArgs(2, "gs config set <key> <value>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSet(app, *opts, args[0], args[1])
		},
	}
	configCmd.AddCommand(configListCmd, configGetCmd, configSetCmd)
	return configCmd
}

func runList(app clibase.App, opts clibase.Options) error {
	out, err := buildOutput(app)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "config_path: %s\n", out.ConfigPath)
	if out.ServerAddr != "" {
		fmt.Fprintf(app.Stdout(), "server_addr: %s\n", out.ServerAddr)
	}
	if out.SubjectID != "" {
		fmt.Fprintf(app.Stdout(), "subject_id: %s\n", out.SubjectID)
	}
	fmt.Fprintf(app.Stdout(), "token_present: %t\n", out.TokenPresent)
	if out.AttachConversation != nil {
		fmt.Fprintf(app.Stdout(), "attach_conversation: %t\n", *out.AttachConversation)
	}
	if out.ConversationMode != "" {
		fmt.Fprintf(app.Stdout(), "conversation_mode: %s\n", out.ConversationMode)
	}
	if out.ConversationHarness != "" {
		fmt.Fprintf(app.Stdout(), "conversation_harness: %s\n", out.ConversationHarness)
	}
	if out.LocalCI != nil {
		fmt.Fprintf(app.Stdout(), "local_ci: %t\n", *out.LocalCI)
	}
	if out.LocalCICPUs != "" {
		fmt.Fprintf(app.Stdout(), "local_ci_cpus: %s\n", out.LocalCICPUs)
	}
	if out.LocalCIMemory != "" {
		fmt.Fprintf(app.Stdout(), "local_ci_memory: %s\n", out.LocalCIMemory)
	}
	if out.FeedbackPrompt != "" {
		fmt.Fprintf(app.Stdout(), "feedback_prompt: %s\n", out.FeedbackPrompt)
	}
	return nil
}

func runGet(app clibase.App, opts clibase.Options, key string) error {
	out, err := buildOutput(app)
	if err != nil {
		return err
	}
	key = strings.TrimSpace(key)
	var value any
	switch key {
	case "config_path":
		value = out.ConfigPath
	case "server_addr":
		value = out.ServerAddr
	case "subject_id":
		value = out.SubjectID
	case "token_present":
		value = out.TokenPresent
	case "attach_conversation":
		value = out.AttachConversation != nil && *out.AttachConversation
	case "conversation_mode":
		if out.ConversationMode != "" {
			value = out.ConversationMode
		} else {
			value = "messages"
		}
	case "conversation_harness":
		value = out.ConversationHarness
	case "local_ci":
		value = out.LocalCI != nil && *out.LocalCI
	case "local_ci_cpus":
		value = out.LocalCICPUs
	case "local_ci_memory":
		value = out.LocalCIMemory
	case "feedback_prompt":
		if out.FeedbackPrompt != "" {
			value = out.FeedbackPrompt
		} else {
			value = friction.ModeAsk
		}
	case "token":
		return clibase.UserError("secret_config_key", "token is secret and cannot be printed by config", "Run gs auth token only when a script needs the bearer token, or gs auth status for non-secret auth state.")
	default:
		return clibase.UserError("unknown_config_key", "unknown config key "+key, "Supported keys: config_path, server_addr, subject_id, token_present, attach_conversation, conversation_mode, conversation_harness, local_ci, local_ci_cpus, local_ci_memory, feedback_prompt.")
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{key: value})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "%v\n", value)
	return nil
}

func runSet(app clibase.App, opts clibase.Options, key, value string) error {
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)
	if value == "" {
		return clibase.UserError("invalid_config_value", "config value cannot be empty", "Pass a non-empty value.")
	}
	cfg, err := app.ReadPartialUserConfig()
	if err != nil {
		return err
	}
	switch key {
	case "server_addr":
		cfg.ServerAddr = value
	case "attach_conversation":
		switch strings.ToLower(value) {
		case "true", "1", "yes", "on":
			cfg.SetAttachConversation(true)
		case "false", "0", "no", "off":
			cfg.SetAttachConversation(false)
		default:
			return clibase.UserError("invalid_config_value", "attach_conversation must be true or false", "Use gs config set attach_conversation true or false.")
		}
	case "conversation_mode":
		mode := strings.ToLower(value)
		if mode != "messages" && mode != "full" {
			return clibase.UserError("invalid_config_value", "conversation_mode must be messages or full", "Use gs config set conversation_mode messages or full.")
		}
		cfg.ConversationMode = mode
	case "conversation_harness":
		if strings.EqualFold(value, "auto") || strings.EqualFold(value, "default") || strings.EqualFold(value, "none") {
			cfg.ConversationHarness = ""
		} else {
			norm, ok := transcripts.SupportedHarness(value)
			if !ok {
				return clibase.UserError("invalid_config_value", fmt.Sprintf("unsupported conversation_harness %q", value), "Use claude, codex, cursor, opencode, agy, or auto to reset.")
			}
			cfg.ConversationHarness = norm
		}
	case "local_ci":
		switch strings.ToLower(value) {
		case "true", "1", "yes", "on":
			cfg.SetLocalCI(true)
		case "false", "0", "no", "off":
			cfg.SetLocalCI(false)
		case "auto", "default":
			cfg.LocalCI = nil
		default:
			return clibase.UserError("invalid_config_value", "local_ci must be true, false, or auto", "Use gs config set local_ci true, false, or auto.")
		}
	case "local_ci_cpus":
		if strings.EqualFold(value, "auto") || strings.EqualFold(value, "default") {
			cfg.LocalCICPUs = ""
		} else {
			parsed, perr := workflowspec.ParseCPUs(value)
			if perr != nil {
				return clibase.UserError("invalid_config_value", fmt.Sprintf("invalid local_ci_cpus %q: %v", value, perr), "Pass a positive CPU count such as 4 or 8, or auto to reset.")
			}
			cfg.LocalCICPUs = workflowspec.FormatCPUs(parsed)
		}
	case "local_ci_memory":
		if strings.EqualFold(value, "auto") || strings.EqualFold(value, "default") {
			cfg.LocalCIMemory = ""
		} else {
			parsed, perr := workflowspec.ParseMemoryBytes(value)
			if perr != nil {
				return clibase.UserError("invalid_config_value", fmt.Sprintf("invalid local_ci_memory %q: %v", value, perr), "Pass a memory size such as 4g or 8g, or auto to reset.")
			}
			cfg.LocalCIMemory = workflowspec.FormatMemoryBytes(parsed)
		}
	case "feedback_prompt":
		if strings.EqualFold(value, "default") {
			cfg.FeedbackPrompt = ""
		} else if mode, ok := friction.NormalizeMode(value); ok {
			cfg.FeedbackPrompt = mode
		} else {
			return clibase.UserError("invalid_config_value", "feedback_prompt must be ask, auto, or off", "Use gs config set feedback_prompt ask, auto, or off.")
		}
	case "subject_id", "token", "token_present", "config_path":
		return clibase.UserError("readonly_config_key", "config key "+key+" is read-only", "Use gs auth login or gs auth signup to update authentication state.")
	default:
		return clibase.UserError("unknown_config_key", "unknown config key "+key, "Supported writable keys: server_addr, attach_conversation, conversation_mode, conversation_harness, local_ci, local_ci_cpus, local_ci_memory, feedback_prompt.")
	}
	if err := app.WriteUserConfig(cfg); err != nil {
		return err
	}
	out := outputFromUserConfig(app.UserConfigPath(), cfg)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "set %s\n", key)
	return nil
}

func buildOutput(app clibase.App) (output, error) {
	cfg, err := app.ReadPartialUserConfig()
	if err != nil {
		return output{}, err
	}
	return outputFromUserConfig(app.UserConfigPath(), cfg), nil
}

func outputFromUserConfig(configPath string, cfg workspace.UserConfig) output {
	return output{
		ConfigPath:          configPath,
		ServerAddr:          cfg.ServerAddr,
		SubjectID:           cfg.SubjectID,
		TokenPresent:        cfg.Token != "",
		AttachConversation:  cfg.AttachConversation,
		ConversationMode:    cfg.ConversationMode,
		ConversationHarness: cfg.ConversationHarness,
		LocalCI:             cfg.LocalCI,
		LocalCICPUs:         cfg.LocalCICPUs,
		LocalCIMemory:       cfg.LocalCIMemory,
		FeedbackPrompt:      cfg.FeedbackPrompt,
	}
}
