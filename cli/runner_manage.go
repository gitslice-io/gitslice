package cli

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func (r Runner) runRunnerStatus(ctx context.Context, opts commandOptions, forSlice string) error {
	var res *corev1.ListDaemonsResponse
	if err := r.withSession(ctx, func(s *Session) error {
		request := &corev1.ListDaemonsRequest{}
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
	out := runnerStatusOutput{Daemons: make([]runnerDaemonOutput, 0, len(res.GetDaemons()))}
	for _, daemon := range res.GetDaemons() {
		out.Daemons = append(out.Daemons, runnerDaemonToOutput(daemon))
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if len(out.Daemons) == 0 {
		fmt.Fprintln(r.Stdout, "no runners")
		return nil
	}
	w := tabwriter.NewWriter(r.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tACCOUNT\tRUNTIME\tVERSION\tSTATUS\tSPEC\t24H\tLABELS\tLAST_SEEN\tCI_FOR\tEXPOSED_TO")
	for _, daemon := range out.Daemons {
		name := daemon.shownName()
		if daemon.DisplayName != "" && daemon.DisplayName != daemon.Name {
			name += " (" + daemon.Name + ")"
		}
		exposed := firstNonEmpty(strings.Join(daemon.ExposedTo, ", "), "-")
		if !daemon.Manageable {
			exposed = "(exposed to you)"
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
		labels := firstNonEmpty(strings.Join(tags, ","), "-")
		statsCol := formatRunnerStatus24H(daemon.Stats24H)
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			daemon.ID,
			name,
			daemon.Account,
			daemon.Runtime,
			firstNonEmpty(daemon.Version, "-"),
			daemon.Status,
			firstNonEmpty(daemon.specSummary, "-"),
			statsCol,
			labels,
			daemon.LastSeenAt,
			firstNonEmpty(strings.Join(daemon.CISlices, ", "), "-"),
			exposed,
		)
	}
	return w.Flush()
}

func formatRunnerStatus24H(s *runnerStatsSummaryOutput) string {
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

type runnerCheckStatOutput struct {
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

type runnerStatsBucketOutput struct {
	BucketStart string `json:"bucket_start"`
	TotalRuns   int32  `json:"total_runs"`
	PassedRuns  int32  `json:"passed_runs"`
	FailedRuns  int32  `json:"failed_runs"`
	ErroredRuns int32  `json:"errored_runs"`
	QueueP50Ms  int64  `json:"queue_p50_ms"`
	RunP50Ms    int64  `json:"run_p50_ms"`
}

type runnerRecentRunOutput struct {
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

type runnerStatsOutput struct {
	Daemon     runnerDaemonOutput        `json:"daemon"`
	Window     string                    `json:"window"`
	Since      string                    `json:"since"`
	Until      string                    `json:"until"`
	Summary    *runnerStatsSummaryOutput `json:"summary"`
	Checks     []runnerCheckStatOutput   `json:"checks"`
	Buckets    []runnerStatsBucketOutput `json:"buckets"`
	RecentRuns []runnerRecentRunOutput   `json:"recent_runs"`
}

func (r Runner) runRunnerStats(ctx context.Context, opts commandOptions, selector, window string) error {
	var resp *corev1.GetDaemonStatsResponse
	if err := r.withSession(ctx, func(s *Session) error {
		listed, err := s.Runner().ListRunners(s.Ctx(), &corev1.ListDaemonsRequest{})
		if err != nil {
			return err
		}
		var target *corev1.AgentDaemon
		if strings.TrimSpace(selector) != "" {
			target, err = pickRunner(listed.GetDaemons(), selector)
			if err != nil {
				return err
			}
		} else {
			var manageable []*corev1.AgentDaemon
			var onlineManageable []*corev1.AgentDaemon
			for _, d := range listed.GetDaemons() {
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
				return userError("daemon_not_found", "no runners found", "Start one with gs runner start or gs runner install.")
			case len(manageable) == 1:
				target = manageable[0]
			case len(onlineManageable) == 1:
				target = onlineManageable[0]
			default:
				return userError("ambiguous_daemon", "multiple runners available; specify a runner name or id", "Run gs runner status to list them, then gs runner stats <runner>.")
			}
		}
		resp, err = s.Runner().GetRunnerStats(s.Ctx(), &corev1.GetDaemonStatsRequest{
			DaemonId: target.GetId(),
			Window:   window,
		})
		return err
	}); err != nil {
		return err
	}

	out := runnerStatsOutput{
		Daemon:     runnerDaemonToOutput(resp.GetDaemon()),
		Window:     resp.GetWindow(),
		Since:      resp.GetSince(),
		Until:      resp.GetUntil(),
		Summary:    runnerStatsSummaryToOutput(resp.GetSummary()),
		Checks:     make([]runnerCheckStatOutput, 0, len(resp.GetChecks())),
		Buckets:    make([]runnerStatsBucketOutput, 0, len(resp.GetBuckets())),
		RecentRuns: make([]runnerRecentRunOutput, 0, len(resp.GetRecentRuns())),
	}
	for _, c := range resp.GetChecks() {
		out.Checks = append(out.Checks, runnerCheckStatOutput{
			CheckName:    c.GetCheckName(),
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
		out.Buckets = append(out.Buckets, runnerStatsBucketOutput{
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
		out.RecentRuns = append(out.RecentRuns, runnerRecentRunOutput{
			ID:          rr.GetId(),
			ChangesetID: rr.GetChangesetId(),
			PatchsetID:  rr.GetPatchsetId(),
			CheckName:   rr.GetCheckName(),
			Status:      rr.GetStatus(),
			QueueMs:     rr.GetQueueMs(),
			DurationMs:  rr.GetDurationMs(),
			CreatedAt:   rr.GetCreatedAt(),
			StartedAt:   rr.GetStartedAt(),
			FinishedAt:  rr.GetFinishedAt(),
		})
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}

	d := out.Daemon
	fmt.Fprintf(r.Stdout, "runner: %s (%s)  status: %s  window: %s\n", d.shownName(), d.ID, d.Status, out.Window)
	if d.specSummary != "" {
		fmt.Fprintf(r.Stdout, "spec:   %s\n", d.specSummary)
	}
	s := out.Summary
	if s == nil || s.TotalRuns == 0 {
		fmt.Fprintf(r.Stdout, "no check runs recorded in the last %s\n", out.Window)
		return nil
	}
	fmt.Fprintf(r.Stdout, "runs:   %d total (%d passed, %d failed, %d errored, %d canceled, %d running, %d queued)  busy: %s\n",
		s.TotalRuns, s.PassedRuns, s.FailedRuns, s.ErroredRuns, s.CanceledRuns, s.RunningRuns, s.QueuedRuns, formatCompactMS(s.TotalExecMs))
	fmt.Fprintf(r.Stdout, "queue:  p50=%s  mean=%s  p95=%s\n",
		formatCompactMS(s.QueueP50Ms), formatCompactMS(s.QueueMeanMs), formatCompactMS(s.QueueP95Ms))
	fmt.Fprintf(r.Stdout, "run:    p50=%s  mean=%s  p95=%s\n",
		formatCompactMS(s.RunP50Ms), formatCompactMS(s.RunMeanMs), formatCompactMS(s.RunP95Ms))
	fmt.Fprintf(r.Stdout, "e2e:    p50=%s  mean=%s  p95=%s\n",
		formatCompactMS(s.TotalP50Ms), formatCompactMS(s.TotalMeanMs), formatCompactMS(s.TotalP95Ms))
	if len(out.Checks) > 0 {
		fmt.Fprintln(r.Stdout)
		w := tabwriter.NewWriter(r.Stdout, 0, 0, 2, ' ', 0)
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

func (r Runner) runRunnerLabel(ctx context.Context, opts commandOptions, selector string, input []string, add, remove, clear bool) error {
	var updated *corev1.AgentDaemon
	if err := r.withSession(ctx, func(s *Session) error {
		res, err := s.Runner().ListRunners(s.Ctx(), &corev1.ListDaemonsRequest{})
		if err != nil {
			return err
		}
		daemon, err := pickRunner(res.GetDaemons(), selector)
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
		updated, err = s.Runner().SetRunnerLabels(s.Ctx(), &corev1.SetDaemonLabelsRequest{
			DaemonId: daemon.GetId(),
			Labels:   next,
		})
		return err
	}); err != nil {
		return err
	}
	out := runnerDaemonToOutput(updated)
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if len(updated.GetLabels()) == 0 {
		fmt.Fprintf(r.Stdout, "%s (%s) labels cleared\n", out.shownName(), updated.GetId())
		return nil
	}
	fmt.Fprintf(r.Stdout, "%s (%s) labels: %s\n", out.shownName(), updated.GetId(), strings.Join(updated.GetLabels(), ", "))
	return nil
}

// runRunnerRename sets, or with an empty name clears, the name a runner is
// shown by.
func (r Runner) runRunnerRename(ctx context.Context, opts commandOptions, selector, newName string) error {
	var renamed *corev1.AgentDaemon
	if err := r.withSession(ctx, func(s *Session) error {
		res, err := s.Runner().ListRunners(s.Ctx(), &corev1.ListDaemonsRequest{})
		if err != nil {
			return err
		}
		daemon, err := pickRunner(res.GetDaemons(), selector)
		if err != nil {
			return err
		}
		renamed, err = s.Runner().RenameRunner(s.Ctx(), &corev1.RenameDaemonRequest{DaemonId: daemon.GetId(), DisplayName: newName})
		if err != nil {
			if grpcstatus.Code(err) == codes.AlreadyExists {
				return userError("name_taken", grpcstatus.Convert(err).Message(), "Pick another name; gs runner status lists the account's runners.")
			}
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	out := runnerDaemonToOutput(renamed)
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if renamed.GetDisplayName() == "" {
		fmt.Fprintf(r.Stdout, "%s is shown as %s again\n", renamed.GetId(), renamed.GetName())
		return nil
	}
	fmt.Fprintf(r.Stdout, "%s is now shown as %s (it still registers as %s)\n", renamed.GetId(), renamed.GetDisplayName(), renamed.GetName())
	return nil
}

// runRunnerExpose exposes a runner to a slice, or with expose false withdraws it.
func (r Runner) runRunnerExpose(ctx context.Context, opts commandOptions, selector, sliceArg string, expose bool) error {
	var updated *corev1.AgentDaemon
	var ref *corev1.SliceRef
	if err := r.withSession(ctx, func(s *Session) error {
		res, err := s.Runner().ListRunners(s.Ctx(), &corev1.ListDaemonsRequest{})
		if err != nil {
			return err
		}
		daemon, err := pickRunner(res.GetDaemons(), selector)
		if err != nil {
			return err
		}
		ref, err = s.ResolveSliceRef(sliceArg, false)
		if err != nil {
			return err
		}
		if expose {
			updated, err = s.Runner().ExposeRunner(s.Ctx(), &corev1.ExposeDaemonRequest{DaemonId: daemon.GetId(), Slice: ref})
		} else {
			updated, err = s.Runner().UnexposeRunner(s.Ctx(), &corev1.UnexposeDaemonRequest{DaemonId: daemon.GetId(), Slice: ref})
		}
		return err
	}); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, runnerDaemonToOutput(updated))
	}
	if opts.Quiet {
		return nil
	}
	name := firstNonEmpty(updated.GetDisplayName(), updated.GetName())
	if expose {
		fmt.Fprintf(r.Stdout, "%s (%s) is exposed to %s: its owners and admins can choose it with gs slice set-runner\n", name, updated.GetId(), sliceRefLabel(ref))
		return nil
	}
	fmt.Fprintf(r.Stdout, "%s (%s) is no longer exposed to %s\n", name, updated.GetId(), sliceRefLabel(ref))
	if sliceCI := updated.GetCiSlices(); len(sliceCI) > 0 {
		for _, used := range sliceCI {
			if used.GetAccount() == ref.GetAccount() && used.GetSlice() == ref.GetSlice() {
				fmt.Fprintf(r.Stdout, "that slice still names it, so its checks are refused until it names another runner\n")
			}
		}
	}
	return nil
}

// pickRunner finds the runner a user named: by id, else by the name it is
// shown by or the one it registered with.
func pickRunner(daemons []*corev1.AgentDaemon, selector string) (*corev1.AgentDaemon, error) {
	selector = strings.TrimSpace(selector)
	for _, d := range daemons {
		if d.GetId() == selector {
			return d, nil
		}
	}
	var matches []*corev1.AgentDaemon
	for _, d := range daemons {
		if strings.EqualFold(d.GetDisplayName(), selector) || strings.EqualFold(d.GetName(), selector) {
			matches = append(matches, d)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return nil, userError("daemon_not_found", "no runner "+selector, "gs runner status lists the runners you can manage; use the id from its first column.")
	}
	ids := make([]string, len(matches))
	for i, d := range matches {
		ids[i] = d.GetId() + " (" + d.GetAccount() + ")"
	}
	return nil, userError("ambiguous_daemon", selector+" names more than one runner: "+strings.Join(ids, ", "), "Use the runner's id.")
}

func (r Runner) runRunnerStop(opts commandOptions) error {
	out := map[string]string{
		"status": "manual",
		"hint":   "runners stop when their gs runner start process receives Ctrl-C; installed runners stop with gs runner uninstall <name>",
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if _, err := fmt.Fprintln(r.Stdout, "runners stop when their gs runner start process receives Ctrl-C; installed runners stop with gs runner uninstall <name>"); err != nil {
		return err
	}
	return nil
}
