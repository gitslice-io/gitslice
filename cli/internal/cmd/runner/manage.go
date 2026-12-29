package runner

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/runnerd"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func newStatusCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	statusSlice := ""
	statusAccount := ""
	statusCmd := &cobra.Command{
		Use:     "status",
		Aliases: []string{"list", "ls"},
		Short:   "List runners for the signed-in account",
		Long: `List the runners you started and those of agents in your accounts, along with
their labels, CI slices, and any cross-account slice exposures. Within the same
account, runners match runs_on labels directly without gs runner expose. With
--slice, also list cross-account runners exposed to that slice.`,
		Args: clibase.NoArgs("gs runner status [--account <account>] [--slice <slice|account/slice>] [--format text|json] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStatus(cmd.Context(), app, *opts, statusAccount, statusSlice)
		},
	}
	statusCmd.Flags().StringVar(&statusAccount, "account", "", "filter runners by account")
	statusCmd.Flags().StringVar(&statusSlice, "slice", "", "also list cross-account runners exposed to this slice, which you own or administer")
	return statusCmd
}

func newExposeCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var labels []string
	cmd := &cobra.Command{
		Use:   "expose <runner> <account|slice>",
		Short: "Share a runner across accounts so another account or slice can use it",
		Long: `Share a runner of yours with another account (exposing to <account>/home) or
a specific slice (<account>/<slice>).

Within the same account, runners match runs_on labels directly (via
gs runner start --account <acct> --label <label> or gs runner label) and do NOT
need gs runner expose. Use expose only for cross-account sharing: once exposed,
the owners and admins of that external account or slice can select it (and
pass --label to attach purpose labels in the same command). You must be able to
read the target slice. gs runner unexpose withdraws cross-account sharing.`,
		Args: clibase.ExactArgs(2, "gs runner expose <runner> <account|slice|account/slice> [--label LABEL]..."),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runExpose(cmd.Context(), app, *opts, args[0], args[1], labels, true)
		},
	}
	cmd.Flags().StringArrayVar(&labels, "label", nil, "optional purpose label(s) to add to the runner at the same time (repeatable)")
	return cmd
}

func newUnexposeCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	return &cobra.Command{
		Use:   "unexpose <runner> <account|slice>",
		Short: "Stop sharing a runner across accounts with an account or slice",
		Long: `Withdraw cross-account sharing of a runner with another account (<account>/home)
or a specific slice (<account>/<slice>). Within the same account, manage label
routing with gs runner label instead.`,
		Args: clibase.ExactArgs(2, "gs runner unexpose <runner> <account|slice|account/slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runExpose(cmd.Context(), app, *opts, args[0], args[1], nil, false)
		},
	}
}

func newStopCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "stop [name]",
		Short: "Stop an installed background runner service (or explain how to stop a foreground runner)",
		Args:  clibase.MaxArgs(1, "gs runner stop [name]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			return runStop(cmd.Context(), app, *opts, deps, name)
		},
	}
}

func newRestartCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "restart [name]",
		Short: "Restart an installed background runner service",
		Args:  clibase.MaxArgs(1, "gs runner restart [name]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			return runRestart(cmd.Context(), app, *opts, deps, name)
		},
	}
}

func newRenameCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	renameClear := false
	renameCmd := &cobra.Command{
		Use:   "rename <runner> [new-name]",
		Short: "Name a runner, shown in the web app, slice settings, and check runs",
		Long: `Give a runner a name to be shown by. The runner is found by its id or by the
name it shows (gs runner status lists them). The name it registers with, gs
runner start --name, is unchanged, so restarting the runner finds the same one
and keeps the new name. Names are unique among an account's runners, up to 64
characters. --clear shows the registered name again.

You can rename the runners you started and those of agents you own.`,
		Args: clibase.RangeArgs(1, 2, "gs runner rename <runner> <new-name>  |  gs runner rename <runner> --clear"),
		RunE: func(cmd *cobra.Command, args []string) error {
			newName := ""
			if len(args) == 2 {
				newName = args[1]
			}
			if (len(args) == 2) == renameClear {
				return clibase.UserError("invalid_args", "give a new name, or --clear to drop the name", "Usage: gs runner rename <runner> <new-name> | gs runner rename <runner> --clear")
			}
			return runRename(cmd.Context(), app, *opts, args[0], newName)
		},
	}
	renameCmd.Flags().BoolVar(&renameClear, "clear", false, "drop the name, showing the registered one again")
	return renameCmd
}

func newLabelCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	labelClear := false
	labelAdd := false
	labelRemove := false
	labelCmd := &cobra.Command{
		Use:   "label <runner> [label...]",
		Short: "Set, add, remove, or clear server-managed purpose labels on a runner",
		Long: `Manage trusted purpose labels (such as ci, deploy, prod-vm, macos, gpu) on a
runner without restarting it. Labels are the primary routing selector for
runs_on checks and automations within an account — matching runners receive
work directly without calling gs runner expose.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			labels := args[1:]
			if labelClear && (len(labels) > 0 || labelAdd || labelRemove) {
				return clibase.UserError("invalid_args", "--clear cannot be combined with labels, --add, or --remove", "Usage: gs runner label <runner> <label>... | gs runner label <runner> --clear")
			}
			if labelAdd && labelRemove {
				return clibase.UserError("invalid_args", "--add and --remove cannot both be set", "Pass either --add or --remove.")
			}
			if !labelClear && len(labels) == 0 {
				return clibase.UserError("invalid_args", "give at least one label, or --clear to remove all labels", "Usage: gs runner label <runner> <label>... | gs runner label <runner> --clear")
			}
			return runLabel(cmd.Context(), app, *opts, args[0], labels, labelAdd, labelRemove, labelClear)
		},
	}
	labelCmd.Flags().BoolVar(&labelAdd, "add", false, "add label(s) to the runner's existing labels")
	labelCmd.Flags().BoolVar(&labelRemove, "remove", false, "remove label(s) from the runner's existing labels")
	labelCmd.Flags().BoolVar(&labelClear, "clear", false, "clear all server-managed labels on the runner")
	return labelCmd
}

func newStatsCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	statsWindow := "24h"
	statsCmd := &cobra.Command{
		Use:   "stats [runner]",
		Short: "Show run throughput, queue/execution latencies, and per-check stats for a runner",
		Long: `Inspect check run volume, pass/error rates, queue and execution latency
percentiles (p50/p95/mean), per-check breakdown, and recent runs for a runner
over a rolling window (24h, 7d, or 30d). If runner is omitted, selects your
only manageable runner (or only online manageable runner).`,
		Args: clibase.MaxArgs(1, "gs runner stats [runner] [--window 24h|7d|30d] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) == 1 {
				selector = args[0]
			}
			return runStats(cmd.Context(), app, *opts, selector, statsWindow)
		},
	}
	statsCmd.Flags().StringVar(&statsWindow, "window", "24h", "rolling window: 24h, 7d, or 30d")
	return statsCmd
}

func daemonMatchesAccountFilter(daemon *corev1.Runner, filterAccount string) bool {
	if filterAccount == "" {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(daemon.GetAccount()), filterAccount) {
		return true
	}
	for _, acct := range daemon.GetPoolAccounts() {
		if strings.EqualFold(strings.TrimSpace(acct), filterAccount) {
			return true
		}
	}
	for _, ref := range daemon.GetPoolSlices() {
		if strings.EqualFold(strings.TrimSpace(ref.GetAccount()), filterAccount) {
			return true
		}
	}
	for _, ref := range daemon.GetExposedTo() {
		if strings.EqualFold(strings.TrimSpace(ref.GetAccount()), filterAccount) {
			return true
		}
	}
	// Non-manageable daemons are only returned by ListRunners when explicitly
	// exposed to the requested for_account / for_slice.
	return !daemon.GetManageable()
}

func runStatus(ctx context.Context, app clibase.App, opts clibase.Options, filterAccount, forSlice string) error {
	filterAccount = strings.TrimSpace(filterAccount)
	var res *corev1.ListRunnersResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		request := &corev1.ListRunnersRequest{
			ForAccount: filterAccount,
		}
		if strings.TrimSpace(forSlice) != "" {
			var err error
			if request.ForSlice, err = s.ResolveSliceRef(forSlice, false); err != nil {
				return err
			}
		}
		var err error
		res, err = s.Runner().ListRunners(s.Ctx(), request)
		return err
	}); err != nil {
		return err
	}
	out := StatusOutput{Daemons: make([]DaemonOutput, 0, len(res.GetRunners()))}
	for _, daemon := range res.GetRunners() {
		if !daemonMatchesAccountFilter(daemon, filterAccount) {
			continue
		}
		out.Daemons = append(out.Daemons, daemonToOutput(daemon))
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if len(out.Daemons) == 0 {
		fmt.Fprintln(app.Stdout(), "no runners")
		return nil
	}
	w := tabwriter.NewWriter(app.Stdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tACCOUNT\tRUNTIME\tVERSION\tSTATUS\tSPEC\t24H\tLABELS\tLAST_SEEN\tCI_FOR\tEXPOSED_TO")
	for _, daemon := range out.Daemons {
		name := daemon.shownName()
		if daemon.DisplayName != "" && daemon.DisplayName != daemon.Name {
			name += " (" + daemon.Name + ")"
		}
		exposed := clibase.FirstNonEmpty(strings.Join(daemon.ExposedTo, ", "), "-")
		if !daemon.Manageable {
			if filterAccount != "" {
				exposed = "(exposed to " + filterAccount + ")"
			} else {
				exposed = "(exposed to you)"
			}
		}
		tags := make([]string, 0, len(daemon.Labels)+len(daemon.Groups))
		seenTag := map[string]struct{}{}
		addTag := func(raw string) {
			v := strings.TrimSpace(raw)
			if v == "" {
				return
			}
			if _, ok := seenTag[v]; ok {
				return
			}
			seenTag[v] = struct{}{}
			tags = append(tags, v)
		}
		for _, g := range daemon.Groups {
			addTag(g)
		}
		for _, l := range daemon.Labels {
			addTag(l)
		}
		if daemon.Metadata != nil {
			for _, l := range daemon.Metadata.Labels {
				if strings.EqualFold(l, daemon.Metadata.OS) || strings.EqualFold(l, daemon.Metadata.Arch) {
					continue
				}
				addTag(l)
			}
		}
		labels := clibase.FirstNonEmpty(strings.Join(tags, ","), "-")
		ciTargets := make([]string, 0, len(daemon.CIAccounts)+len(daemon.CISlices))
		for _, acct := range daemon.CIAccounts {
			ciTargets = append(ciTargets, acct+"/*")
		}
		ciTargets = append(ciTargets, daemon.CISlices...)
		statsCol := formatRunnerStatus24H(daemon.Stats24H)
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			daemon.ID,
			name,
			daemon.Account,
			daemon.Runtime,
			clibase.FirstNonEmpty(daemon.Version, "-"),
			daemon.Status,
			clibase.FirstNonEmpty(daemon.specSummary, "-"),
			statsCol,
			labels,
			daemon.LastSeenAt,
			clibase.FirstNonEmpty(strings.Join(ciTargets, ", "), "-"),
			exposed,
		)
	}
	return w.Flush()
}

func formatRunnerStatus24H(s *StatsSummaryOutput) string {
	if s == nil || s.TotalRuns == 0 {
		return "-"
	}
	part := fmt.Sprintf("%d runs", s.TotalRuns)
	if s.RunningRuns > 0 {
		part += fmt.Sprintf(" (%d active)", s.RunningRuns)
	}
	if s.QueueP50Ms > 0 || s.RunP50Ms > 0 {
		part += fmt.Sprintf(" · q50 %s · r50 %s", formatCompactMS(s.QueueP50Ms), formatCompactMS(s.RunP50Ms))
	}
	return part
}

func formatCompactMS(ms int64) string {
	if ms <= 0 {
		return "0s"
	}
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	secs := float64(ms) / 1000.0
	if secs < 60 {
		return fmt.Sprintf("%.1fs", secs)
	}
	mins := int(secs) / 60
	rem := int(secs) % 60
	if mins < 60 {
		return fmt.Sprintf("%dm%ds", mins, rem)
	}
	hours := mins / 60
	remMins := mins % 60
	return fmt.Sprintf("%dh%dm", hours, remMins)
}

// CheckStatOutput is the structured JSON per-check statistics item in `gs runner stats`.
type CheckStatOutput struct {
	CheckName    string `json:"check_name"`
	TotalRuns    int32  `json:"total_runs"`
	PassedRuns   int32  `json:"passed_runs"`
	FailedRuns   int32  `json:"failed_runs"`
	ErroredRuns  int32  `json:"errored_runs"`
	CanceledRuns int32  `json:"canceled_runs"`
	QueueP50Ms   int64  `json:"queue_p50_ms"`
	QueueP95Ms   int64  `json:"queue_p95_ms"`
	RunP50Ms     int64  `json:"run_p50_ms"`
	RunP95Ms     int64  `json:"run_p95_ms"`
	TotalExecMs  int64  `json:"total_exec_ms"`
}

// StatsBucketOutput is a time-series bucket in `gs runner stats`.
type StatsBucketOutput struct {
	BucketStart string `json:"bucket_start"`
	TotalRuns   int32  `json:"total_runs"`
	PassedRuns  int32  `json:"passed_runs"`
	FailedRuns  int32  `json:"failed_runs"`
	ErroredRuns int32  `json:"errored_runs"`
	QueueP50Ms  int64  `json:"queue_p50_ms"`
	RunP50Ms    int64  `json:"run_p50_ms"`
}

// RecentRunOutput is a recent check run entry in `gs runner stats`.
type RecentRunOutput struct {
	ID          string `json:"id"`
	ChangesetID string `json:"changeset_id"`
	PatchsetID  string `json:"patchset_id"`
	CheckName   string `json:"check_name"`
	Status      string `json:"status"`
	QueueMs     int64  `json:"queue_ms"`
	DurationMs  int64  `json:"duration_ms"`
	CreatedAt   string `json:"created_at"`
	StartedAt   string `json:"started_at,omitempty"`
	FinishedAt  string `json:"finished_at,omitempty"`
}

// StatsOutput is the structured JSON output of `gs runner stats`.
type StatsOutput struct {
	Daemon     DaemonOutput        `json:"daemon"`
	Window     string              `json:"window"`
	Since      string              `json:"since"`
	Until      string              `json:"until"`
	Summary    *StatsSummaryOutput `json:"summary"`
	Checks     []CheckStatOutput   `json:"checks"`
	Buckets    []StatsBucketOutput `json:"buckets"`
	RecentRuns []RecentRunOutput   `json:"recent_runs"`
}

func runStats(ctx context.Context, app clibase.App, opts clibase.Options, selector, window string) error {
	var resp *corev1.GetRunnerStatsResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		listed, err := s.Runner().ListRunners(s.Ctx(), &corev1.ListRunnersRequest{})
		if err != nil {
			return err
		}
		var target *corev1.Runner
		if strings.TrimSpace(selector) != "" {
			target, err = pickRunner(listed.GetRunners(), selector)
			if err != nil {
				return err
			}
		} else {
			var manageable []*corev1.Runner
			var onlineManageable []*corev1.Runner
			for _, d := range listed.GetRunners() {
				if !d.GetManageable() {
					continue
				}
				manageable = append(manageable, d)
				if d.GetStatus() == "online" {
					onlineManageable = append(onlineManageable, d)
				}
			}
			switch {
			case len(manageable) == 0:
				return clibase.UserError("daemon_not_found", "no runners found", "Start one with gs runner start or gs runner install.")
			case len(manageable) == 1:
				target = manageable[0]
			case len(onlineManageable) == 1:
				target = onlineManageable[0]
			default:
				return clibase.UserError("ambiguous_daemon", "multiple runners available; specify a runner name or id", "Run gs runner status to list them, then gs runner stats <runner>.")
			}
		}
		resp, err = s.Runner().GetRunnerStats(s.Ctx(), &corev1.GetRunnerStatsRequest{
			RunnerId: target.GetId(),
			Window:   window,
		})
		return err
	}); err != nil {
		return err
	}

	out := StatsOutput{
		Daemon:     daemonToOutput(resp.GetRunner()),
		Window:     resp.GetWindow(),
		Since:      resp.GetSince(),
		Until:      resp.GetUntil(),
		Summary:    statsSummaryToOutput(resp.GetSummary()),
		Checks:     make([]CheckStatOutput, 0, len(resp.GetWorkflows())),
		Buckets:    make([]StatsBucketOutput, 0, len(resp.GetBuckets())),
		RecentRuns: make([]RecentRunOutput, 0, len(resp.GetRecentRuns())),
	}
	for _, c := range resp.GetWorkflows() {
		out.Checks = append(out.Checks, CheckStatOutput{
			CheckName:    c.GetWorkflowId(),
			TotalRuns:    c.GetTotalRuns(),
			PassedRuns:   c.GetPassedRuns(),
			FailedRuns:   c.GetFailedRuns(),
			ErroredRuns:  c.GetErroredRuns(),
			CanceledRuns: c.GetCanceledRuns(),
			QueueP50Ms:   c.GetQueueP50Ms(),
			QueueP95Ms:   c.GetQueueP95Ms(),
			RunP50Ms:     c.GetRunP50Ms(),
			RunP95Ms:     c.GetRunP95Ms(),
			TotalExecMs:  c.GetTotalExecMs(),
		})
	}
	for _, b := range resp.GetBuckets() {
		out.Buckets = append(out.Buckets, StatsBucketOutput{
			BucketStart: b.GetBucketStart(),
			TotalRuns:   b.GetTotalRuns(),
			PassedRuns:  b.GetPassedRuns(),
			FailedRuns:  b.GetFailedRuns(),
			ErroredRuns: b.GetErroredRuns(),
			QueueP50Ms:  b.GetQueueP50Ms(),
			RunP50Ms:    b.GetRunP50Ms(),
		})
	}
	for _, rr := range resp.GetRecentRuns() {
		out.RecentRuns = append(out.RecentRuns, RecentRunOutput{
			ID:          rr.GetId(),
			ChangesetID: rr.GetChangesetId(),
			PatchsetID:  rr.GetPatchsetId(),
			CheckName:   rr.GetWorkflowId(),
			Status:      clibase.FirstNonEmpty(rr.GetConclusion(), rr.GetPhase()),
			QueueMs:     rr.GetQueueMs(),
			DurationMs:  rr.GetDurationMs(),
			CreatedAt:   rr.GetCreatedAt(),
			StartedAt:   rr.GetStartedAt(),
			FinishedAt:  rr.GetFinishedAt(),
		})
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}

	d := out.Daemon
	fmt.Fprintf(app.Stdout(), "runner: %s (%s)  status: %s  window: %s\n", d.shownName(), d.ID, d.Status, out.Window)
	if d.specSummary != "" {
		fmt.Fprintf(app.Stdout(), "spec:   %s\n", d.specSummary)
	}
	s := out.Summary
	if s == nil || s.TotalRuns == 0 {
		fmt.Fprintf(app.Stdout(), "no check runs recorded in the last %s\n", out.Window)
		return nil
	}
	fmt.Fprintf(app.Stdout(), "runs:   %d total (%d passed, %d failed, %d errored, %d canceled, %d running, %d queued)  busy: %s\n",
		s.TotalRuns, s.PassedRuns, s.FailedRuns, s.ErroredRuns, s.CanceledRuns, s.RunningRuns, s.QueuedRuns, formatCompactMS(s.TotalExecMs))
	fmt.Fprintf(app.Stdout(), "queue:  p50=%s  mean=%s  p95=%s\n",
		formatCompactMS(s.QueueP50Ms), formatCompactMS(s.QueueMeanMs), formatCompactMS(s.QueueP95Ms))
	fmt.Fprintf(app.Stdout(), "run:    p50=%s  mean=%s  p95=%s\n",
		formatCompactMS(s.RunP50Ms), formatCompactMS(s.RunMeanMs), formatCompactMS(s.RunP95Ms))
	fmt.Fprintf(app.Stdout(), "e2e:    p50=%s  mean=%s  p95=%s\n",
		formatCompactMS(s.TotalP50Ms), formatCompactMS(s.TotalMeanMs), formatCompactMS(s.TotalP95Ms))
	if len(out.Checks) > 0 {
		fmt.Fprintln(app.Stdout())
		w := tabwriter.NewWriter(app.Stdout(), 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "CHECK\tRUNS\tPASS\tFAIL\tERR\tQUEUE_P50\tRUN_P50\tRUN_P95\tBUSY")
		for _, c := range out.Checks {
			fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%d\t%s\t%s\t%s\t%s\n",
				c.CheckName,
				c.TotalRuns,
				c.PassedRuns,
				c.FailedRuns,
				c.ErroredRuns,
				formatCompactMS(c.QueueP50Ms),
				formatCompactMS(c.RunP50Ms),
				formatCompactMS(c.RunP95Ms),
				formatCompactMS(c.TotalExecMs),
			)
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	return nil
}

func runLabel(ctx context.Context, app clibase.App, opts clibase.Options, selector string, input []string, add, remove, clear bool) error {
	var updated *corev1.Runner
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		res, err := s.Runner().ListRunners(s.Ctx(), &corev1.ListRunnersRequest{})
		if err != nil {
			return err
		}
		daemon, err := pickRunner(res.GetRunners(), selector)
		if err != nil {
			return err
		}
		var next []string
		switch {
		case clear:
			next = nil
		case add:
			next = append(append([]string(nil), daemon.GetLabels()...), input...)
		case remove:
			drop := map[string]bool{}
			for _, raw := range input {
				if l := strings.ToLower(strings.TrimSpace(raw)); l != "" {
					drop[l] = true
				}
			}
			for _, existing := range daemon.GetLabels() {
				if !drop[strings.ToLower(strings.TrimSpace(existing))] {
					next = append(next, existing)
				}
			}
		default:
			next = append([]string(nil), input...)
		}
		updated, err = s.Runner().SetRunnerLabels(s.Ctx(), &corev1.SetRunnerLabelsRequest{
			RunnerId: daemon.GetId(),
			Labels:   next,
		})
		return err
	}); err != nil {
		return err
	}
	out := daemonToOutput(updated)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if len(updated.GetLabels()) == 0 {
		fmt.Fprintf(app.Stdout(), "%s (%s) labels cleared\n", out.shownName(), updated.GetId())
		return nil
	}
	fmt.Fprintf(app.Stdout(), "%s (%s) labels: %s\n", out.shownName(), updated.GetId(), strings.Join(updated.GetLabels(), ", "))
	return nil
}

// runRename sets, or with an empty name clears, the name a runner is shown by.
func runRename(ctx context.Context, app clibase.App, opts clibase.Options, selector, newName string) error {
	var renamed *corev1.Runner
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		res, err := s.Runner().ListRunners(s.Ctx(), &corev1.ListRunnersRequest{})
		if err != nil {
			return err
		}
		daemon, err := pickRunner(res.GetRunners(), selector)
		if err != nil {
			return err
		}
		renamed, err = s.Runner().RenameRunner(s.Ctx(), &corev1.RenameRunnerRequest{RunnerId: daemon.GetId(), DisplayName: newName})
		if err != nil {
			if grpcstatus.Code(err) == codes.AlreadyExists {
				return clibase.UserError("name_taken", grpcstatus.Convert(err).Message(), "Pick another name; gs runner status lists the account's runners.")
			}
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	out := daemonToOutput(renamed)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if renamed.GetDisplayName() == "" {
		fmt.Fprintf(app.Stdout(), "%s is shown as %s again\n", renamed.GetId(), renamed.GetName())
		return nil
	}
	fmt.Fprintf(app.Stdout(), "%s is now shown as %s (it still registers as %s)\n", renamed.GetId(), renamed.GetDisplayName(), renamed.GetName())
	return nil
}

// runExpose exposes a runner to a slice or account (<account>/home), or with
// expose false withdraws it. When expose is true and extraLabels is non-empty,
// those server-managed purpose labels are also added to the runner.
func runExpose(ctx context.Context, app clibase.App, opts clibase.Options, selector, targetArg string, extraLabels []string, expose bool) error {
	var updated *corev1.Runner
	var ref *corev1.SliceRef
	accountLevel := false
	targetArg = strings.TrimSpace(targetArg)
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		res, err := s.Runner().ListRunners(s.Ctx(), &corev1.ListRunnersRequest{})
		if err != nil {
			return err
		}
		daemon, err := pickRunner(res.GetRunners(), selector)
		if err != nil {
			return err
		}
		applyExpose := func(sliceRef *corev1.SliceRef) (*corev1.Runner, error) {
			if expose {
				return s.Runner().ExposeRunner(s.Ctx(), &corev1.ExposeRunnerRequest{RunnerId: daemon.GetId(), Slice: sliceRef})
			}
			return s.Runner().UnexposeRunner(s.Ctx(), &corev1.UnexposeRunnerRequest{RunnerId: daemon.GetId(), Slice: sliceRef})
		}

		if strings.Contains(targetArg, "/") {
			ref, err = s.ResolveSliceRef(targetArg, false)
			if err != nil {
				return err
			}
			updated, err = applyExpose(ref)
		} else {
			var resolveErr error
			ref, resolveErr = s.ResolveSliceRef(targetArg, false)
			if resolveErr == nil {
				updated, err = applyExpose(ref)
			}
			if resolveErr != nil || grpcstatus.Code(err) == codes.NotFound {
				acctRef := &corev1.SliceRef{
					Account: strings.ToLower(targetArg),
					Slice:   "home",
				}
				acctUpdated, acctErr := applyExpose(acctRef)
				if acctErr == nil {
					ref = acctRef
					updated = acctUpdated
					accountLevel = true
					err = nil
				} else if resolveErr != nil {
					err = acctErr
				}
			}
		}
		if err != nil {
			return err
		}
		if expose && len(extraLabels) > 0 {
			next := append([]string(nil), updated.GetLabels()...)
			for _, raw := range extraLabels {
				for _, part := range strings.Split(raw, ",") {
					if trimmed := strings.TrimSpace(part); trimmed != "" {
						next = append(next, trimmed)
					}
				}
			}
			updated, err = s.Runner().SetRunnerLabels(s.Ctx(), &corev1.SetRunnerLabelsRequest{
				RunnerId: updated.GetId(),
				Labels:   next,
			})
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, daemonToOutput(updated))
	}
	if opts.Quiet {
		return nil
	}
	name := clibase.FirstNonEmpty(updated.GetDisplayName(), updated.GetName())
	if expose {
		if accountLevel {
			fmt.Fprintf(app.Stdout(), "%s (%s) is exposed to account %s (%s): admins of %s can add it with gs account set-runner %s %s --add\n",
				name, updated.GetId(), ref.GetAccount(), clibase.SliceRefLabel(ref), ref.GetAccount(), ref.GetAccount(), name)
		} else {
			fmt.Fprintf(app.Stdout(), "%s (%s) is exposed to %s: its owners and admins can choose it with gs slice set-runner\n", name, updated.GetId(), clibase.SliceRefLabel(ref))
		}
		if len(extraLabels) > 0 && len(updated.GetLabels()) > 0 {
			fmt.Fprintf(app.Stdout(), "%s (%s) labels: %s\n", name, updated.GetId(), strings.Join(updated.GetLabels(), ", "))
		}
		return nil
	}
	fmt.Fprintf(app.Stdout(), "%s (%s) is no longer exposed to %s\n", name, updated.GetId(), clibase.SliceRefLabel(ref))
	if sliceCI := updated.GetPoolSlices(); len(sliceCI) > 0 {
		for _, used := range sliceCI {
			if used.GetAccount() == ref.GetAccount() && used.GetSlice() == ref.GetSlice() {
				fmt.Fprintf(app.Stdout(), "that slice still names it, so its checks are refused until it names another runner\n")
			}
		}
	}
	return nil
}

// pickRunner finds the runner a user named: by id, else by the name it is
// shown by or the one it registered with.
func pickRunner(daemons []*corev1.Runner, selector string) (*corev1.Runner, error) {
	selector = strings.TrimSpace(selector)
	for _, d := range daemons {
		if d.GetId() == selector {
			return d, nil
		}
	}
	var matches []*corev1.Runner
	for _, d := range daemons {
		if strings.EqualFold(d.GetDisplayName(), selector) || strings.EqualFold(d.GetName(), selector) {
			matches = append(matches, d)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return nil, clibase.UserError("daemon_not_found", "no runner "+selector, "gs runner status lists the runners you can manage; use the id from its first column.")
	}
	ids := make([]string, len(matches))
	for i, d := range matches {
		ids[i] = d.GetId() + " (" + d.GetAccount() + ")"
	}
	return nil, clibase.UserError("ambiguous_daemon", selector+" names more than one runner: "+strings.Join(ids, ", "), "Use the runner's id.")
}

func runStop(ctx context.Context, app clibase.App, opts clibase.Options, deps Deps, requestedName string) error {
	quiet := opts.Quiet || opts.JSONOutput()
	name, stopped, err := runnerd.StopService(ctx, runnerd.MergeServiceProbes(deps.ServiceProbes), app.HomeDir(), requestedName, quiet, app.Stdout())
	if err != nil {
		return err
	}
	if stopped {
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]string{
				"status": "stopped",
				"name":   name,
			})
		}
		return nil
	}
	out := map[string]string{
		"status": "manual",
		"hint":   "runners stop when their gs runner start process receives Ctrl-C; installed runners stop with gs runner stop [name] or gs runner uninstall [name]",
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if _, err := fmt.Fprintln(app.Stdout(), out["hint"]); err != nil {
		return err
	}
	return nil
}

func runRestart(ctx context.Context, app clibase.App, opts clibase.Options, deps Deps, requestedName string) error {
	quiet := opts.Quiet || opts.JSONOutput()
	name, err := runnerd.RestartService(ctx, runnerd.MergeServiceProbes(deps.ServiceProbes), app.HomeDir(), requestedName, quiet, app.Stdout())
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]string{
			"status": "restarted",
			"name":   name,
		})
	}
	return nil
}
