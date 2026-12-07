package intent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/intents"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
)

// Deps holds optional callbacks injected by the root cli package.
type Deps struct {
	// CollectPatternOverlapWarnings optionally overrides overlap-warning
	// collection during `gs intent <pattern>`. When nil, warnings are collected
	// directly through the active clibase.Session.
	CollectPatternOverlapWarnings func(ctx context.Context, s clibase.Session, sliceRef *corev1.SliceRef, candidatePattern string, excludeChangesetIDs []string) []OverlapWarningOutput
}

// PathIntentOutput is the structured JSON output for an advisory path intent.
type PathIntentOutput struct {
	ID                  string                 `json:"id"`
	Slice               string                 `json:"slice"`
	SliceID             string                 `json:"slice_id,omitempty"`
	SubjectID           string                 `json:"subject_id"`
	Username            string                 `json:"username,omitempty"`
	ControllerSubjectID string                 `json:"controller_subject_id,omitempty"`
	ControllerUsername  string                 `json:"controller_username,omitempty"`
	Pattern             string                 `json:"pattern"`
	Message             string                 `json:"message,omitempty"`
	ChangesetID         string                 `json:"changeset_id,omitempty"`
	ExpiresAt           string                 `json:"expires_at"`
	CreatedAt           string                 `json:"created_at,omitempty"`
	OverlapWarnings     []OverlapWarningOutput `json:"overlap_warnings,omitempty"`
}

// NewCommand builds the `gs intent` command and its `list` and `clear` subcommands.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var (
		sliceFlag   string
		ttlRaw      string
		message     string
		changesetID string
	)

	intentCmd := &cobra.Command{
		Use:   "intent <pattern>",
		Short: "Declare, list, or clear advisory path intents on a slice",
		Long: "Declare an advisory path or glob reservation so other agents and teammates see overlap warnings in gs status, gs sync, and gs create:\n" +
			"  gs intent 'acme/payment/src/billing/**' --for 2h -m \"refactor billing\"\n" +
			"  gs intent 'src/billing/**' --for 2h -m \"refactor billing\"   # inside a slice workspace\n" +
			"  gs intent list [account/slice]\n" +
			"  gs intent clear [<id-or-glob>] [--all]",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return clibase.UserError(
					"intent_pattern_required",
					"path or glob pattern is required",
					"Usage: gs intent '<account>/<slice>/<glob>' [--for 2h] [-m \"reason\"] [--changeset <id>], or run gs intent list / gs intent clear.",
				)
			}
			if len(args) > 1 {
				return clibase.UserError(
					"unexpected_arguments",
					fmt.Sprintf("gs intent takes 1 pattern argument, got %d", len(args)),
					"Quote glob patterns so your shell does not expand them: gs intent 'src/billing/**' -m \"reason\".",
				)
			}
			return runIntentCreate(app, deps, cmd.Context(), *opts, sliceFlag, args[0], ttlRaw, message, changesetID)
		},
	}
	intentCmd.PersistentFlags().StringVar(&sliceFlag, "slice", "", "target slice (account/slice or account:slice); defaults to current workspace")
	intentCmd.Flags().StringVar(&ttlRaw, "for", "2h", "intent lifetime (for example 30m, 2h, 1d; max 7d)")
	intentCmd.Flags().StringVarP(&message, "message", "m", "", "optional note describing planned work")
	intentCmd.Flags().StringVar(&changesetID, "changeset", "", "optional changeset ID to link (clears when landed or abandoned)")

	listCmd := &cobra.Command{
		Use:     "list [account/slice]",
		Aliases: []string{"ls"},
		Short:   "List active advisory path intents on a slice",
		Args:    clibase.MaxArgs(1, "gs intent list [account/slice]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			rawSlice := sliceFlag
			if len(args) == 1 {
				rawSlice = args[0]
			}
			return runIntentList(app, cmd.Context(), *opts, rawSlice)
		},
	}

	var clearAll bool
	clearCmd := &cobra.Command{
		Use:     "clear [<id-or-glob>]",
		Aliases: []string{"rm", "delete"},
		Short:   "Clear one of your advisory path intents by ID or pattern, or --all",
		Args:    clibase.MaxArgs(1, "gs intent clear [<id-or-glob>] [--all]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := ""
			if len(args) == 1 {
				target = args[0]
			}
			return runIntentClear(app, cmd.Context(), *opts, sliceFlag, target, clearAll)
		},
	}
	clearCmd.Flags().BoolVar(&clearAll, "all", false, "clear all of your active intents on the target slice")

	clibase.WithSchemaOutput[PathIntentOutput](intentCmd)
	intentCmd.AddCommand(listCmd, clearCmd)
	return intentCmd
}

