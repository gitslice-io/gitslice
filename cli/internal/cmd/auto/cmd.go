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
		if _, err := app.ReadWorkspaceConfig(); err != nil && !clibase.IsUserErrorCode(err, "not_in_workspace") {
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

// NewCommand builds `gs auto` (aliases: `automation`, `automations`) and its subcommands.
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	autoCmd := &cobra.Command{
		Use:     "auto",
		Aliases: []string{"automation", "automations"},
		Short:   "Show folder automations and their runs; run manual automations, inspect logs, rerun, and allow secrets",
		Long: "Automations and checks are defined in <folder>/.gitslice/config.yaml (or split <folder>/.gitslice/automations/*.yaml,\n" +
			"with legacy .gitslice/automations.yaml fallback) and run on folder events or manually: CI checks in containers,\n" +
			"self-hosted bash runners, Cloudflare Containers, JS workers, webhooks, templates, and pipelines. See gs help automations.",
		RunE: clibase.RequireSubcommand("auto"),
	}
	clibase.MarkSchemaGroup(autoCmd)

	var lsRef string
	lsCmd := &cobra.Command{
		Use:     "ls [folder]",
		Aliases: []string{"list"},
		Short:   "List the automations that apply at a folder (default: the current one)",
		Args:    clibase.MaxArgs(1, "gs automation ls [folder] [--ref <ref>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			folder := ""
			if len(args) == 1 {
				folder = args[0]
			}
			return runList(app, cmd.Context(), *opts, folder, lsRef)
		},
	}
	lsCmd.Flags().StringVar(&lsRef, "ref", "", "read the definitions at this ref (default refs/global/main)")

	var runsAccount, runsAuto, runsChangeset, runsEvent string
	var runsLimit int
	runsCmd := &cobra.Command{
		Use:   "runs",
		Short: "List automation runs of a changeset, an automation or an account, newest first",
		Args:  clibase.NoArgs("gs automation runs [--changeset <id>] [--automation <id>] [--event <kind>] [--account <account>] [--limit n]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRuns(app, cmd.Context(), *opts, runsAccount, runsAuto, runsChangeset, runsEvent, runsLimit)
		},
	}
	runsCmd.Flags().StringVar(&runsChangeset, "changeset", "", "runs about this changeset")
	runsCmd.Flags().StringVar(&runsAuto, "automation", "", "runs of this automation id, such as services/billing/deploy")
	runsCmd.Flags().StringVar(&runsEvent, "event", "", "filter runs by event kind, such as push or changeset.created")
	runsCmd.Flags().StringVar(&runsAccount, "account", "", "the account (default: the workspace's account, else your active account)")
	runsCmd.Flags().IntVar(&runsLimit, "limit", 20, "how many runs")

	showCmd := &cobra.Command{
		Use:   "show <run-id>",
		Short: "Show an automation run",
		Args:  clibase.ExactArgs(1, "gs automation show <run-id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runShow(app, cmd.Context(), *opts, args[0])
		},
	}

	var logsFollow bool
	var logsChangeset, logsEvent, logsGrep string
	var logsTail, logsContext int
	logsCmd := &cobra.Command{
		Use:   "logs [changeset] <run-id|automation>",
		Short: "Print an automation or check run's log (by run id, or by changeset and automation name)",
		Args:  clibase.RangeArgs(0, 2, "gs automation logs <run-id> [--follow] [--tail n] [--grep pattern] [--context n] | gs automation logs --changeset <id> [automation] [--event push] [--follow]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs, target, err := resolveAutomationLogsArgs(logsChangeset, args)
			if err != nil {
				return err
			}
			if strings.HasPrefix(target, "run_") {
				return runCheckLogs(app, deps, cmd.Context(), *opts, cs, target, logsFollow, logsTail, logsGrep, logsContext)
			}
			return runLogsFiltered(app, deps, cmd.Context(), *opts, cs, target, logsEvent, logsFollow, logsTail, logsGrep, logsContext)
		},
	}
	logsCmd.Flags().StringVar(&logsChangeset, "changeset", "", "resolve the automation run belonging to this changeset")
	logsCmd.Flags().StringVar(&logsEvent, "event", "", "with --changeset, filter by event kind (e.g. push)")
	logsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", false, "stream logs until the run finishes")
	logsCmd.Flags().IntVar(&logsTail, "tail", 0, "print only the last n lines")
	logsCmd.Flags().StringVar(&logsGrep, "grep", "", "print only lines matching this regular expression")
	logsCmd.Flags().IntVar(&logsContext, "context", 0, "with --grep, include n lines of surrounding context")

	var runAccount, runRef, runChangeset string
	var runInputs []string
	var runYes, runFollow, runLocal bool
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
		Args: clibase.ExactArgs(1, "gs automation run <automation-id> [--account <account>] [--ref <ref>] [--changeset <id> | --from-changeset <id>] [-i key=value]... [--yes] [--follow] [--local [--secret NAME=value]... [--callback body.json]...]"),
		RunE: func(cmd *cobra.Command, args []string) error {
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
			return runRun(app, cmd.Context(), *opts, runAccount, args[0], runRef, runChangeset, runFromChangeset, runInputs, runYes, runFollow)
		},
	}
	runCmd.Flags().StringVar(&runAccount, "account", "", "the account (default: the workspace's account, else your active account)")
	runCmd.Flags().StringVar(&runRef, "ref", "", "run the definition at this ref (default refs/global/main)")
	runCmd.Flags().StringVar(&runChangeset, "changeset", "", "a changeset the run is about; its checks may be reported")
	runCmd.Flags().StringArrayVarP(&runInputs, "input", "i", nil, "key=value passed as automation input (repeatable)")
	runCmd.Flags().BoolVarP(&runYes, "yes", "y", false, "confirm manual.confirm prompt without asking")
	runCmd.Flags().BoolVarP(&runFollow, "follow", "f", false, "stream logs until the run finishes and exit non-zero on failure")
	runCmd.Flags().StringVar(&runFromChangeset, "from-changeset", "", "run the automation as defined in this open changeset, before it lands")
	runCmd.Flags().BoolVar(&runLocal, "local", false, "run a worker automation's script locally with node, from the workspace's files")
	runCmd.Flags().StringArrayVar(&runSecrets, "secret", nil, "with --local: NAME=value for a secret the automation lists (repeatable)")
	runCmd.Flags().StringArrayVar(&runCallbacks, "callback", nil, "with --local: a file whose contents are POSTed to onCallback after onEvent (repeatable, in order)")

	var rerunFailed bool
	var rerunChangeset string
	rerunCmd := &cobra.Command{
		Use:   "rerun [changeset] [run-id|automation]",
		Short: "Run a finished automation/check run again, or rerun all --failed runs on a changeset",
		Args:  clibase.RangeArgs(0, 2, "gs automation rerun <run-id> | gs automation rerun [changeset] <automation> | gs automation rerun [changeset] --failed"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if rerunFailed {
				cs := strings.TrimSpace(rerunChangeset)
				if len(args) > 1 {
					return clibase.UserError("invalid_args", "cannot pass a specific run-id together with --failed", "Usage: gs automation rerun [changeset] --failed")
				}
				if len(args) == 1 {
					if cs != "" {
						return clibase.UserError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: gs automation rerun [changeset] --failed")
					}
					cs = strings.TrimSpace(args[0])
				}
				return runRerunFailed(app, deps, cmd.Context(), *opts, cs)
			}
			cs, target, err := ResolveCheckCommandArgs(rerunChangeset, args, "gs auto rerun [changeset] <run-id|automation>")
			if err != nil {
				return err
			}
			if strings.HasPrefix(target, "arun_") {
				return runAction(app, cmd.Context(), *opts, target, "rerun")
			}
			return runCheckRerun(app, deps, cmd.Context(), *opts, cs, target)
		},
	}
	rerunCmd.Flags().BoolVar(&rerunFailed, "failed", false, "rerun all failed or errored automation/check runs on the changeset")
	rerunCmd.Flags().StringVar(&rerunChangeset, "changeset", "", "changeset to rerun automations for (default: active workspace changeset)")

	var allowPatchset string
	allowCmd := &cobra.Command{
		Use:   "allow [changeset]",
		Short: "Authorize folder secrets for a draft changeset's CI & automation runs",
		Args:  clibase.MaxArgs(1, "gs automation allow [changeset] [--patchset <id>]"),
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
		Args:  clibase.MaxArgs(1, "gs automation approve-ci [changeset] [--patchset <id>]"),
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

	cancelCmd := &cobra.Command{
		Use:   "cancel <run-id>",
		Short: "Cancel an automation run that has not finished",
		Args:  clibase.ExactArgs(1, "gs automation cancel <run-id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAction(app, cmd.Context(), *opts, args[0], "cancel")
		},
	}

	var inspectAccount string
	inspectCmd := &cobra.Command{
		Use:   "inspect <uses-ref>",
		Short: "Inspect a standalone reusable automation template",
		Long: "Resolve a reusable automation template reference (/<account>[/<dir>...]/<name>[@<tag>|@sha256:...],\n" +
			"backed by <folder>/<name>.yaml outside .gitslice/) and show its inputs, secret slots, network\n" +
			"requirements, resolved commit, and available immutable tags.",
		Args: clibase.ExactArgs(1, "gs automation inspect <uses-ref> [--account <caller-account>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInspect(app, cmd.Context(), *opts, args[0], inspectAccount)
		},
	}
	inspectCmd.Flags().StringVar(&inspectAccount, "account", "", "caller account for unpinned same-account lookup")

	var validateOffline, validateStrictServer bool
	var validateSeverity string
	validateCmd := &cobra.Command{
		Use:     "validate [path...]",
		Aliases: []string{"lint"},
		Short:   "Validate .gitslice/config.yaml and .gitslice/automations/*.yaml locally and against the connected server",
		Long: "Validate automation and check definitions in .gitslice/config.yaml, .gitslice/automations/*.yaml,\n" +
			"or legacy .gitslice/automations.yaml (default: all automation config files in the current folder\n" +
			"or workspace) for YAML syntax, action/step rules, script paths, and server compatibility.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runValidate(app, deps, cmd.Context(), *opts, args, validateOffline, validateStrictServer, validateSeverity)
		},
	}
	validateCmd.Flags().BoolVar(&validateOffline, "offline", false, "validate locally only without checking the connected server")
	validateCmd.Flags().BoolVar(&validateStrictServer, "strict-server", false, "fail if the connected server cannot verify compatibility")
	validateCmd.Flags().StringVar(&validateSeverity, "severity", "error", "issue severity: error (exit non-zero) or warn (advisory, exit 0)")
	clibase.WithSchemaOutput[ValidateOutput](validateCmd)

	var watchChangeset, watchRun, watchEvent string
	var watchFailFast, watchInbox, watchOnce, watchDirect bool
	var watchTimeout time.Duration
	watchCmd := &cobra.Command{
		Use:   "watch [changeset]",
		Short: "Watch CI checks, automation runs, or inbox notifications in real time via server push",
		Long: `Watch CI check runs, post-merge automation/deploy runs, a specific run, or your
live notification inbox using push events (reusing a running local runner's long
connection when available, falling back to direct gRPC streaming).

Exits 0 when all watched runs pass/succeed (or when --inbox --once receives a
notification), and exits non-zero with failing log tails when any run fails.`,
		Args: clibase.MaxArgs(1, "gs auto watch [changeset] [--changeset <id>] [--run <arun_...|run_...>] [--event <kind>] [--fail-fast] [--timeout 30m] [--inbox] [--once] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs := strings.TrimSpace(watchChangeset)
			if len(args) == 1 {
				if cs != "" {
					return clibase.UserError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: gs auto watch [changeset] [--event push] [--fail-fast]")
				}
				cs = strings.TrimSpace(args[0])
			}
			return runWatch(app, deps, cmd.Context(), *opts, automationWatchOptions{
				Changeset: cs,
				RunID:     strings.TrimSpace(watchRun),
				EventKind: strings.TrimSpace(watchEvent),
				FailFast:  watchFailFast,
				Timeout:   watchTimeout,
				Inbox:     watchInbox,
				Once:      watchOnce,
				Direct:    watchDirect,
			})
		},
	}
	watchCmd.Flags().StringVar(&watchChangeset, "changeset", "", "watch checks and automation runs on this changeset (default: active workspace changeset)")
	watchCmd.Flags().StringVar(&watchRun, "run", "", "watch a specific automation run (arun_...) or check run (run_...)")
	watchCmd.Flags().StringVar(&watchEvent, "event", "", "filter watched automation runs by event kind (for example, push for post-merge deploys)")
	watchCmd.Flags().BoolVar(&watchFailFast, "fail-fast", false, "exit non-zero immediately on the first failed check or automation run")
	watchCmd.Flags().DurationVar(&watchTimeout, "timeout", 30*time.Minute, "maximum time to wait before timing out (0 = no timeout)")
	watchCmd.Flags().BoolVar(&watchInbox, "inbox", false, "stream live inbox notifications (approvals, CI approvals, landings)")
	watchCmd.Flags().BoolVar(&watchOnce, "once", false, "with --inbox, exit 0 immediately after the first new notification arrives")
	watchCmd.Flags().BoolVar(&watchDirect, "direct", false, "bypass local runner event socket reuse and connect directly to WatchEvents")

	autoCmd.AddCommand(lsCmd, runsCmd, showCmd, logsCmd, watchCmd, runCmd, rerunCmd, allowCmd, approveCICmd, cancelCmd, inspectCmd, validateCmd)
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

func isFailedCheckStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "errored", "canceled":
		return true
	default:
		return false
	}
}
