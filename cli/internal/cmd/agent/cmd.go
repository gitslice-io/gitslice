package agent

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type enrollOptions struct {
	Account       string
	Name          string
	DisplayName   string
	Role          string
	Model         string
	Slices        []string
	WritePaths    []string
	MaxChangesets int32
	Expires       string
}

// EnrollOutput is the structured JSON output emitted by `gs agent enroll`.
type EnrollOutput struct {
	AgentSubjectID     string   `json:"agent_subject_id"`
	Username           string   `json:"username"`
	Account            string   `json:"account"`
	Role               string   `json:"role"`
	DefaultModel       string   `json:"default_model,omitempty"`
	DefaultModelFamily string   `json:"default_model_family,omitempty"`
	KeyID              string   `json:"key_id"`
	APIKey             string   `json:"api_key"`
	ExpiresAt          string   `json:"expires_at,omitempty"`
	Slices             []string `json:"slices,omitempty"`
	WritePaths         []string `json:"write_paths,omitempty"`
	MaxChangesets      int32    `json:"max_changesets,omitempty"`
}

type createOptions struct {
	Slice       string
	Role        string
	DisplayName string
}

// NewCommand builds the `gs agent` command group.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	agentCmd := &cobra.Command{
		Use:   "agent",
		Short: "Enroll and manage account-scoped AI coding & runner agents",
		Long: `Enroll and manage AI coding and automation agents directly inside an account.

Primary onboarding flow:
  gs agent enroll --account <account> --name <name> [--model <model>] [--role contributor] [--slice <account>/<slice>] [--expires 720h]

Enrolled agents belong to the target account immediately with a scoped API key —
no separate <agent>/home account or /claims handoff is required.`,
		RunE: clibase.RequireSubcommand("agent"),
	}
	clibase.MarkSchemaGroup(agentCmd)
	agentCmd.AddCommand(
		newEnrollCommand(app, opts),
		newCreateCommand(app, opts),
	)
	return agentCmd
}

func newEnrollCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var in enrollOptions
	cmd := &cobra.Command{
		Use:   "enroll [name]",
		Short: "Enroll an account-scoped agent and print its scoped API key once",
		Long: `Enroll an agent directly inside an account you own or administer and mint its
initial scoped API key in one step (no separate <agent>/home account or /claims
handoff).

By default the agent receives the "contributor" role (can create and update
draft changesets, never land directly). Use --model to set the agent's default
model identity (e.g. gpt-5.4, claude-sonnet-4-6, gemini-2.5-pro, neon-2.5-pro)
used by cross-model approval policies. Use --slice, --write-path,
--max-changesets, and --expires to scope the minted API key.

The plaintext API key is printed once to stdout (with details on stderr) so it
can be captured in scripts; with --json the output carries "api_key".`,
		Args: clibase.MaxArgs(1, "gs agent enroll --account <acct> --name <name> [--display-name TEXT] [--model MODEL] [--role contributor|reader|writer|admin] [--slice account/slice]... [--write-path GLOB]... [--max-changesets N] [--expires 720h] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			positional := ""
			if len(args) == 1 {
				positional = args[0]
			}
			return runEnroll(app, cmd.Context(), *opts, positional, in)
		},
	}
	cmd.Flags().StringVar(&in.Account, "account", "", "owning account slug (personal or organization; defaults to active account)")
	cmd.Flags().StringVar(&in.Name, "name", "", "agent identifier slug within the account (e.g. ci-bot, review-agent)")
	cmd.Flags().StringVar(&in.DisplayName, "display-name", "", "human-readable display name for the agent")
	cmd.Flags().StringVar(&in.Model, "model", "", "default AI model identifier for this agent (e.g. gpt-5.4, claude-sonnet-4-6, neon-2.5-pro)")
	cmd.Flags().StringVar(&in.Role, "role", "contributor", "account/slice role: contributor (default), reader, writer, or admin")
	cmd.Flags().StringArrayVar(&in.Slices, "slice", nil, "optional slice(s) to restrict the minted API key and grant access to (<account>/<slice>; repeatable)")
	cmd.Flags().StringArrayVar(&in.WritePaths, "write-path", nil, "optional path glob(s) restricting writes (repeatable)")
	cmd.Flags().Int32Var(&in.MaxChangesets, "max-changesets", 0, "optional maximum number of changesets the minted key may create (0 = unlimited)")
	cmd.Flags().StringVar(&in.Expires, "expires", "", "optional key lifetime as a duration (e.g. 24h, 720h, or 30d)")
	clibase.WithSchemaOutput[EnrollOutput](cmd)
	return cmd
}

