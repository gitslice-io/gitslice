package cli

import (
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/internal/cli/clibase"
	"google.golang.org/grpc/codes"
)

// automationCommand shows folder automations and their runs, and runs manual
// automations by hand (design/34_automations.md).
func (r Runner) automationCommand(opts *commandOptions) *cobra.Command {
	autoCmd := &cobra.Command{
		Use:     "auto",
		Aliases: []string{"automation", "automations"},
		Short:   "Show folder automations and their runs; run manual automations, inspect logs, rerun, and allow secrets",
		Long: "An automation is defined in <folder>/.gitslice/automations.yaml and runs on folder events or manually:\n" +
			"CI checks in containers, self-hosted bash runners, Cloudflare Containers, JS workers, webhooks, templates, and pipelines. See gs help automations.",
		RunE: requireSubcommand("auto"),
	}
	markSchemaGroup(autoCmd)

	var lsRef string
	lsCmd := &cobra.Command{
		Use:     "ls [folder]",
		Aliases: []string{"list"},
		Short:   "List the automations that apply at a folder (default: the current one)",
		Args:    maxArgs(1, "gs automation ls [folder] [--ref <ref>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			folder := ""
			if len(args) == 1 {
				folder = args[0]
			}
			return r.runAutomationList(cmd.Context(), *opts, folder, lsRef)
		},
	}
	lsCmd.Flags().StringVar(&lsRef, "ref", "", "read the definitions at this ref (default refs/global/main)")

	var runsAccount, runsAuto, runsChangeset, runsEvent string
	var runsLimit int
	runsCmd := &cobra.Command{
		Use:   "runs",
		Short: "List automation runs of a changeset, an automation or an account, newest first",
		Args:  noArgs("gs automation runs [--changeset <id>] [--automation <id>] [--event <kind>] [--account <account>] [--limit n]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runAutomationRuns(cmd.Context(), *opts, runsAccount, runsAuto, runsChangeset, runsEvent, runsLimit)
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
		Args:  exactArgs(1, "gs automation show <run-id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runAutomationShow(cmd.Context(), *opts, args[0])
		},
	}

	var logsFollow bool
	var logsChangeset, logsEvent, logsGrep string
	var logsTail, logsContext int
	logsCmd := &cobra.Command{
		Use:   "logs [changeset] <run-id|automation>",
		Short: "Print an automation or check run's log (by run id, or by changeset and automation name)",
		Args:  rangeArgs(0, 2, "gs automation logs <run-id> [--follow] [--tail n] [--grep pattern] [--context n] | gs automation logs --changeset <id> [automation] [--event push] [--follow]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs, target, err := resolveAutomationLogsArgs(logsChangeset, args)
			if err != nil {
				return err
			}
			if strings.HasPrefix(target, "run_") {
				return r.runCheckLogs(cmd.Context(), *opts, cs, target, logsFollow, logsTail, logsGrep, logsContext)
			}
			return r.runAutomationLogsFiltered(cmd.Context(), *opts, cs, target, logsEvent, logsFollow, logsTail, logsGrep, logsContext)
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
		Args: exactArgs(1, "gs automation run <automation-id> [--account <account>] [--ref <ref>] [--changeset <id> | --from-changeset <id>] [-i key=value]... [--yes] [--follow] [--local [--secret NAME=value]... [--callback body.json]...]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if runLocal {
				if runFromChangeset != "" || runChangeset != "" || runRef != "" {
					return userError("invalid_argument", "--local runs the workspace's files; it takes no --ref, --changeset or --from-changeset", "")
				}
				return r.runLocalAutomation(cmd.Context(), *opts, runAccount, args[0], runInputs, runSecrets, runCallbacks)
			}
			if len(runSecrets) > 0 || len(runCallbacks) > 0 {
				return userError("invalid_argument", "--secret and --callback go with --local", "")
			}
			if runFromChangeset != "" {
				if runChangeset != "" && runChangeset != runFromChangeset {
					return userError("invalid_argument", "--from-changeset already sets the changeset the run is about", "")
				}
				if runRef != "" {
					return userError("invalid_argument", "--from-changeset takes no --ref", "")
				}
			}
			return r.runAutomationRun(cmd.Context(), *opts, runAccount, args[0], runRef, runChangeset, runFromChangeset, runInputs, runYes, runFollow)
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
		Args:  rangeArgs(0, 2, "gs automation rerun <run-id> | gs automation rerun [changeset] <automation> | gs automation rerun [changeset] --failed"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if rerunFailed {
				cs := strings.TrimSpace(rerunChangeset)
				if len(args) > 1 {
					return userError("invalid_args", "cannot pass a specific run-id together with --failed", "Usage: gs automation rerun [changeset] --failed")
				}
				if len(args) == 1 {
					if cs != "" {
						return userError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: gs automation rerun [changeset] --failed")
					}
					cs = strings.TrimSpace(args[0])
				}
				return r.runAutomationRerunFailed(cmd.Context(), *opts, cs)
			}
			cs, target, err := resolveCheckCommandArgs(rerunChangeset, args, "gs auto rerun [changeset] <run-id|automation>")
			if err != nil {
				return err
			}
			if strings.HasPrefix(target, "arun_") {
				return r.runAutomationRunAction(cmd.Context(), *opts, target, "rerun")
			}
			return r.runCheckRerun(cmd.Context(), *opts, cs, target)
		},
	}
	rerunCmd.Flags().BoolVar(&rerunFailed, "failed", false, "rerun all failed or errored automation/check runs on the changeset")
	rerunCmd.Flags().StringVar(&rerunChangeset, "changeset", "", "changeset to rerun automations for (default: active workspace changeset)")

	var allowPatchset string
	allowCmd := &cobra.Command{
		Use:   "allow [changeset]",
		Short: "Authorize folder secrets for a draft changeset's CI & automation runs",
		Args:  maxArgs(1, "gs automation allow [changeset] [--patchset <id>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			changeset := ""
			if len(args) == 1 {
				changeset = args[0]
			}
			return r.runCheckAllow(cmd.Context(), *opts, changeset, allowPatchset)
		},
	}
	allowCmd.Flags().StringVar(&allowPatchset, "patchset", "", "specific patchset ID (default: current patchset)")
	withSchemaOutput[allowPatchsetSecretsOutput](allowCmd)

	var approveCIPatchset string
	approveCICmd := &cobra.Command{
		Use:   "approve-ci [changeset]",
		Short: "Approve secretless CI checks, automations, and draft mirroring for an external patchset",
		Args:  maxArgs(1, "gs automation approve-ci [changeset] [--patchset <id>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			changeset := ""
			if len(args) == 1 {
				changeset = args[0]
			}
			return r.runCheckApproveCI(cmd.Context(), *opts, changeset, approveCIPatchset)
		},
	}
	approveCICmd.Flags().StringVar(&approveCIPatchset, "patchset", "", "specific patchset ID (default: current patchset)")
	withSchemaOutput[approvePatchsetCIOutput](approveCICmd)

	cancelCmd := &cobra.Command{
		Use:   "cancel <run-id>",
		Short: "Cancel an automation run that has not finished",
		Args:  exactArgs(1, "gs automation cancel <run-id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runAutomationRunAction(cmd.Context(), *opts, args[0], "cancel")
		},
	}

	var inspectAccount string
	inspectCmd := &cobra.Command{
		Use:   "inspect <uses-ref>",
		Short: "Inspect a standalone reusable automation template",
		Long: "Resolve a reusable automation template reference (/<account>[/<dir>...]/<name>[@<tag>|@sha256:...],\n" +
			"backed by <folder>/<name>.yaml outside .gitslice/) and show its inputs, secret slots, network\n" +
			"requirements, resolved commit, and available immutable tags.",
		Args: exactArgs(1, "gs automation inspect <uses-ref> [--account <caller-account>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runAutomationInspect(cmd.Context(), *opts, args[0], inspectAccount)
		},
	}
	inspectCmd.Flags().StringVar(&inspectAccount, "account", "", "caller account for unpinned same-account lookup")

	var validateOffline, validateStrictServer bool
	var validateSeverity string
	validateCmd := &cobra.Command{
		Use:     "validate [path...]",
		Aliases: []string{"lint"},
		Short:   "Validate .gitslice/automations.yaml locally and against the connected server",
		Long: "Validate one or more .gitslice/automations.yaml files (default: all automation files in the current\n" +
			"folder or workspace) for YAML syntax, action/step rules, script paths, and compatibility with the\n" +
			"currently connected Gitslice server.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runAutomationValidate(cmd.Context(), *opts, args, validateOffline, validateStrictServer, validateSeverity)
		},
	}
	validateCmd.Flags().BoolVar(&validateOffline, "offline", false, "validate locally only without checking the connected server")
	validateCmd.Flags().BoolVar(&validateStrictServer, "strict-server", false, "fail if the connected server cannot verify compatibility")
	validateCmd.Flags().StringVar(&validateSeverity, "severity", "error", "issue severity: error (exit non-zero) or warn (advisory, exit 0)")
	withSchemaOutput[automationValidateOutput](validateCmd)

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
		Args: maxArgs(1, "gs auto watch [changeset] [--changeset <id>] [--run <arun_...|run_...>] [--event <kind>] [--fail-fast] [--timeout 30m] [--inbox] [--once] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			cs := strings.TrimSpace(watchChangeset)
			if len(args) == 1 {
				if cs != "" {
					return userError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: gs auto watch [changeset] [--event push] [--fail-fast]")
				}
				cs = strings.TrimSpace(args[0])
			}
			return r.runAutomationWatch(cmd.Context(), *opts, automationWatchOptions{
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

var automationErrorHints = clibase.DomainErrorOverrides{
	codes.Unimplemented: {
		Message: "this server does not run automations",
		Hint:    "Upgrade the server.",
	},
}

func automationError(err error) error {
	return clibase.WithDomainErrorHints(err, automationErrorHints)
}
