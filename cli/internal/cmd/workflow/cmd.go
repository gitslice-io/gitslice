package workflow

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
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
)

// ConfigValidateParams configures a delegated .gitslice/config.yaml /
// .gitslice/workflows/*.yaml validation request bridged through
// Deps.EvaluateConfigValidation.
type ConfigValidateParams struct {
	Targets      []string
	Severity     string
	Target       string
	StrictServer bool
	Kind         string
	WorkflowMode bool
}

// ConfigValidateIssue is a single issue returned by Deps.EvaluateConfigValidation.
type ConfigValidateIssue struct {
	Severity string
	Message  string
	Source   string
}

// ConfigValidateFile is a per-file validation summary returned by Deps.EvaluateConfigValidation.
type ConfigValidateFile struct {
	Path            string
	Valid           bool
	EntryCount      int32
	Entries         []string
	ServerValidated bool
	ServerWarning   string
	Issues          []ConfigValidateIssue
}

// ConfigValidateResult is the aggregate result returned by Deps.EvaluateConfigValidation.
type ConfigValidateResult struct {
	Valid         bool
	ServerWarning string
	Files         []ConfigValidateFile
}

// Deps supplies host CLI callbacks that are not on clibase.App so package
// workflow stays isolated from root cli and sibling command packages.
type Deps struct {
	// AuthContext attaches the user's bearer token to ctx for direct gRPC calls/streams.
	// Optional: falls back to attaching Bearer <cfg.Token> metadata when nil.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context
	// EvaluateConfigValidation runs v2 workflow/config validation (bridged to doctor by root cli).
	EvaluateConfigValidation func(ctx context.Context, opts clibase.Options, params ConfigValidateParams) (ConfigValidateResult, error)
	// WorkspaceSnapshotEdits computes uncommitted workspace edits for `gs ci`.
	WorkspaceSnapshotEdits func(ctx context.Context, ws workspace.Config) ([]*corev1.FileEdit, error)
	// WithChangesetSession resolves requestedID (falling back to workspace current changeset)
	// and executes fn inside an authenticated session. Optional: falls back to local resolution + app.WithSession.
	WithChangesetSession func(ctx context.Context, requestedID string, fn func(s clibase.Session, changesetID string) error) error
	// ResolveChangesetID resolves requestedID (falling back to workspace current changeset)
	// inside an active session. Optional: falls back to local workspace state resolution.
	ResolveChangesetID func(s clibase.Session, requestedID string) (string, error)
	// LandChangeset enqueues (and optionally watches) a changeset in the land
	// queue for `gs workflow rerun --reland` (bridged to changeset.RunLandEntry by root cli).
	LandChangeset func(ctx context.Context, opts clibase.Options, changesetID string, landOpts LandRelandOptions) (LandRelandResult, error)
}

func (d Deps) authContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if d.AuthContext != nil {
		return d.AuthContext(ctx, cfg)
	}
	if token := strings.TrimSpace(cfg.Token); token != "" {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	return ctx
}

func (d Deps) resolveChangesetID(app clibase.App, s clibase.Session, requestedID string) (string, error) {
	if d.ResolveChangesetID != nil {
		return d.ResolveChangesetID(s, requestedID)
	}
	return resolveLocalChangesetID(app, requestedID)
}

func (d Deps) withChangesetSession(app clibase.App, ctx context.Context, requestedID string, fn func(s clibase.Session, changesetID string) error) error {
	if d.WithChangesetSession != nil {
		return d.WithChangesetSession(ctx, requestedID, fn)
	}
	csID, err := resolveLocalChangesetID(app, requestedID)
	if err != nil {
		return err
	}
	return app.WithSession(ctx, func(s clibase.Session) error {
		return fn(s, csID)
	})
}

func resolveLocalChangesetID(app clibase.App, requestedID string) (string, error) {
	requestedID = strings.TrimSpace(requestedID)
	if requestedID != "" {
		if _, err := app.ReadWorkspaceConfig(); err != nil &&
			!clibase.IsUserErrorCode(err, "not_in_workspace") &&
			!errors.Is(err, workspace.ErrNotInWorkspace) {
			return "", err
		}
		return requestedID, nil
	}
	if _, err := app.ReadWorkspaceConfig(); err != nil {
		return "", err
	}
	state, err := readWorkspaceState(app)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(state.CurrentChangesetID) == "" {
		return "", clibase.UserError("no_current_changeset", "no current changeset in workspace", "Run gs cs create first or pass a changeset id.")
	}
	return state.CurrentChangesetID, nil
}