func runEnroll(app clibase.App, ctx context.Context, opts clibase.Options, positionalName string, in enrollOptions) error {
	name := strings.TrimSpace(in.Name)
	pos := strings.TrimSpace(positionalName)
	if name != "" && pos != "" {
		return clibase.UserError("invalid_args", "agent name was provided both positionally and with --name",
			"Usage: gs agent enroll --account <acct> --name <name> [--model MODEL] [--role contributor|reader|writer|admin]")
	}
	if name == "" {
		name = pos
	}
	if name == "" {
		return clibase.UserError("agent_name_required", "agent name is required",
			"Usage: gs agent enroll --account <acct> --name <name> [--display-name TEXT] [--model MODEL] [--role contributor|reader|writer|admin] [--slice account/slice]... [--write-path GLOB]... [--max-changesets N] [--expires 720h]")
	}

	role, err := normalizeEnrollRole(in.Role)
	if err != nil {
		return err
	}
	if in.MaxChangesets < 0 {
		return clibase.UserError("invalid_max_changesets", fmt.Sprintf("invalid --max-changesets %d: must be non-negative", in.MaxChangesets),
			"Use 0 for unlimited or a positive integer such as 1, 5, or 20.")
	}
	expiresInSeconds, err := parseAgentKeyDuration(in.Expires)
	if err != nil {
		return err
	}
	writePaths := cleanCSVFlags(in.WritePaths)
	rawSlices := cleanCSVFlags(in.Slices)

	var resp *corev1.EnrollAgentResponse
	var resolvedSlices []string
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		account := strings.TrimSpace(in.Account)
		if account == "" {
			account = strings.TrimSpace(s.Config().ActiveAccount)
		}
		if len(rawSlices) > 0 {
			resolvedSlices = make([]string, 0, len(rawSlices))
			for _, raw := range rawSlices {
				label, rerr := resolveEnrollSlice(s, account, raw)
				if rerr != nil {
					return rerr
				}
				resolvedSlices = append(resolvedSlices, label)
			}
		}
		var callErr error
		resp, callErr = s.Auth().EnrollAgent(s.Ctx(), &corev1.EnrollAgentRequest{
			Account:          account,
			Name:             name,
			DisplayName:      strings.TrimSpace(in.DisplayName),
			Role:             role,
			Slices:           resolvedSlices,
			WritePaths:       writePaths,
			MaxChangesets:    in.MaxChangesets,
			ExpiresInSeconds: expiresInSeconds,
			DefaultModel:     strings.TrimSpace(in.Model),
		})
		return callErr
	}); err != nil {
		return err
	}

	out := EnrollOutput{
		AgentSubjectID:     resp.GetAgentSubjectId(),
		Username:           resp.GetUsername(),
		Account:            resp.GetAccount(),
		Role:               clibase.FirstNonEmpty(resp.GetRole(), role),
		DefaultModel:       resp.GetDefaultModel(),
		DefaultModelFamily: resp.GetDefaultModelFamily(),
		KeyID:              resp.GetKeyId(),
		APIKey:             resp.GetApiKey(),
		ExpiresAt:          resp.GetExpiresAt(),
		Slices:             resolvedSlices,
		WritePaths:         writePaths,
		MaxChangesets:      in.MaxChangesets,
	}

	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}

	if !opts.Quiet {
		expiryNote := ""
		if out.ExpiresAt != "" {
			expiryNote = fmt.Sprintf(", expires %s", out.ExpiresAt)
		}
		fmt.Fprintf(app.Stderr(), "enrolled agent %s (%s) in account %s as %s with API key %s%s. The key is shown once; the server keeps only a hash.\n",
			out.Username, out.AgentSubjectID, out.Account, out.Role, out.KeyID, expiryNote)
		if out.DefaultModel != "" {
			fmt.Fprintf(app.Stderr(), "Default model: %s (family: %s).\n", out.DefaultModel, out.DefaultModelFamily)
		}
		if len(out.Slices) > 0 {
			fmt.Fprintf(app.Stderr(), "Scoped to slices: %s.\n", strings.Join(out.Slices, ", "))
		}
		if len(out.WritePaths) > 0 {
			fmt.Fprintf(app.Stderr(), "Write paths: %s.\n", strings.Join(out.WritePaths, ", "))
		}
		if out.MaxChangesets > 0 {
			fmt.Fprintf(app.Stderr(), "Changeset quota: %d.\n", out.MaxChangesets)
		}
		fmt.Fprintf(app.Stderr(), "Use with GS_TOKEN or gs auth use-key.\n")
		fmt.Fprintf(app.Stderr(), "Start a label-routed runner: gs runner start --account %s --label <label>\n", out.Account)
	}
	fmt.Fprintln(app.Stdout(), out.APIKey)
	return nil
}

