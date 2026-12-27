package auto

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
)

// ConfigValidateParams configures a delegated .gitslice/config.yaml /
// .gitslice/automations/*.yaml validation request bridged through
// Deps.EvaluateConfigValidation.
type ConfigValidateParams struct {
	Targets              []string
	Severity             string
	Target               string
	StrictServer         bool
	Kind                 string
	LegacyAutomationMode bool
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

// Deps supplies host CLI callbacks that are not on clibase.App so package auto
// stays isolated from root cli and sibling command packages (such as doctor).
type Deps struct {
	// AuthContext attaches the user's bearer token to ctx for direct gRPC calls/streams.
	// Optional: falls back to attaching Bearer <cfg.Token> metadata when nil.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context
	// EvaluateConfigValidation runs automation/config validation (bridged to doctor by root cli).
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
	// queue for `gs auto rerun --reland` (bridged to changeset.RunLandEntry by root cli).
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

// NewCommand builds `gs auto` (aliases: `automation`, `automations`, `workflow`, `workflows`) and its subcommands.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	autoCmd := &cobra.Command{
		Use:     "auto",
		Aliases: []string{"automation", "automations", "workflow", "workflows"},
		Short:   "Show folder automations/workflows and their runs; run manual workflows, inspect logs, rerun, and allow secrets",
		Long: "Automations, workflows, and checks are defined in <folder>/.gitslice/config.yaml, standalone\n" +
			"<folder>/.gitslice/workflows/*.yaml, or split <folder>/.gitslice/automations/*.yaml and run on\n" +
			"folder events, schedules, or manually: CI checks in containers, self-hosted bash runners,\n" +
			"Cloudflare Containers, JS workers, webhooks, templates, and pipelines. See gs help automations.",
		RunE: clibase.RequireSubcommand("auto"),
	}
	clibase.MarkSchemaGroup(autoCmd)

	var lsOpts ListOptions
	lsCmd := &cobra.Command{
		Use:     "ls [folder]",
		Aliases: []string{"list"},
		Short:   "List workflows and automations for a folder, slice, or account catalog",
		Long: "List workflows and automations.\n\n" +
			"Inside a workspace with no catalog flags, lists the definitions applying at the current\n" +
			"folder (including inherited ancestor checks). Outside a workspace, or when --all, --account,\n" +
			"--slice, --on, --scheduled, --manual, --checks, or --search is given, queries the account\n" +
			"workflow catalog.",
		Args: clibase.MaxArgs(1, "gs auto ls [folder] [--all] [--account <acct>] [--slice <account/slice>] [--on <trigger>] [--scheduled] [--manual] [--checks] [--search <text>] [--include-disabled] [--limit <n>] [--ref <ref>]"),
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
	lsCmd.Flags().StringVar(&lsOpts.Ref, "ref", "", "read the definitions at this ref (default: the account's target ref)")
	lsCmd.Flags().BoolVar(&lsOpts.All, "all", false, "list all workflows across the account catalog")
	lsCmd.Flags().StringVar(&lsOpts.Account, "account", "", "account slug for catalog listing (default: workspace account, else active account)")
	lsCmd.Flags().StringVar(&lsOpts.Slice, "slice", "", "list workflows related to or targeting this slice (account/slice or slice slug)")
	lsCmd.Flags().StringVar(&lsOpts.On, "on", "", "filter by trigger event kind (e.g. manual, schedule, push, changeset.created, webhook)")
	lsCmd.Flags().BoolVar(&lsOpts.Scheduled, "scheduled", false, "filter to scheduled workflows")
	lsCmd.Flags().BoolVar(&lsOpts.Manual, "manual", false, "filter to manually runnable workflows")
	lsCmd.Flags().BoolVar(&lsOpts.Checks, "checks", false, "filter to workflows that produce CI checks")
	lsCmd.Flags().StringVar(&lsOpts.Search, "search", "", "case-insensitive substring search across id, display name, description, and folder")
	lsCmd.Flags().BoolVar(&lsOpts.IncludeDisabled, "include-disabled", false, "include disabled workflows (enabled: false)")
	lsCmd.Flags().IntVar(&lsOpts.Limit, "limit", 0, "maximum number of workflows to return (1-200)")
	clibase.WithSchemaOutput[AutomationListOutput](lsCmd)

	var runsAccount, runsAuto, runsChangeset, runsEvent, runsFolder, runsStatus, runsTimeout string
	var runsLimit int
	var runsWatch bool
	runsCmd := &cobra.Command{
		Use:   "runs",
		Short: "List automation runs of a changeset, an automation or an account, newest first",
		Args:  clibase.NoArgs("gs auto runs [--changeset <id>] [--automation <id>] [--event <kind>] [--folder <path>] [--status <status>] [--account <account>] [--limit n] [--watch] [--timeout 15m]"),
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
			return runRunsWithDeps(app, deps, cmd.Context(), *opts, runsAccount, runsAuto, runsChangeset, runsEvent, runsFolder, runsStatus, runsLimit, runsWatch, timeout)
		},
	}
	runsCmd.Flags().StringVar(&runsChangeset, "changeset", "", "runs about this changeset")
	runsCmd.Flags().StringVar(&runsAuto, "automation", "", "runs of this automation id, such as services/billing/deploy")
	runsCmd.Flags().StringVar(&runsEvent, "event", "", "filter runs by event kind, such as push or changeset.created")
	runsCmd.Flags().StringVar(&runsFolder, "folder", "", "filter runs by canonical or workspace folder, such as //acme/ops")
	runsCmd.Flags().StringVar(&runsStatus, "status", "", "filter runs by status (queued, running, waiting, succeeded, failed, errored, canceled, timed_out)")
	runsCmd.Flags().StringVar(&runsAccount, "account", "", "the account (default: the workspace's account, else your active account)")
	runsCmd.Flags().IntVar(&runsLimit, "limit", 20, "how many runs")
	runsCmd.Flags().BoolVarP(&runsWatch, "watch", "w", false, "watch via live push events until all matching runs finish and exit non-zero if any fail")
	runsCmd.Flags().StringVar(&runsTimeout, "timeout", "15m", "with --watch, maximum time to wait for runs to finish (implies --watch)")

	showCmd := &cobra.Command{
		Use:   "show <run-id>",
		Short: "Show an automation or check run",
		Args:  clibase.ExactArgs(1, "gs auto show <run-id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runShow(app, cmd.Context(), *opts, args[0])
		},
	}

	var logsFollow, logsFailures, logsJSONL bool
	var logsChangeset, logsEvent, logsGrep string
	var logsTail, logsContext int
	var logsTimeout time.Duration
	logsCmd := &cobra.Command{
		Use:   "logs [changeset] <run-id|automation>",
		Short: "Print an automation or check run's log (by run id, or by changeset and automation name)",
		Args:  clibase.RangeArgs(0, 2, "gs auto logs <run-id> [--follow] [--timeout 15m] [--jsonl] [--tail n] [--failures] [--grep pattern] [--context n] | gs auto logs --changeset <id> [automation] [--event push] [--follow]"),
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
			cs, target, err := resolveAutomationLogsArgs(logsChangeset, args)
			if err != nil {
				return err
			}
			filter := LogFilterOptions{
				Tail:        logsTail,
				Grep:        logsGrep,
				GrepContext: logsContext,
				Failures:    logsFailures,
			}
			if strings.HasPrefix(target, "run_") {
				return runCheckLogsWithOptions(app, deps, cmd.Context(), *opts, cs, target, logsFollow, logsTimeout, logsJSONL, filter)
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
	logsCmd.Flags().StringVar(&logsChangeset, "changeset", "", "resolve the automation run belonging to this changeset")
	logsCmd.Flags().StringVar(&logsEvent, "event", "", "with --changeset, filter by event kind (e.g. push)")
	logsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", false, "stream logs via live push events until the run finishes")
	logsCmd.Flags().DurationVar(&logsTimeout, "timeout", 0, "with --follow, maximum time to wait for the run to finish (0 = no timeout)")
	logsCmd.Flags().BoolVar(&logsJSONL, "jsonl", false, "stream structured newline-delimited JSON events (one JSON object per line)")
	logsCmd.Flags().IntVar(&logsTail, "tail", 0, "print only the last n lines")
	logsCmd.Flags().BoolVar(&logsFailures, "failures", false, "extract failing test and error excerpts while omitting INFO/DEBUG noise")
	logsCmd.Flags().StringVar(&logsGrep, "grep", "", "print only lines matching this regular expression")
	logsCmd.Flags().IntVar(&logsContext, "context", 0, "with --grep or --failures, include n lines of surrounding context")

	var runAccount, runRef, runChangeset string
	var runInputs []string
	var runYes, runFollow, runLocal, runJSONL bool
	var runTimeout time.Duration
	var runFromChangeset string
	var runSecrets, runCallbacks []string
	runCmd := &cobra.Command{
		Use:   "run <automation-id>",
		Short: "Run an automation that listens for manual",
		Long: `Run an automation that listens for manual.

Before an automation lands, try it in one of two ways:

  --from-changeset <id>  run it on the server as defined in that open changeset
                         (an automation that lists secrets needs an account admin)
  --local                run a worker automation's script here with node, from
                         the workspace's files, with a stand-in gs; secrets come
                         from --secret NAME=value and callbacks from --callback`,
		Args: clibase.ExactArgs(1, "gs auto run <automation-id> [--account <account>] [--ref <ref>] [--changeset <id> | --from-changeset <id>] [-i key=value]... [--yes] [--follow [--timeout 15m] [--jsonl]] [--local [--secret NAME=value]... [--callback body.json]...]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if runTimeout < 0 {
				return clibase.UserError("invalid_args", "--timeout must be zero or positive", "Pass a duration such as --timeout 15m or --timeout 0.")
			}
			if runTimeout > 0 && !runFollow {
				return clibase.UserError("invalid_args", "--timeout requires --follow", "Pass --follow (-f) with --timeout to wait for the run to finish.")
			}
			if runJSONL && opts.JSONOutput() {
				return clibase.UserError("invalid_args", "cannot combine --json and --jsonl", "Use --json for one complete final JSON document, or --jsonl for streaming newline-delimited JSON events.")
			}
			if runLocal {
				if runFromChangeset != "" || runChangeset != "" || runRef != "" {
					return clibase.UserError("invalid_argument", "--local runs the workspace's files; it takes no --ref, --changeset or --from-changeset", "")
				}
				return runLocalAutomation(app, cmd.Context(), *opts, runAccount, args[0], runInputs, runSecrets, runCallbacks)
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
			return runRunWithOptions(app, deps, cmd.Context(), *opts, runCommandOptions{
				Account:       runAccount,
				TriggerID:     args[0],
				Ref:           runRef,
				Changeset:     runChangeset,
				FromChangeset: runFromChangeset,
				RawInputs:     runInputs,
				Yes:           runYes,
				Follow:        runFollow,
				Timeout:       runTimeout,
				JSONL:         runJSONL,
			})
		},
	}
	runCmd.Flags().StringVar(&runAccount, "account", "", "the account (default: the workspace's account, else your active account)")
	runCmd.Flags().StringVar(&runRef, "ref", "", "run the definition at this ref (default: the account's target ref)")
	runCmd.Flags().StringVar(&runChangeset, "changeset", "", "a changeset the run is about; its checks may be reported")
	runCmd.Flags().StringArrayVarP(&runInputs, "input", "i", nil, "key=value passed as automation input (repeatable)")
	runCmd.Flags().BoolVarP(&runYes, "yes", "y", false, "confirm manual.confirm prompt without asking")
	runCmd.Flags().BoolVarP(&runFollow, "follow", "f", false, "stream logs via live push events until the run finishes and exit non-zero on failure")
	runCmd.Flags().DurationVar(&runTimeout, "timeout", 0, "with --follow, maximum time to wait for the run to finish (0 = no timeout)")
	runCmd.Flags().BoolVar(&runJSONL, "jsonl", false, "with --follow, stream structured newline-delimited JSON events (one JSON object per line)")
	runCmd.Flags().StringVar(&runFromChangeset, "from-changeset", "", "run the automation as defined in this open changeset, before it lands")
	runCmd.Flags().BoolVar(&runLocal, "local", false, "run a worker automation's script locally with node, from the workspace's files")
	runCmd.Flags().StringArrayVar(&runSecrets, "secret", nil, "with --local: NAME=value for a secret the automation lists (repeatable)")
	runCmd.Flags().StringArrayVar(&runCallbacks, "callback", nil, "with --local: a file whose contents are POSTed to onCallback after onEvent (repeatable, in order)")

	var rerunFailed, rerunReland, rerunWait, rerunNoWatch bool
	var rerunChangeset string
	rerunWatchTimeout := "15m"
	rerunCmd := &cobra.Command{
		Use:   "rerun [changeset] [run-id|automation]",
		Short: "Rerun a check or automation by name or run id, or rerun all --failed runs on a changeset",
		Long: "Rerun a check or automation on a changeset by check/automation name (no run_... id or local workspace required " +
			"when --changeset or a positional changeset id is passed), by explicit run id (run_... / arun_...), " +
			"or rerun all failed runs on the current patchset with --failed.\n\n" +
			"Pass --reland to automatically enqueue the changeset in the land queue so it auto-merges once checks pass; " +
			"combine --reland with --wait or --watch-timeout to block with live check progress until landed or evicted.",
		Args: clibase.RangeArgs(0, 2, "gs auto rerun <run-id> [--reland] | gs auto rerun [--changeset <id>] <check-or-automation> [--reland] | gs auto rerun [--changeset <id>] --failed [--reland [--wait | --no-watch] [--watch-timeout 15m]]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			watchTimeoutChanged := cmd.Flags().Changed("watch-timeout")
			if !rerunReland && (rerunWait || rerunNoWatch || watchTimeoutChanged) {
				return clibase.UserError(
					"invalid_args",
					"--wait, --no-watch, and --watch-timeout on gs auto rerun require --reland",
					"Pass --reland to enqueue and watch landing, or use gs auto watch <changeset> to watch check runs.",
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
				Changeset:    rerunChangeset,
				Failed:       rerunFailed,
				Reland:       rerunReland,
				Wait:         effectiveWait,
				NoWatch:      rerunNoWatch,
				WatchTimeout: watchTimeout,
			})
		},
	}
	rerunCmd.Flags().BoolVar(&rerunFailed, "failed", false, "rerun all failed or errored check and automation runs on the changeset")
	rerunCmd.Flags().StringVar(&rerunChangeset, "changeset", "", "changeset to rerun checks or automations for (default: active workspace changeset)")
	rerunCmd.Flags().BoolVar(&rerunReland, "reland", false, "enqueue the changeset in the land queue after rerunning so it auto-merges once checks pass")
	rerunCmd.Flags().BoolVar(&rerunWait, "wait", false, "with --reland, block with live check progress until landed or evicted")
	rerunCmd.Flags().BoolVar(&rerunNoWatch, "no-watch", false, "with --reland, return immediately after enqueueing without waiting")
	rerunCmd.Flags().StringVar(&rerunWatchTimeout, "watch-timeout", rerunWatchTimeout, "with --reland, maximum time to wait for checks and landing (implies --wait unless --no-watch is set)")

	var allowPatchset string
	allowCmd := &cobra.Command{
		Use:   "allow [changeset]",
		Short: "Authorize folder secrets for a draft changeset's CI & automation runs",
		Args:  clibase.MaxArgs(1, "gs auto allow [changeset] [--patchset <id>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			changeset := ""
			if len(args) == 1 {
				changeset = args[0]
			}
			return runCheckAllow(app, deps, cmd.Context(), *opts, changeset, allowPatchset)
		},
	}
	allowCmd.Flags().StringVar(&allowPatchset, "patchset", "", "specific patchset ID (default: current patchset)")
	clibase.WithSchemaOutput[AllowPatchsetSecretsOutput](allowCmd)

	var approveCIPatchset string
	approveCICmd := &cobra.Command{
		Use:   "approve-ci [changeset]",
		Short: "Approve secretless CI checks, automations, and draft mirroring for an external patchset",
		Args:  clibase.MaxArgs(1, "gs auto approve-ci [changeset] [--patchset <id>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			changeset := ""
			if len(args) == 1 {
				changeset = args[0]
			}
			return runCheckApproveCI(app, deps, cmd.Context(), *opts, changeset, approveCIPatchset)
		},
	}
	approveCICmd.Flags().StringVar(&approveCIPatchset, "patchset", "", "specific patchset ID (default: current patchset)")
	clibase.WithSchemaOutput[ApprovePatchsetCIOutput](approveCICmd)

	var cancelChangeset, cancelAutomation string
	var cancelQueued bool
	cancelCmd := &cobra.Command{
		Use:   "cancel [run-id]",
		Short: "Cancel an automation run, or bulk-cancel open runs on a changeset",
		Args:  clibase.MaxArgs(1, "gs auto cancel <run-id> | gs auto cancel --changeset <id> [--queued] [--automation <name>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs := strings.TrimSpace(cancelChangeset)
			autoFilter := strings.TrimSpace(cancelAutomation)
			if len(args) == 1 {
				if cs != "" || cancelQueued || autoFilter != "" {
					return clibase.UserError(
						"invalid_args",
						"cannot combine a positional <run-id> with --changeset, --queued, or --automation",
						"Pass either <run-id> or --changeset <id> [--queued] [--automation <name>].",
					)
				}
				return runAction(app, cmd.Context(), *opts, args[0], "cancel")
			}
			if cs == "" {
				return clibase.UserError(
					"invalid_args",
					"specify a <run-id> or --changeset <id>",
					"Usage: gs auto cancel <run-id> | gs auto cancel --changeset <id> [--queued] [--automation <name>]",
				)
			}
			return runCancelBulk(app, cmd.Context(), *opts, cs, autoFilter, cancelQueued)
		},
	}
	cancelCmd.Flags().StringVar(&cancelChangeset, "changeset", "", "cancel open automation runs belonging to this changeset")
	cancelCmd.Flags().BoolVar(&cancelQueued, "queued", false, "with --changeset, cancel only queued runs (leave running jobs untouched)")
	cancelCmd.Flags().StringVar(&cancelAutomation, "automation", "", "with --changeset, cancel only runs matching this automation name or id")

	var inspectAccount string
	inspectCmd := &cobra.Command{
		Use:   "inspect <uses-ref>",
		Short: "Inspect a standalone reusable automation template",
		Long: "Resolve a reusable automation template reference (/<account>[/<dir>...]/<name>[@<tag>|@sha256:...],\n" +
			"backed by <folder>/<name>.yaml outside .gitslice/) and show its inputs, secret slots, network\n" +
			"requirements, resolved commit, and available immutable tags.",
		Args: clibase.ExactArgs(1, "gs auto inspect <uses-ref> [--account <caller-account>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInspect(app, cmd.Context(), *opts, args[0], inspectAccount)
		},
	}
	inspectCmd.Flags().StringVar(&inspectAccount, "account", "", "caller account for unpinned same-account lookup")

	var validateOffline, validateLocal, validateStrictServer bool
	var validateSeverity string
	validateCmd := &cobra.Command{
		Use:     "validate [path...]",
		Aliases: []string{"lint"},
		Short:   "Validate .gitslice/config.yaml, .gitslice/workflows/*.yaml, and .gitslice/automations/*.yaml",
		Long: "Validate automation, workflow, and check definitions in .gitslice/config.yaml,\n" +
			".gitslice/workflows/*.yaml (and .yml), and .gitslice/automations/*.yaml (default: all\n" +
			"automation/workflow config files in the current folder or workspace) for YAML syntax,\n" +
			"action/step rules, script paths, and server compatibility.",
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
		Short: "Watch CI checks, automation runs, or inbox notifications in real time via server push",
		Long: `Watch CI check runs, post-merge automation/deploy runs, a specific run, or your
live notification inbox using push events (reusing a running local runner's long
connection when available, falling back to direct gRPC streaming).

Pass a changeset ID (or omit to watch the workspace's current changeset), or pass
a run ID (arun_... or run_...) directly to watch that single run to completion.

With --inbox, pass an optional [changeset] / --changeset and repeatable or
comma-separated --kind filters (for example, --kind changeset.approved,changeset.ci_approved)
to wait specifically for approval events without waking on unrelated notifications.

Exits 0 when all watched runs pass/succeed (or when --inbox --once receives a
matching notification), and exits non-zero with failing log tails when any run fails.`,
		Args: clibase.MaxArgs(1, "gs auto watch [changeset|run-id] [--changeset <id>] [--run <arun_...|run_...>] [--event <kind>] [--fail-fast] [--timeout 30m] [--inbox] [--kind <kind>...] [--once] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs := strings.TrimSpace(watchChangeset)
			runID := strings.TrimSpace(watchRun)
			if len(args) == 1 {
				arg := strings.TrimSpace(args[0])
				if isRunTargetID(arg) {
					if runID != "" {
						return clibase.UserError("invalid_args", "run id was provided both positionally and with --run", "Usage: gs auto watch <arun_...|run_...>")
					}
					runID = arg
				} else {
					if cs != "" {
						return clibase.UserError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: gs auto watch [changeset|run-id] [--event push] [--fail-fast]")
					}
					cs = arg
				}
			}
			return runWatch(app, deps, cmd.Context(), *opts, automationWatchOptions{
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
	watchCmd.Flags().StringVar(&watchChangeset, "changeset", "", "watch checks/automations (or with --inbox, filter notifications) for this changeset")
	watchCmd.Flags().StringVar(&watchRun, "run", "", "watch a specific automation run (arun_...) or check run (run_...)")
	watchCmd.Flags().StringVar(&watchEvent, "event", "", "filter watched automation runs by event kind (for example, push for post-merge deploys)")
	watchCmd.Flags().BoolVar(&watchFailFast, "fail-fast", false, "exit non-zero immediately on the first failed check or automation run")
	watchCmd.Flags().DurationVar(&watchTimeout, "timeout", 30*time.Minute, "maximum time to wait before timing out (0 = no timeout)")
	watchCmd.Flags().BoolVar(&watchInbox, "inbox", false, "stream live inbox notifications (approvals, CI approvals, landings)")
	watchCmd.Flags().StringSliceVar(&watchKinds, "kind", nil, "with --inbox, filter notifications by kind (repeatable or comma-separated, e.g. changeset.approved,changeset.ci_approved)")
	watchCmd.Flags().BoolVar(&watchOnce, "once", false, "with --inbox, exit 0 immediately after the first matching notification arrives")
	watchCmd.Flags().BoolVar(&watchDirect, "direct", false, "bypass local runner event socket reuse and connect directly to WatchEvents")

	var grantAccount, grantSlice, grantRef string
	grantSliceCmd := &cobra.Command{
		Use:   "grant-slice <automation-id>",
		Short: "Approve an account-admin cross-folder slice binding grant for a workflow",
		Long: "Record an explicit account-admin execution grant authorizing a cross-folder slice-bound\n" +
			"workflow at the target slice's current definition version and normalized checkout scope hash.\n" +
			"If the target slice's included paths later expand, the workflow fails closed until re-granted.",
		Args: clibase.ExactArgs(1, "gs auto grant-slice <automation-id> --slice <account/slice> [--account <acct>] [--ref <ref>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGrantSlice(app, cmd.Context(), *opts, args[0], grantAccount, grantSlice, grantRef)
		},
	}
	grantSliceCmd.Flags().StringVar(&grantSlice, "slice", "", "target slice handle (account/slice, slice slug, or slice ID; defaults to the workflow's declared slice:)")
	grantSliceCmd.Flags().StringVar(&grantAccount, "account", "", "account slug (default: inferred from --slice, workspace account, or active account)")
	grantSliceCmd.Flags().StringVar(&grantRef, "ref", "", "resolve the workflow definition at this ref (default: the account's target ref)")
	clibase.WithSchemaOutput[AutomationSliceBindingGrantOutput](grantSliceCmd)

	var revokeAccount, revokeSlice, revokeScopeHash string
	var revokeVersion int64
	revokeSliceCmd := &cobra.Command{
		Use:   "revoke-slice <automation-id>",
		Short: "Revoke one or more active cross-folder slice binding grants for a workflow",
		Long: "Revoke active cross-folder slice binding execution grants for an automation (account admins only).\n" +
			"Pass --slice, --version, or --scope-hash to narrow which grants are revoked.",
		Args: clibase.ExactArgs(1, "gs auto revoke-slice <automation-id> [--slice <account/slice>] [--account <acct>] [--version <n>] [--scope-hash <hash>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRevokeSlice(app, cmd.Context(), *opts, args[0], revokeAccount, revokeSlice, revokeVersion, revokeScopeHash)
		},
	}
	revokeSliceCmd.Flags().StringVar(&revokeSlice, "slice", "", "target slice handle (account/slice, slice slug, or slice ID; omit to revoke across all target slices)")
	revokeSliceCmd.Flags().StringVar(&revokeAccount, "account", "", "account slug (default: inferred from --slice, workspace account, or active account)")
	revokeSliceCmd.Flags().Int64Var(&revokeVersion, "version", 0, "optional target slice definition version filter (0 matches all versions)")
	revokeSliceCmd.Flags().StringVar(&revokeScopeHash, "scope-hash", "", "optional checkout scope hash filter (empty matches all scopes)")
	clibase.WithSchemaOutput[RevokeAutomationSliceBindingOutput](revokeSliceCmd)

	var grantsAccount, grantsAutomation, grantsSlice string
	var grantsIncludeRevoked bool
	sliceGrantsCmd := &cobra.Command{
		Use:   "slice-grants",
		Short: "List cross-folder slice binding grants for an account or workflow",
		Long: "List cross-folder slice binding execution grants for an account, optionally filtered by\n" +
			"--automation, --slice, or --include-revoked.",
		Args: clibase.NoArgs("gs auto slice-grants [--account <acct>] [--automation <id>] [--slice <account/slice>] [--include-revoked]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSliceGrants(app, cmd.Context(), *opts, grantsAccount, grantsAutomation, grantsSlice, grantsIncludeRevoked)
		},
	}
	sliceGrantsCmd.Flags().StringVar(&grantsAccount, "account", "", "account slug (default: inferred from --slice, workspace account, or active account)")
	sliceGrantsCmd.Flags().StringVar(&grantsAutomation, "automation", "", "filter grants by automation id (e.g. ops/deploy-checkout)")
	sliceGrantsCmd.Flags().StringVar(&grantsSlice, "slice", "", "filter grants by target slice handle or slice ID")
	sliceGrantsCmd.Flags().BoolVar(&grantsIncludeRevoked, "include-revoked", false, "include revoked historical grants")
	clibase.WithSchemaOutput[AutomationSliceBindingGrantsOutput](sliceGrantsCmd)

	autoCmd.AddCommand(lsCmd, runsCmd, showCmd, logsCmd, watchCmd, runCmd, rerunCmd, allowCmd, approveCICmd, grantSliceCmd, revokeSliceCmd, sliceGrantsCmd, cancelCmd, inspectCmd, validateCmd)
	return autoCmd
}

// NewCICommand builds the top-level `gs ci` command for running workspace checks locally.
func NewCICommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var ciOpts CIOptions
	ciCmd := &cobra.Command{
		Use:   "ci",
		Short: "Run workspace checks locally",
		Long: "Run the slice's configured checks locally against uncommitted workspace edits and cache containerized results for gs create / gs modify.\n\n" +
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

var automationErrorHints = clibase.DomainErrorOverrides{
	codes.Unimplemented: {
		Message: "this server does not run automations",
		Hint:    "Upgrade the server.",
	},
}

// WrapError attaches automation-domain hints to gRPC status errors.
func WrapError(err error) error {
	return clibase.WithDomainErrorHints(err, automationErrorHints)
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
	return (strings.HasPrefix(arg, "arun_") && len(arg) > len("arun_")) ||
		(strings.HasPrefix(arg, "run_") && len(arg) > len("run_"))
}

func isFailedCheckStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "errored", "canceled", "cancelled", "timed_out":
		return true
	default:
		return false
	}
}