func runIntentCreate(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, sliceFlag, rawPattern, ttlRaw, message, changesetID string) error {
	ttl := intents.DefaultTTL
	if strings.TrimSpace(ttlRaw) != "" {
		parsed, err := intents.ParseDuration(ttlRaw)
		if err != nil {
			return clibase.UserError("invalid_duration", err.Error(), "Pass a positive duration up to 7d, such as 30m, 2h, or 1d.")
		}
		ttl = parsed
	}

	var out PathIntentOutput
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		sliceRef, canonicalPattern, err := ResolveIntentTarget(app, s, sliceFlag, rawPattern)
		if err != nil {
			return err
		}

		normPattern, err := intents.NormalizePattern(canonicalPattern)
		if err != nil {
			return clibase.UserError("invalid_intent_pattern", err.Error(), "Pass a slice-relative glob (e.g. 'src/billing/**') or '<account>/<slice>/<glob>'.")
		}

		csID := strings.TrimSpace(changesetID)
		var excludeCS []string
		if csID == "" {
			if state, stErr := readWorkspaceState(app); stErr == nil && state.CurrentChangesetID != "" {
				if ws, wsErr := app.ReadWorkspaceConfig(); wsErr == nil && ws.Account == sliceRef.GetAccount() && ws.Slice == sliceRef.GetSlice() {
					excludeCS = append(excludeCS, state.CurrentChangesetID)
				}
			}
		} else {
			excludeCS = append(excludeCS, csID)
		}

		var warnings []OverlapWarningOutput
		if deps.CollectPatternOverlapWarnings != nil {
			warnings = deps.CollectPatternOverlapWarnings(ctx, s, sliceRef, normPattern, excludeCS)
		} else {
			warnings = collectPatternOverlapWarningsFromSession(ctx, s, sliceRef, normPattern, excludeCS)
		}

		created, err := s.Changeset().CreatePathIntent(s.Ctx(), &corev1.CreatePathIntentRequest{
			Slice:       sliceRef,
			Pattern:     normPattern,
			Message:     strings.TrimSpace(message),
			TtlSeconds:  int64(ttl / time.Second),
			ChangesetId: csID,
		})
		if err != nil {
			return intentRPCError(err)
		}

		out = pathIntentFromProto(created)
		out.OverlapWarnings = warnings
		return nil
	}); err != nil {
		return err
	}

	return clibase.WriteSchemaOutput[PathIntentOutput](app.Stdout(), opts, out, func() error {
		exp, _ := time.Parse(time.RFC3339, out.ExpiresAt)
		rem := intents.FormatRemaining(time.Until(exp))
		if out.Message != "" {
			fmt.Fprintf(app.Stdout(), "declared intent %s on %s (%s, %s left): %q\n", out.ID, out.Pattern, out.Slice, rem, out.Message)
		} else {
			fmt.Fprintf(app.Stdout(), "declared intent %s on %s (%s, %s left)\n", out.ID, out.Pattern, out.Slice, rem)
		}
		PrintOverlapWarnings(app.Stdout(), out.OverlapWarnings)
		return nil
	})
}

func resolveIntentSliceRef(app clibase.App, s clibase.Session, rawSlice string) (*corev1.SliceRef, error) {
	if trimmed := strings.TrimSpace(rawSlice); trimmed != "" {
		return s.ResolveSliceRef(trimmed, false)
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil || strings.TrimSpace(ws.Account) == "" || strings.TrimSpace(ws.Slice) == "" {
		return nil, clibase.UserError(
			"slice_required",
			"slice is required outside a workspace",
			"Pass <account>/<slice> or --slice <account/slice>, or run inside a slice checkout.",
		)
	}
	return &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}, nil
}