func normalizeEnrollRole(raw string) (string, error) {
	role := strings.ToLower(strings.TrimSpace(raw))
	if role == "" {
		return "contributor", nil
	}
	switch role {
	case "reader", "contributor", "writer", "admin":
		return role, nil
	default:
		return "", clibase.UserError("invalid_role", fmt.Sprintf("invalid --role %q", raw), "Use reader, contributor, writer, or admin.")
	}
}

func resolveEnrollSlice(s clibase.Session, account, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsAny(trimmed, ":/") {
		ref, err := clibase.ParseSliceRef(trimmed)
		if err != nil {
			return "", err
		}
		return clibase.SliceRefLabel(ref), nil
	}
	slug, err := clibase.NormalizeSlug(trimmed, "slice")
	if err != nil {
		return "", err
	}
	if account != "" {
		return model.SliceHandle(&corev1.SliceRef{Account: account, Slice: slug}), nil
	}
	ref, err := s.ResolveSliceRef(slug, false)
	if err != nil {
		return "", err
	}
	return clibase.SliceRefLabel(ref), nil
}

func cleanCSVFlags(values []string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out
}

func parseAgentKeyDuration(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	const maxDays = math.MaxInt64 / int64(24*time.Hour)
	var dur time.Duration
	if strings.HasSuffix(strings.ToLower(raw), "d") {
		numStr := strings.TrimSpace(raw[:len(raw)-1])
		days, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil || days <= 0 {
			return 0, clibase.UserError("invalid_duration", fmt.Sprintf("invalid --expires duration %q", raw),
				"Use a positive Go duration or day count, such as 24h, 720h, or 30d.")
		}
		if days > maxDays {
			return 0, clibase.UserError("invalid_duration", fmt.Sprintf("--expires duration %q exceeds maximum allowed days (%d)", raw, maxDays),
				"Use a shorter duration, such as 24h, 720h, or 365d.")
		}
		dur = time.Duration(days) * 24 * time.Hour
	} else {
		var err error
		dur, err = time.ParseDuration(raw)
		if err != nil {
			return 0, clibase.UserError("invalid_duration", fmt.Sprintf("invalid --expires duration %q: %v", raw, err),
				"Use a positive Go duration or day count, such as 24h, 720h, or 30d.")
		}
	}
	if dur < time.Second {
		return 0, clibase.UserError("invalid_duration", "key expiry duration must be at least 1s",
			"Use a duration of at least 1s, such as 30m, 24h, or 720h.")
	}
	return int64(dur.Seconds()), nil
}

func newCreateCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var createOpts createOptions
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a legacy delegated agent with its own account (prefer gs agent enroll)",
		Long: `Compatibility command that creates a delegated agent with its own personal
account, optionally adds it to a slice with a role (reader, contributor, writer,
or admin; default contributor), and prints its initial API key once to stdout
(with everything else on stderr). With --json the output carries "secret".

For new agents, prefer account-scoped enrollment:
  gs agent enroll --account <acct> --name <name>`,
		Args: clibase.ExactArgs(1, "gs agent create <name> [--slice account/slice] [--role reader|contributor|writer|admin] [--display-name text] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCreate(app, cmd.Context(), *opts, args[0], createOpts)
		},
	}
	cmd.Flags().StringVar(&createOpts.Slice, "slice", "", "add the new agent to a slice (<account>/<slice>)")
	cmd.Flags().StringVar(&createOpts.Role, "role", "", "role on --slice: reader, contributor (default when --slice is set), writer, or admin")
	cmd.Flags().StringVar(&createOpts.DisplayName, "display-name", "", "human-readable display name for the agent")
	return cmd
}

func runCreate(app clibase.App, ctx context.Context, opts clibase.Options, name string, in createOptions) error {
	username := strings.TrimSpace(name)
	if username == "" {
		return clibase.UserError("agent_name_required", "agent name is required", "Usage: gs agent create <name> [--slice account/slice] [--role reader|contributor|writer|admin] [--display-name text]")
	}
	sliceInput := strings.TrimSpace(in.Slice)
	roleInput := strings.TrimSpace(in.Role)
	if roleInput != "" && sliceInput == "" {
		return clibase.UserError("slice_required", "--role requires --slice", "Pass --slice <account/slice> together with --role.")
	}
	normalizedRole := ""
	if sliceInput != "" {
		var err error
		normalizedRole, err = model.NormalizeDelegatedAgentSliceRole(sliceInput, roleInput)
		if err != nil {
			return clibase.UserError("invalid_role", err.Error(), "Use reader, contributor, writer, or admin.")
		}
	}

	var resp *corev1.CreateDelegatedAgentResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var sliceRef *corev1.SliceRef
		var err error
		if sliceInput != "" {
			sliceRef, err = s.ResolveSliceRef(sliceInput, false)
			if err != nil {
				return err
			}
		}
		resp, err = s.Auth().CreateDelegatedAgent(s.Ctx(), &corev1.CreateDelegatedAgentRequest{
			Username:    username,
			DisplayName: strings.TrimSpace(in.DisplayName),
			Slice:       sliceRef,
			Role:        normalizedRole,
		})
		return err
	}); err != nil {
		return err
	}

	key := clibase.APIKeyToOutput(resp.GetKey())
	if opts.JSONOutput() {
		out := map[string]any{
			"agent_subject_id": resp.GetAgentSubjectId(),
			"account":          resp.GetAccount(),
			"key":              key,
			"secret":           resp.GetSecret(),
		}
		if resp.GetSlice() != nil {
			out["slice"] = clibase.SliceRefLabel(resp.GetSlice())
			out["role"] = resp.GetRole()
		}
		return app.WriteJSONOutput(opts, out)
	}

	if !opts.Quiet {
		fmt.Fprintf(app.Stderr(), "created delegated agent %s (%s) with initial API key %s. The secret is shown once; the server keeps only a hash.\n",
			resp.GetAccount(), resp.GetAgentSubjectId(), key.ID)
		if resp.GetSlice() != nil {
			fmt.Fprintf(app.Stderr(), "Added to %s as %s.\n", clibase.SliceRefLabel(resp.GetSlice()), resp.GetRole())
		}
		fmt.Fprintf(app.Stderr(), "Use with GS_TOKEN or gs auth use-key.\n")
		fmt.Fprintf(app.Stderr(), "Manage keys: gs auth keys list --agent %s\n", resp.GetAccount())
	}
	fmt.Fprintln(app.Stdout(), resp.GetSecret())
	return nil
}