// NewCommand builds `gs workflow` (aliases: `wf`, `workflows`) and its subcommands.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	wfCmd := &cobra.Command{
		Use:     "workflow",
		Aliases: []string{"wf", "workflows"},
		Short:   "List and inspect workflows, trigger runs, view/follow logs, watch, rerun, cancel, and manage slice grants",
		Long: "Workflows and checks are defined in <folder>/.gitslice/config.yaml (version: 2) and\n" +
			"<folder>/.gitslice/workflows/*.yaml. They run on changesets, pushes, schedules, webhooks,\n" +
			"or manually across hosted runtimes, pool containers, self-hosted runners, workers, HTTP\n" +
			"webhooks, reusable templates, and coding agents. See gs help workflows.",
		RunE: clibase.RequireSubcommand("workflow"),
	}
	clibase.MarkSchemaGroup(wfCmd)

	var lsOpts ListOptions
	lsCmd := &cobra.Command{
		Use:     "ls [folder]",
		Aliases: []string{"list"},
		Short:   "List workflows for a folder, slice, or account catalog",
		Long: "List workflows.\n\n" +
			"Inside a workspace with no catalog flags, lists the workflows applying at the current\n" +
			"folder (including inherited ancestor check producers). Outside a workspace, or when --all,\n" +
			"--account, --slice, --on, --scheduled, --manual, --checks, or --search is given, queries\n" +
			"the account workflow catalog.",
		Args: clibase.MaxArgs(1, "gs workflow ls [folder] [--all] [--account <acct>] [--slice <account/slice>] [--on <trigger>] [--scheduled] [--manual] [--checks] [--search <text>] [--include-disabled] [--limit <n>] [--ref <ref>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			folder := ""
			if len(args) == 1 {
				folder = args[0]
			}
			if cmd.Flags().Changed("limit") && (lsOpts.Limit < 1 || lsOpts.Limit > 200) {
				return clibase.UserError("invalid_argument", fmt.Sprintf("invalid --limit %d (must be between 1 and 200)", lsOpts.Limit), "Pass a value between 1 and 200.")
			}
			return runList(app, cmd.Context(), *opts, folder, lsOpts)
		},
	}
	lsCmd.Flags().StringVar(&lsOpts.Ref, "ref", "", "read workflow definitions at this ref (default: the account's target ref)")
	lsCmd.Flags().BoolVar(&lsOpts.All, "all", false, "list all workflows across the account catalog")
	lsCmd.Flags().StringVar(&lsOpts.Account, "account", "", "account slug for catalog listing (default: workspace account, else active account)")
	lsCmd.Flags().StringVar(&lsOpts.Slice, "slice", "", "list workflows related to or targeting this slice (account/slice or slice slug)")
	lsCmd.Flags().StringVar(&lsOpts.On, "on", "", "filter by trigger event kind (e.g. manual, schedule, push, changeset.created, webhook)")
	lsCmd.Flags().BoolVar(&lsOpts.Scheduled, "scheduled", false, "filter to scheduled workflows")
	lsCmd.Flags().BoolVar(&lsOpts.Manual, "manual", false, "filter to manually runnable workflows")
	lsCmd.Flags().BoolVar(&lsOpts.Checks, "checks", false, "filter to workflows that produce checks")
	lsCmd.Flags().StringVar(&lsOpts.Search, "search", "", "case-insensitive substring search across id, display name, description, and folder")
	lsCmd.Flags().BoolVar(&lsOpts.IncludeDisabled, "include-disabled", false, "include disabled workflows (enabled: false)")
	lsCmd.Flags().IntVar(&lsOpts.Limit, "limit", 0, "maximum number of workflows to return (1-200)")
	clibase.WithSchemaOutput[WorkflowListOutput](lsCmd)

	var runsAccount, runsWorkflow, runsChangeset, runsPatchset, runsEvent, runsFolder, runsPhase, runsConclusion, runsTimeout string
	var runsLimit int
	var runsWatch, runsIncludeSteps bool
	runsCmd := &cobra.Command{
		Use:   "runs",
		Short: "List workflow runs for a changeset, workflow, folder, or account, newest first",
		Args:  clibase.NoArgs("gs workflow runs [--changeset <id>] [--patchset <id>] [--workflow <id>] [--event <kind>] [--folder <path>] [--phase <phase>] [--conclusion <conclusion>] [--include-steps] [--account <acct>] [--limit n] [--watch] [--timeout 15m]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			var timeout time.Duration
			if runsWatch || cmd.Flags().Changed("timeout") {
				var err error
				timeout, err = clibase.ParsePositiveDurationFlag("timeout", runsTimeout)
				if err != nil {
					return err
				}
				runsWatch = true
			}
			return runRunsWithDeps(app, deps, cmd.Context(), *opts, RunsFilterOptions{
				Account:      runsAccount,
				WorkflowID:   runsWorkflow,
				Changeset:    runsChangeset,
				PatchsetID:   runsPatchset,
				EventKind:    runsEvent,
				Folder:       runsFolder,
				Phase:        runsPhase,
				Conclusion:   runsConclusion,
				IncludeSteps: runsIncludeSteps,
				Limit:        runsLimit,
				Watch:        runsWatch,
				Timeout:      timeout,
			})
		},
	}
	runsCmd.Flags().StringVar(&runsChangeset, "changeset", "", "runs about this changeset")
	runsCmd.Flags().StringVar(&runsPatchset, "patchset", "", "filter runs by patchset ID")
	runsCmd.Flags().StringVar(&runsWorkflow, "workflow", "", "runs of this workflow ID, such as services/billing/deploy")
	runsCmd.Flags().StringVar(&runsEvent, "event", "", "filter runs by event kind, such as push or changeset.created")
	runsCmd.Flags().StringVar(&runsFolder, "folder", "", "filter runs by canonical or workspace folder, such as //acme/ops")
	runsCmd.Flags().StringVar(&runsPhase, "phase", "", "filter runs by lifecycle phase (queued, running, waiting, completed)")
	runsCmd.Flags().StringVar(&runsConclusion, "conclusion", "", "filter completed runs by conclusion (success, failure, canceled, timed_out, infra_error, skipped)")
	runsCmd.Flags().BoolVar(&runsIncludeSteps, "include-steps", false, "include child pipeline step runs in the listing")
	runsCmd.Flags().StringVar(&runsAccount, "account", "", "the account (default: the workspace's account, else your active account)")
	runsCmd.Flags().IntVar(&runsLimit, "limit", 20, "maximum number of runs to return (1-200)")
	runsCmd.Flags().BoolVarP(&runsWatch, "watch", "w", false, "watch via live push events until all matching runs complete and exit non-zero if any fail")
	runsCmd.Flags().StringVar(&runsTimeout, "timeout", "15m", "with --watch, maximum time to wait for runs to finish (implies --watch)")

	var showAccount, showRef string
	showCmd := &cobra.Command{
		Use:   "show <run-id|workflow-id>",
		Short: "Show a workflow run (wrun_...) or workflow definition",
		Args:  clibase.ExactArgs(1, "gs workflow show <run-id|workflow-id> [--account <acct>] [--ref <ref>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runShow(app, cmd.Context(), *opts, args[0], showAccount, showRef)
		},
	}
	showCmd.Flags().StringVar(&showAccount, "account", "", "account slug when showing a workflow definition by ID")
	showCmd.Flags().StringVar(&showRef, "ref", "", "resolve workflow definition at this ref")

	var logsFollow, logsFailures, logsJSONL bool
	var logsChangeset, logsEvent, logsGrep string
	var logsTail, logsContext int
	var logsTimeout time.Duration
	logsCmd := &cobra.Command{
		Use:   "logs [changeset] <run-id|workflow>",
		Short: "Print or follow a workflow run's log (by run ID, or by changeset and workflow/check name)",
		Args:  clibase.RangeArgs(0, 2, "gs workflow logs <run-id> [--follow] [--timeout 15m] [--jsonl] [--tail n] [--failures] [--grep pattern] [--context n] | gs workflow logs --changeset <id> [workflow] [--event push] [--follow]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if logsTimeout < 0 {
				return clibase.UserError("invalid_args", "--timeout must be zero or positive", "Pass a duration such as --timeout 15m or --timeout 0.")
			}
			if logsTimeout > 0 && !logsFollow {
				return clibase.UserError("invalid_args", "--timeout requires --follow", "Pass --follow (-f) with --timeout to wait for the run to finish.")
			}
			if logsJSONL && opts.JSONOutput() {
				return clibase.UserError("invalid_args", "cannot combine --json and --jsonl", "Use --json for one complete final JSON document, or --jsonl for streaming newline-delimited JSON events.")
			}
			cs, target, err := resolveWorkflowLogsArgs(logsChangeset, args)
			if err != nil {
				return err
			}
			filter := LogFilterOptions{
				Tail:        logsTail,
				Grep:        logsGrep,
				GrepContext: logsContext,
				Failures:    logsFailures,
			}
			return runLogsWithOptions(app, deps, cmd.Context(), *opts, logsCommandOptions{
				Changeset: cs,
				Target:    target,
				EventKind: logsEvent,
				Follow:    logsFollow,
				Timeout:   logsTimeout,
				JSONL:     logsJSONL,
				Filter:    filter,
			})
		},
	}
	logsCmd.Flags().StringVar(&logsChangeset, "changeset", "", "resolve the workflow run or check evidence belonging to this changeset")
	logsCmd.Flags().StringVar(&logsEvent, "event", "", "with --changeset, filter by event kind (e.g. push)")
	logsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", false, "stream logs via live push events until the run finishes")
	logsCmd.Flags().DurationVar(&logsTimeout, "timeout", 0, "with --follow, maximum time to wait for the run to finish (0 = no timeout)")
	logsCmd.Flags().BoolVar(&logsJSONL, "jsonl", false, "stream structured newline-delimited JSON events (one JSON object per line)")
	logsCmd.Flags().IntVar(&logsTail, "tail", 0, "print only the last n lines")
	logsCmd.Flags().BoolVar(&logsFailures, "failures", false, "extract failing test and error excerpts while omitting INFO/DEBUG noise")
	logsCmd.Flags().StringVar(&logsGrep, "grep", "", "print only lines matching this regular expression")
	logsCmd.Flags().IntVar(&logsContext, "context", 0, "with --grep or --failures, include n lines of surrounding context")

	var runAccount, runRef, runChangeset, runFromChangeset string
	var runIdempotencyKey, runConfirmToken string
	var runInputs, runSecrets, runCallbacks []string
	var runYes, runFollow, runWatchFlag, runDryRun, runLocal, runJSONL bool
	var runTimeout time.Duration
	runCmd := &cobra.Command{
		Use:   "run <workflow-id>",
		Short: "Trigger a workflow that allows manual dispatch",
		Long: `Trigger a workflow that allows manual dispatch.

Before a workflow lands, try it in one of two ways:

  --from-changeset <id>  run it on the server as defined in that open changeset
                         (a workflow that lists secrets needs an account admin)
  --local                run a worker workflow's script here with node, from
                         the workspace's files, with a stand-in gs; secrets come
                         from --secret NAME=value and callbacks from --callback`,
		Args: clibase.ExactArgs(1, "gs workflow run <workflow-id> [--account <acct>] [--ref <ref>] [--changeset <id> | --from-changeset <id>] [-i key=value]... [--idempotency-key <key>] [--dry-run] [--confirm-token <tok>] [--yes] [--follow|--watch] [--timeout 15m] [--jsonl] [--local [--secret NAME=value]... [--callback body.json]...]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			follow := runFollow || runWatchFlag
			if runTimeout < 0 {
				return clibase.UserError("invalid_args", "--timeout must be zero or positive", "Pass a duration such as --timeout 15m or --timeout 0.")
			}
			if runTimeout > 0 && !follow {
				return clibase.UserError("invalid_args", "--timeout requires --follow or --watch", "Pass --follow (-f) or --watch (-w) with --timeout to wait for the run to finish.")
			}
			if runJSONL && opts.JSONOutput() {
				return clibase.UserError("invalid_args", "cannot combine --json and --jsonl", "Use --json for one complete final JSON document, or --jsonl for streaming newline-delimited JSON events.")
			}
			if runLocal {
				if runFromChangeset != "" || runChangeset != "" || runRef != "" {
					return clibase.UserError("invalid_argument", "--local runs the workspace's files; it takes no --ref, --changeset or --from-changeset", "")
				}
				return runLocalWorkflow(app, cmd.Context(), *opts, runAccount, args[0], runInputs, runSecrets, runCallbacks)
			}
			if len(runSecrets) > 0 || len(runCallbacks) > 0 {
				return clibase.UserError("invalid_argument", "--secret and --callback go with --local", "")
			}
			if runFromChangeset != "" {
				if runChangeset != "" && runChangeset != runFromChangeset {
					return clibase.UserError("invalid_argument", "--from-changeset already sets the changeset the run is about", "")
				}
				if runRef != "" {
					return clibase.UserError("invalid_argument", "--from-changeset takes no --ref", "")
				}
			}
			return runTriggerWithOptions(app, deps, cmd.Context(), *opts, triggerCommandOptions{
				Account:        runAccount,
				WorkflowID:     args[0],
				Ref:            runRef,
				Changeset:      runChangeset,
				FromChangeset:  runFromChangeset,
				RawInputs:      runInputs,
				IdempotencyKey: runIdempotencyKey,
				ConfirmToken:   runConfirmToken,
				DryRun:         runDryRun,
				Yes:            runYes,
				Follow:         follow,
				Timeout:        runTimeout,
				JSONL:          runJSONL,
			})
		},
	}
	runCmd.Flags().StringVar(&runAccount, "account", "", "the account (default: the workspace's account, else your active account)")
	runCmd.Flags().StringVar(&runRef, "ref", "", "run the definition at this ref (default: the account's target ref)")
	runCmd.Flags().StringVar(&runChangeset, "changeset", "", "a changeset the run is about; its checks may be reported")
	runCmd.Flags().StringArrayVarP(&runInputs, "input", "i", nil, "key=value passed as workflow input (repeatable)")
	runCmd.Flags().StringVar(&runIdempotencyKey, "idempotency-key", "", "optional deduplication key (deduplicated over 24h)")
	runCmd.Flags().StringVar(&runConfirmToken, "confirm-token", "", "two-step confirmation token issued by a prior dry-run or confirmation challenge")
	runCmd.Flags().BoolVar(&runDryRun, "dry-run", false, "validate permissions/inputs and issue a confirmation token without executing")
	runCmd.Flags().BoolVarP(&runYes, "yes", "y", false, "confirm manual.confirm prompt without asking")
	runCmd.Flags().BoolVarP(&runFollow, "follow", "f", false, "stream logs via live push events until the run finishes and exit non-zero on failure")
	runCmd.Flags().BoolVarP(&runWatchFlag, "watch", "w", false, "alias for --follow; wait and stream logs until the run finishes")
	runCmd.Flags().DurationVar(&runTimeout, "timeout", 0, "with --follow/--watch, maximum time to wait for the run to finish (0 = no timeout)")
	runCmd.Flags().BoolVar(&runJSONL, "jsonl", false, "with --follow, stream structured newline-delimited JSON events (one JSON object per line)")
	runCmd.Flags().StringVar(&runFromChangeset, "from-changeset", "", "run the workflow as defined in this open changeset, before it lands")
	runCmd.Flags().BoolVar(&runLocal, "local", false, "run a worker workflow's script locally with node, from the workspace's files")
	runCmd.Flags().StringArrayVar(&runSecrets, "secret", nil, "with --local: NAME=value for a secret the workflow lists (repeatable)")
	runCmd.Flags().StringArrayVar(&runCallbacks, "callback", nil, "with --local: a file whose contents are POSTed to onCallback after onEvent (repeatable, in order)")

	var rerunFailed, rerunReland, rerunWait, rerunNoWatch, rerunDryRun bool
	var rerunChangeset, rerunStepKey, rerunIdempotencyKey, rerunConfirmToken string
	rerunWatchTimeout := "15m"
	rerunCmd := &cobra.Command{
		Use:   "rerun [changeset] [run-id|workflow]",
		Short: "Rerun a workflow by run ID or name, or rerun all --failed runs on a changeset",
		Long: "Rerun a workflow run by explicit run ID (wrun_...), by workflow or check name on a\n" +
			"changeset (with --changeset or positional changeset ID), or rerun all failed runs on\n" +
			"the current patchset with --failed.\n\n" +
			"Pass --step <step-key> to retry a single child step of a pipeline run.\n" +
			"Pass --reland to automatically enqueue the changeset in the land queue so it auto-merges\n" +
			"once checks pass; combine --reland with --wait or --watch-timeout to block with live check progress.",
		Args: clibase.RangeArgs(0, 2, "gs workflow rerun <run-id> [--step <key>] [--reland] | gs workflow rerun [--changeset <id>] <workflow-or-check> [--reland] | gs workflow rerun [--changeset <id>] --failed [--reland [--wait | --no-watch] [--watch-timeout 15m]]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			watchTimeoutChanged := cmd.Flags().Changed("watch-timeout")
			if !rerunReland && (rerunWait || rerunNoWatch || watchTimeoutChanged) {
				return clibase.UserError(
					"invalid_args",
					"--wait, --no-watch, and --watch-timeout on gs workflow rerun require --reland",
					"Pass --reland to enqueue and watch landing, or use gs workflow watch <changeset> to watch workflow runs.",
				)
			}
			if rerunWait && rerunNoWatch {
				return clibase.UserError(
					"invalid_args",
					"cannot use --wait and --no-watch together",
					"Pass --wait (or --watch-timeout) with --reland to block until landed, or --no-watch to enqueue and return immediately.",
				)
			}
			effectiveWait := false
			var watchTimeout time.Duration
			if rerunReland {
				if !rerunNoWatch {
					effectiveWait = rerunWait || watchTimeoutChanged
				}
				var err error
				watchTimeout, err = clibase.ParsePositiveDurationFlag("watch-timeout", rerunWatchTimeout)
				if err != nil {
					return err
				}
			}
			return runRerunCommand(app, deps, cmd.Context(), *opts, args, RerunOptions{
				Changeset:      rerunChangeset,
				StepKey:        rerunStepKey,
				IdempotencyKey: rerunIdempotencyKey,
				ConfirmToken:   rerunConfirmToken,
				DryRun:         rerunDryRun,
				Failed:         rerunFailed,
				Reland:         rerunReland,
				Wait:           effectiveWait,
				NoWatch:        rerunNoWatch,
				WatchTimeout:   watchTimeout,
			})
		},
	}
	rerunCmd.Flags().BoolVar(&rerunFailed, "failed", false, "rerun all failed workflow runs on the changeset's current patchset")
	rerunCmd.Flags().StringVar(&rerunChangeset, "changeset", "", "changeset to rerun workflows for (default: active workspace changeset)")
	rerunCmd.Flags().StringVar(&rerunStepKey, "step", "", "retry a single pipeline step key without rerunning the entire root workflow")
	rerunCmd.Flags().StringVar(&rerunIdempotencyKey, "idempotency-key", "", "optional deduplication key")
	rerunCmd.Flags().StringVar(&rerunConfirmToken, "confirm-token", "", "two-step confirmation token for privileged reruns")
	rerunCmd.Flags().BoolVar(&rerunDryRun, "dry-run", false, "validate rerun permissions without creating a new attempt")
	rerunCmd.Flags().BoolVar(&rerunReland, "reland", false, "enqueue the changeset in the land queue after rerunning so it auto-merges once checks pass")
	rerunCmd.Flags().BoolVar(&rerunWait, "wait", false, "with --reland, block with live check progress until landed or evicted")
	rerunCmd.Flags().BoolVar(&rerunNoWatch, "no-watch", false, "with --reland, return immediately after enqueueing without waiting")
	rerunCmd.Flags().StringVar(&rerunWatchTimeout, "watch-timeout", rerunWatchTimeout, "with --reland, maximum time to wait for checks and landing (implies --wait unless --no-watch is set)")

	var cancelChangeset, cancelWorkflow, cancelReason, cancelIdempotencyKey, cancelConfirmToken string
	var cancelQueued, cancelDryRun bool
	cancelCmd := &cobra.Command{
		Use:   "cancel [run-id]",
		Short: "Cancel a workflow run, or bulk-cancel open runs on a changeset",
		Args:  clibase.MaxArgs(1, "gs workflow cancel <run-id> [--reason <text>] | gs workflow cancel --changeset <id> [--queued] [--workflow <name>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs := strings.TrimSpace(cancelChangeset)
			wfFilter := strings.TrimSpace(cancelWorkflow)
			if len(args) == 1 {
				if cs != "" || cancelQueued || wfFilter != "" {
					return clibase.UserError(
						"invalid_args",
						"cannot combine a positional <run-id> with --changeset, --queued, or --workflow",
						"Pass either <run-id> or --changeset <id> [--queued] [--workflow <name>].",
					)
				}
				return runCancelSingle(app, cmd.Context(), *opts, args[0], cancelReason, cancelIdempotencyKey, cancelConfirmToken, cancelDryRun)
			}
			if cs == "" {
				return clibase.UserError(
					"invalid_args",
					"specify a <run-id> or --changeset <id>",
					"Usage: gs workflow cancel <run-id> | gs workflow cancel --changeset <id> [--queued] [--workflow <name>]",
				)
			}
			return runCancelBulk(app, cmd.Context(), *opts, cs, wfFilter, cancelReason, cancelQueued)
		},
	}
	cancelCmd.Flags().StringVar(&cancelChangeset, "changeset", "", "cancel open workflow runs belonging to this changeset")
	cancelCmd.Flags().BoolVar(&cancelQueued, "queued", false, "with --changeset, cancel only queued runs (leave running jobs untouched)")
	cancelCmd.Flags().StringVar(&cancelWorkflow, "workflow", "", "with --changeset, cancel only runs matching this workflow name or ID")
	cancelCmd.Flags().StringVar(&cancelReason, "reason", "", "optional cancellation reason recorded on the run")
	cancelCmd.Flags().StringVar(&cancelIdempotencyKey, "idempotency-key", "", "optional deduplication key")
	cancelCmd.Flags().StringVar(&cancelConfirmToken, "confirm-token", "", "two-step confirmation token")
	cancelCmd.Flags().BoolVar(&cancelDryRun, "dry-run", false, "validate cancellation permissions without canceling")

	var inspectAccount, inspectRef string
	inspectCmd := &cobra.Command{
		Use:   "inspect <workflow-id|uses-ref>",
		Short: "Inspect a workflow definition or standalone reusable template",
		Long: "Inspect a workflow definition (by workflow ID, showing triggers, executor, runs_on,\n" +
			"produced checks, slice binding status, and digests) or resolve a standalone reusable\n" +
			"template reference (//<account>[/<dir>...]/<name>[@<tag>|@sha256:...]).",
		Args: clibase.ExactArgs(1, "gs workflow inspect <workflow-id|uses-ref> [--account <acct>] [--ref <ref>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInspect(app, cmd.Context(), *opts, args[0], inspectAccount, inspectRef)
		},
	}
	inspectCmd.Flags().StringVar(&inspectAccount, "account", "", "account slug (for workflow lookup or unpinned same-account template lookup)")
	inspectCmd.Flags().StringVar(&inspectRef, "ref", "", "resolve workflow definition at this ref")

	var validateOffline, validateLocal, validateStrictServer bool
	var validateSeverity string
	validateCmd := &cobra.Command{
		Use:     "validate [path...]",
		Aliases: []string{"lint"},
		Short:   "Validate .gitslice/config.yaml and .gitslice/workflows/*.yaml (v2 schema)",
		Long: "Validate v2 workflow and check definitions in .gitslice/config.yaml and\n" +
			".gitslice/workflows/*.yaml (default: all workflow config files in the current folder\n" +
			"or workspace) for YAML syntax, trigger/executor rules, script paths, and server compatibility.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runValidate(app, deps, cmd.Context(), *opts, args, validateOffline || validateLocal, validateStrictServer, validateSeverity)
		},
	}
	validateCmd.Flags().BoolVar(&validateOffline, "offline", false, "validate locally only without checking the connected server")
	validateCmd.Flags().BoolVar(&validateLocal, "local", false, "alias for --offline; validate locally only without checking the connected server")
	validateCmd.Flags().BoolVar(&validateStrictServer, "strict-server", false, "fail if the connected server cannot verify compatibility")
	validateCmd.Flags().StringVar(&validateSeverity, "severity", "error", "issue severity: error (exit non-zero) or warn (advisory, exit 0)")
	clibase.WithSchemaOutput[ValidateOutput](validateCmd)

	var watchChangeset, watchRun, watchEvent string
	var watchKinds []string
	var watchFailFast, watchInbox, watchOnce, watchDirect bool
	var watchTimeout time.Duration
	watchCmd := &cobra.Command{
		Use:   "watch [changeset|run-id]",
		Short: "Watch check verdicts, workflow runs, or inbox notifications in real time via server push",
		Long: `Watch check verdicts, workflow runs, a specific run (wrun_...), or your live
notification inbox using push events (reusing a running local runner's long
connection when available, falling back to direct gRPC streaming).

Pass a changeset ID (or omit to watch the workspace's current changeset), or pass
a run ID (wrun_...) directly to watch that single run to completion.

With --inbox, pass an optional [changeset] / --changeset and repeatable or
comma-separated --kind filters (for example, --kind changeset.approved,changeset.ci_approved)
to wait specifically for approval events without waking on unrelated notifications.

Exits 0 when all watched runs/checks pass (or when --inbox --once receives a
matching notification), and exits non-zero with failing log tails when any run fails.`,
		Args: clibase.MaxArgs(1, "gs workflow watch [changeset|run-id] [--changeset <id>] [--run <wrun_...>] [--event <kind>] [--fail-fast] [--timeout 30m] [--inbox] [--kind <kind>...] [--once] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs := strings.TrimSpace(watchChangeset)
			runID := strings.TrimSpace(watchRun)
			if len(args) == 1 {
				arg := strings.TrimSpace(args[0])
				if isRunTargetID(arg) {
					if runID != "" {
						return clibase.UserError("invalid_args", "run id was provided both positionally and with --run", "Usage: gs workflow watch <wrun_...>")
					}
					runID = arg
				} else {
					if cs != "" {
						return clibase.UserError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: gs workflow watch [changeset|run-id] [--event push] [--fail-fast]")
					}
					cs = arg
				}
			}
			return runWatch(app, deps, cmd.Context(), *opts, workflowWatchOptions{
				Changeset: cs,
				RunID:     runID,
				EventKind: strings.TrimSpace(watchEvent),
				Kinds:     watchKinds,
				FailFast:  watchFailFast,
				Timeout:   watchTimeout,
				Inbox:     watchInbox,
				Once:      watchOnce,
				Direct:    watchDirect,
			})
		},
	}
	watchCmd.Flags().StringVar(&watchChangeset, "changeset", "", "watch checks/workflows (or with --inbox, filter notifications) for this changeset")
	watchCmd.Flags().StringVar(&watchRun, "run", "", "watch a specific workflow run (wrun_...)")
	watchCmd.Flags().StringVar(&watchEvent, "event", "", "filter watched workflow runs by event kind (for example, push for post-merge deploys)")
	watchCmd.Flags().BoolVar(&watchFailFast, "fail-fast", false, "exit non-zero immediately on the first failed check or workflow run")
	watchCmd.Flags().DurationVar(&watchTimeout, "timeout", 30*time.Minute, "maximum time to wait before timing out (0 = no timeout)")
	watchCmd.Flags().BoolVar(&watchInbox, "inbox", false, "stream live inbox notifications (approvals, CI approvals, landings)")
	watchCmd.Flags().StringSliceVar(&watchKinds, "kind", nil, "with --inbox, filter notifications by kind (repeatable or comma-separated)")
	watchCmd.Flags().BoolVar(&watchOnce, "once", false, "with --inbox, exit 0 immediately after the first matching notification arrives")
	watchCmd.Flags().BoolVar(&watchDirect, "direct", false, "bypass local runner event socket reuse and connect directly to WatchEvents")

	var grantAccount, grantSlice, grantRef string
	grantSliceCmd := &cobra.Command{
		Use:   "grant-slice <workflow-id> [account/slice]",
		Short: "Approve an account-admin cross-folder slice binding grant for a workflow",
		Long: "Record an explicit account-admin execution grant authorizing a cross-folder slice-bound\n" +
			"workflow at the target slice's current definition version, normalized checkout scope hash,\n" +
			"and workflow authority digest. If the slice or workflow authority later expands, the\n" +
			"workflow fails closed until re-granted.",
		Args: clibase.RangeArgs(1, 2, "gs workflow grant-slice <workflow-id> [account/slice] [--slice <account/slice>] [--account <acct>] [--ref <ref>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			sliceArg := strings.TrimSpace(grantSlice)
			if len(args) == 2 {
				if sliceArg != "" {
					return clibase.UserError("invalid_args", "slice was provided both positionally and with --slice", "Usage: gs workflow grant-slice <workflow-id> [account/slice]")
				}
				sliceArg = strings.TrimSpace(args[1])
			}
			return runGrantSlice(app, cmd.Context(), *opts, args[0], grantAccount, sliceArg, grantRef)
		},
	}
	grantSliceCmd.Flags().StringVar(&grantSlice, "slice", "", "target slice handle (account/slice, slice slug, or slice ID; defaults to the workflow's declared slice:)")
	grantSliceCmd.Flags().StringVar(&grantAccount, "account", "", "account slug (default: inferred from slice, workspace account, or active account)")
	grantSliceCmd.Flags().StringVar(&grantRef, "ref", "", "resolve the workflow definition at this ref (default: the account's target ref)")
	clibase.WithSchemaOutput[WorkflowSliceGrantOutput](grantSliceCmd)

	var revokeAccount, revokeSlice, revokeScopeHash, revokeAuthorityDigest string
	var revokeVersion int64
	revokeSliceCmd := &cobra.Command{
		Use:   "revoke-slice <workflow-id> [account/slice]",
		Short: "Revoke one or more active cross-folder slice binding grants for a workflow",
		Long: "Revoke active cross-folder slice binding execution grants for a workflow (account admins only),\n" +
			"atomically revoking active execution leases and canceling bound in-flight runs.",
		Args: clibase.RangeArgs(1, 2, "gs workflow revoke-slice <workflow-id> [account/slice] [--slice <account/slice>] [--account <acct>] [--version <n>] [--scope-hash <hash>] [--authority-digest <digest>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			sliceArg := strings.TrimSpace(revokeSlice)
			if len(args) == 2 {
				if sliceArg != "" {
					return clibase.UserError("invalid_args", "slice was provided both positionally and with --slice", "Usage: gs workflow revoke-slice <workflow-id> [account/slice]")
				}
				sliceArg = strings.TrimSpace(args[1])
			}
			return runRevokeSlice(app, cmd.Context(), *opts, args[0], revokeAccount, sliceArg, revokeVersion, revokeScopeHash, revokeAuthorityDigest)
		},
	}
	revokeSliceCmd.Flags().StringVar(&revokeSlice, "slice", "", "target slice handle (account/slice, slice slug, or slice ID; omit to revoke across all target slices)")
	revokeSliceCmd.Flags().StringVar(&revokeAccount, "account", "", "account slug (default: inferred from slice, workspace account, or active account)")
	revokeSliceCmd.Flags().Int64Var(&revokeVersion, "version", 0, "optional target slice definition version filter (0 matches all versions)")
	revokeSliceCmd.Flags().StringVar(&revokeScopeHash, "scope-hash", "", "optional checkout scope hash filter (empty matches all scopes)")
	revokeSliceCmd.Flags().StringVar(&revokeAuthorityDigest, "authority-digest", "", "optional workflow authority digest filter")
	clibase.WithSchemaOutput[RevokeWorkflowSliceGrantOutput](revokeSliceCmd)

	var grantsAccount, grantsWorkflow, grantsSlice string
	var grantsIncludeRevoked bool
	sliceGrantsCmd := &cobra.Command{
		Use:   "slice-grants [workflow-id]",
		Short: "List cross-folder slice binding grants for an account or workflow",
		Long: "List cross-folder slice binding execution grants for an account, optionally filtered by\n" +
			"workflow ID, --slice, or --include-revoked.",
		Args: clibase.MaxArgs(1, "gs workflow slice-grants [workflow-id] [--account <acct>] [--workflow <id>] [--slice <account/slice>] [--include-revoked]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			wfID := strings.TrimSpace(grantsWorkflow)
			if len(args) == 1 {
				if wfID != "" {
					return clibase.UserError("invalid_args", "workflow id was provided both positionally and with --workflow", "Usage: gs workflow slice-grants [workflow-id]")
				}
				wfID = strings.TrimSpace(args[0])
			}
			return runSliceGrants(app, cmd.Context(), *opts, grantsAccount, wfID, grantsSlice, grantsIncludeRevoked)
		},
	}
	sliceGrantsCmd.Flags().StringVar(&grantsAccount, "account", "", "account slug (default: inferred from --slice, workspace account, or active account)")
	sliceGrantsCmd.Flags().StringVar(&grantsWorkflow, "workflow", "", "filter grants by workflow ID (e.g. ops/deploy-checkout)")
	sliceGrantsCmd.Flags().StringVar(&grantsSlice, "slice", "", "filter grants by target slice handle or slice ID")
	sliceGrantsCmd.Flags().BoolVar(&grantsIncludeRevoked, "include-revoked", false, "include revoked historical grants")
	clibase.WithSchemaOutput[WorkflowSliceGrantsOutput](sliceGrantsCmd)

	wfCmd.AddCommand(lsCmd, runsCmd, showCmd, logsCmd, watchCmd, runCmd, rerunCmd, grantSliceCmd, revokeSliceCmd, sliceGrantsCmd, cancelCmd, inspectCmd, validateCmd)
	return wfCmd
}