func runIntentList(app clibase.App, ctx context.Context, opts clibase.Options, rawSlice string) error {
	return app.WithSession(ctx, func(s clibase.Session) error {
		sliceRef, err := resolveIntentSliceRef(app, s, rawSlice)
		if err != nil {
			return err
		}
		resp, err := s.Changeset().ListPathIntents(s.Ctx(), &corev1.ListPathIntentsRequest{
			Slice: sliceRef,
		})
		if err != nil {
			return intentRPCError(err)
		}

		items := make([]PathIntentOutput, 0, len(resp.GetIntents()))
		for _, item := range resp.GetIntents() {
			items = append(items, pathIntentFromProto(item))
		}
		label := clibase.SliceRefLabel(resp.GetSlice())
		if label == "" {
			label = clibase.SliceRefLabel(sliceRef)
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"slice":   label,
				"intents": items,
			})
		}
		if opts.Quiet {
			return nil
		}
		if len(items) == 0 {
			fmt.Fprintf(app.Stdout(), "no active path intents on %s\n", label)
			return nil
		}
		now := time.Now().UTC()
		for _, item := range items {
			actor := FormatActorLabel(item.Username, item.ControllerUsername, item.SubjectID)
			exp, _ := time.Parse(time.RFC3339, item.ExpiresAt)
			rem := intents.FormatRemaining(exp.Sub(now))
			line := fmt.Sprintf("%s\t%s\t%s\t%s left", item.ID, item.Pattern, actor, rem)
			if item.ChangesetID != "" {
				line += fmt.Sprintf("\t[%s]", item.ChangesetID)
			}
			if item.Message != "" {
				line += fmt.Sprintf("\t%q", item.Message)
			}
			fmt.Fprintln(app.Stdout(), line)
		}
		return nil
	})
}

func runIntentClear(app clibase.App, ctx context.Context, opts clibase.Options, sliceFlag, target string, clearAll bool) error {
	target = strings.TrimSpace(target)
	if clearAll && target != "" {
		return clibase.UserError("conflicting_flags", "cannot combine a target with --all", "Pass either gs intent clear <id-or-glob> or gs intent clear --all.")
	}
	if !clearAll && target == "" {
		return clibase.UserError("intent_target_required", "pass an intent ID, a glob pattern, or --all", "Usage: gs intent clear [<id-or-glob>] [--all]")
	}

	return app.WithSession(ctx, func(s clibase.Session) error {
		csClient := s.Changeset()
		callCtx := s.Ctx()

		if !clearAll && strings.HasPrefix(target, "int_") && !strings.Contains(target, "/") {
			if _, err := csClient.DeletePathIntent(callCtx, &corev1.DeletePathIntentRequest{IntentId: target}); err != nil {
				return intentRPCError(err)
			}
			if opts.JSONOutput() {
				return app.WriteJSONOutput(opts, map[string]any{
					"deleted_ids": []string{target},
					"deleted":     1,
				})
			}
			if !opts.Quiet {
				fmt.Fprintf(app.Stdout(), "cleared intent %s\n", target)
			}
			return nil
		}

		subjectID := BestEffortSubjectID(callCtx, s.Conn(), s.Config())
		var sliceRef *corev1.SliceRef
		var normPattern string
		var err error
		if clearAll {
			sliceRef, err = resolveIntentSliceRef(app, s, sliceFlag)
			if err != nil {
				return err
			}
		} else {
			sliceRef, normPattern, err = ResolveIntentTarget(app, s, sliceFlag, target)
			if err != nil {
				return err
			}
			normPattern, err = intents.NormalizePattern(normPattern)
			if err != nil {
				return clibase.UserError("invalid_intent_pattern", err.Error(), "Pass an intent ID (int_...) or a valid path/glob pattern.")
			}
		}

		listResp, err := csClient.ListPathIntents(callCtx, &corev1.ListPathIntentsRequest{Slice: sliceRef})
		if err != nil {
			return intentRPCError(err)
		}

		deletedIDs := []string{}
		for _, item := range listResp.GetIntents() {
			ownedByCaller := subjectID != "" && (item.GetSubjectId() == subjectID || item.GetControllerSubjectId() == subjectID)
			if !ownedByCaller {
				continue
			}
			if !clearAll && item.GetPattern() != normPattern && !intents.PatternsOverlap(normPattern, item.GetPattern()) {
				continue
			}
			if _, err := csClient.DeletePathIntent(callCtx, &corev1.DeletePathIntentRequest{IntentId: item.GetId()}); err != nil {
				return intentRPCError(err)
			}
			deletedIDs = append(deletedIDs, item.GetId())
		}

		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"slice":       clibase.SliceRefLabel(sliceRef),
				"deleted_ids": deletedIDs,
				"deleted":     len(deletedIDs),
			})
		}
		if !opts.Quiet {
			if len(deletedIDs) == 0 {
				fmt.Fprintf(app.Stdout(), "no matching intents to clear on %s\n", clibase.SliceRefLabel(sliceRef))
			} else {
				fmt.Fprintf(app.Stdout(), "cleared %d intent(s): %s\n", len(deletedIDs), strings.Join(deletedIDs, ", "))
			}
		}
		return nil
	})
}