// NewCICommand builds the top-level `gs ci` command for running workspace checks locally.
func NewCICommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var ciOpts CIOptions
	ciCmd := &cobra.Command{
		Use:   "ci",
		Short: "Run workspace checks locally",
		Long: "Run the slice's configured v2 checks locally against uncommitted workspace edits and cache\n" +
			"containerized attestations for gs create / gs modify / gs push.\n\n" +
			"Failed checks automatically print their log tail; run gs ci logs [check] to inspect full output from the last run.",
		Args: clibase.NoArgs("gs ci [--stream] [--cpus <n>] [--memory <size>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunCIWithOptions(app, deps, cmd.Context(), *opts, ciOpts)
		},
	}
	ciCmd.Flags().BoolVar(&ciOpts.Stream, "stream", false, "stream check stdout/stderr live as each check runs")
	ciCmd.Flags().StringVar(&ciOpts.CPUs, "cpus", "", "override container CPU limit for local checks (e.g. 4, 8; defaults to min(host CPUs, 8))")
	ciCmd.Flags().StringVar(&ciOpts.Memory, "memory", "", "override container memory limit for local checks (e.g. 8g)")

	var logsAll bool
	var logsTail int
	logsCmd := &cobra.Command{
		Use:   "logs [check]",
		Short: "Print saved logs from the last local gs ci run",
		Args:  clibase.MaxArgs(1, "gs ci logs [check] [--all] [--tail n]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := ""
			if len(args) == 1 {
				target = args[0]
			}
			return RunCILogs(app, *opts, target, logsAll, logsTail)
		},
	}
	logsCmd.Flags().BoolVar(&logsAll, "all", false, "show logs for all checks, including passed checks")
	logsCmd.Flags().IntVar(&logsTail, "tail", 0, "print only the last n lines of each check log")
	clibase.WithSchemaOutput[CILogsOutput](logsCmd)

	ciCmd.AddCommand(logsCmd)
	return ciCmd
}

var workflowErrorHints = clibase.DomainErrorOverrides{
	codes.Unimplemented: {
		Message: "this server does not support workflows v2",
		Hint:    "Upgrade the server.",
	},
}

// WrapError attaches workflow-domain hints to gRPC status errors.
func WrapError(err error) error {
	return clibase.WithDomainErrorHints(err, workflowErrorHints)
}

func grpcBlockReason(err error) string {
	if err == nil {
		return ""
	}
	if st, ok := grpcstatus.FromError(err); ok {
		if st.Message() != "" {
			return st.Message()
		}
		return st.Code().String()
	}
	return err.Error()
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
			"Restore .gs/slice.json, or move the files you want to keep out and run gs init <slice|account/slice> in a new empty directory.")
	}
	if errors.Is(err, workspace.ErrNotInWorkspace) {
		return clibase.UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account/slice>.")
	}
	var outside *workspace.OutsideSliceError
	if errors.As(err, &outside) {
		return clibase.UserError("outside_slice", outside.Error(), "Use a path under the workspace's bound slice.")
	}
	return err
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

func readConfinedWorkspaceFile(root, rel string) ([]byte, error) {
	data, err := workspace.ReadConfinedFile(root, rel)
	return data, translateWorkspaceError(err)
}

func displayChangesetID(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	return model.ShortChangesetID(cs.Id)
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func formatCheckRunDuration(durationMs int64) string {
	if durationMs <= 0 {
		return ""
	}
	d := time.Duration(durationMs) * time.Millisecond
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

func isRunTargetID(arg string) bool {
	arg = strings.TrimSpace(arg)
	return (strings.HasPrefix(arg, "wrun_") && len(arg) > len("wrun_")) ||
		(strings.HasPrefix(arg, "run_") && len(arg) > len("run_"))
}

func runWebURL(runID string) string {
	id := strings.TrimSpace(runID)
	if id == "" {
		return ""
	}
	return clibase.WebResourceURL("/runs/" + id)
}

func workflowRunDisplayStatus(run *corev1.WorkflowRun) string {
	if run == nil {
		return ""
	}
	phase := strings.ToLower(strings.TrimSpace(run.GetPhase()))
	conc := strings.ToLower(strings.TrimSpace(run.GetConclusion()))
	if phase == "completed" && conc != "" {
		return conc
	}
	if phase != "" {
		return phase
	}
	return conc
}

func isTerminalWorkflowRun(run *corev1.WorkflowRun) bool {
	if run == nil {
		return false
	}
	phase := strings.ToLower(strings.TrimSpace(run.GetPhase()))
	if phase == "completed" {
		return true
	}
	if phase == "" && strings.TrimSpace(run.GetConclusion()) != "" {
		return true
	}
	return false
}

func isFailedWorkflowRun(run *corev1.WorkflowRun) bool {
	if !isTerminalWorkflowRun(run) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(run.GetConclusion())) {
	case "success", "skipped":
		return false
	default:
		return true
	}
}

func isFailedCheckStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "failure", "errored", "infra_error", "canceled", "cancelled", "timed_out":
		return true
	default:
		return false
	}
}

func isTerminalCheckVerdictStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "passed", "failed", "skipped", "not_applicable", "overridden":
		return true
	default:
		return false
	}
}

func workflowRunDurationMs(run *corev1.WorkflowRun) int64 {
	if run == nil {
		return 0
	}
	if m := run.GetMetrics(); m != nil && (m.GetSetupMs() > 0 || m.GetRunMs() > 0) {
		return m.GetSetupMs() + m.GetRunMs()
	}
	start, err1 := time.Parse(time.RFC3339Nano, strings.TrimSpace(run.GetStartedAt()))
	if err1 != nil {
		return 0
	}
	end, err2 := time.Parse(time.RFC3339Nano, strings.TrimSpace(run.GetFinishedAt()))
	if err2 != nil {
		return 0
	}
	if d := end.Sub(start); d > 0 {
		return d.Milliseconds()
	}
	return 0
}

func workflowNameMatches(fullID, query string) bool {
	fullID = strings.TrimSpace(fullID)
	query = strings.TrimSpace(query)
	if fullID == "" || query == "" {
		return false
	}
	return fullID == query || strings.HasSuffix(fullID, "/"+query)
}

func matchNameExactOrPathSuffix[T any](items []T, query string, nameOf func(T) string) []T {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	var exact, suffix []T
	needle := "/" + query
	for _, item := range items {
		name := strings.TrimSpace(nameOf(item))
		if name == "" {
			continue
		}
		if name == query {
			exact = append(exact, item)
		} else if strings.HasSuffix(name, needle) {
			suffix = append(suffix, item)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return suffix
}