func pathIntentFromProto(item *corev1.PathIntent) PathIntentOutput {
	if item == nil {
		return PathIntentOutput{}
	}
	return PathIntentOutput{
		ID:                  item.GetId(),
		Slice:               clibase.SliceRefLabel(item.GetSlice()),
		SliceID:             item.GetSliceId(),
		SubjectID:           item.GetSubjectId(),
		Username:            item.GetUsername(),
		ControllerSubjectID: item.GetControllerSubjectId(),
		ControllerUsername:  item.GetControllerUsername(),
		Pattern:             item.GetPattern(),
		Message:             item.GetMessage(),
		ChangesetID:         item.GetChangesetId(),
		ExpiresAt:           item.GetExpiresAt(),
		CreatedAt:           item.GetCreatedAt(),
	}
}

var intentErrorHints = clibase.DomainErrorOverrides{
	codes.InvalidArgument: {
		Code: "invalid_intent",
		Hint: "Check pattern syntax, slice bounds, and --for duration (max 7d).",
	},
	codes.PermissionDenied: {
		Hint: "Creating intents requires contributor access; clearing requires owning the intent or slice admin.",
	},
	codes.NotFound: {
		Hint: "Check the slice reference or intent ID.",
	},
	codes.FailedPrecondition: {
		Code: "conflict",
		Hint: "Ensure the target slice and linked changeset are open and writable.",
	},
	codes.Aborted: {
		Code: "conflict",
		Hint: "Ensure the target slice and linked changeset are open and writable.",
	},
}

func intentRPCError(err error) error {
	return clibase.WithDomainErrorHints(err, intentErrorHints)
}

func workspaceRoot(app clibase.App) (string, error) {
	root, err := workspace.FindRoot(app.Cwd())
	return root, translateWorkspaceError(err)
}

func readWorkspaceState(app clibase.App) (workspace.State, error) {
	var state workspace.State
	root, err := workspaceRoot(app)
	if err != nil {
		return state, err
	}
	err = workspace.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &state)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	return state, nil
}

func translateWorkspaceError(err error) error {
	if err == nil {
		return nil
	}
	var reserved *workspace.ReservedPathError
	if errors.As(err, &reserved) {
		return clibase.UserError("reserved_path", reserved.Error(), "Choose a path outside .gs.")
	}
	var damaged *workspace.DamagedError
	if errors.As(err, &damaged) {
		return clibase.UserError("workspace_damaged", damaged.Error(),
			"Restore .gs/slice.json, or move the files you want to keep out and run gs init <slice|account:slice> in a new empty directory.")
	}
	if errors.Is(err, workspace.ErrNotInWorkspace) {
		return clibase.UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account:slice>.")
	}
	var outside *workspace.OutsideSliceError
	if errors.As(err, &outside) {
		return clibase.UserError("outside_slice", outside.Error(), "Use a path under the workspace's bound slice.")
	}
	return err
}
