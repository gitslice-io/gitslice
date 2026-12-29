package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/events"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type workflowWatchOptions struct {
	Changeset string
	RunID     string
	EventKind string
	Kinds     []string
	FailFast  bool
	Timeout   time.Duration
	Inbox     bool
	Once      bool
	Direct    bool
}

// watchAppearGrace is how long `gs workflow watch --changeset ...` waits after
// the initial snapshot when no matching runs exist yet. Variable for tests.
var watchAppearGrace = 15 * time.Second

// SetWatchAppearGraceForTest overrides watchAppearGrace for tests and returns
// a restore function.
func SetWatchAppearGraceForTest(d time.Duration) func() {
	prev := watchAppearGrace
	watchAppearGrace = d
	return func() { watchAppearGrace = prev }
}

// WatchNotificationOutput is the JSON output emitted for an inbox notification
// by `gs workflow watch --inbox`.
type WatchNotificationOutput struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Actor       string `json:"actor,omitempty"`
	Title       string `json:"title"`
	Body        string `json:"body,omitempty"`
	ChangesetID string `json:"changeset_id,omitempty"`
	Href        string `json:"href,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
}

// WatchCheckVerdictOutput summarizes one check verdict in WatchChangesetSummary.
type WatchCheckVerdictOutput struct {
	CheckKey     string `json:"check_key"`
	Status       string `json:"status"`
	Required     bool   `json:"required"`
	EvidenceKind string `json:"evidence_kind,omitempty"`
	RunID        string `json:"run_id,omitempty"`
	Summary      string `json:"summary,omitempty"`
}

// WatchChangesetSummary is the structured JSON output of `gs workflow watch [changeset]`.
type WatchChangesetSummary struct {
	ChangesetID  string                    `json:"changeset_id"`
	Changeset    string                    `json:"changeset"`
	PatchsetID   string                    `json:"patchset_id,omitempty"`
	Status       string                    `json:"status"` // "passed", "failed", "empty"
	Checks       []WatchCheckVerdictOutput `json:"checks,omitempty"`
	WorkflowRuns []WorkflowRunOutput       `json:"workflow_runs,omitempty"`
}

func openPushEventStream(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	direct bool,
	req *corev1.WatchEventsRequest,
) (<-chan *corev1.WatchEvent, <-chan error) {
	return events.OpenPushEventStream(
		ctx,
		conn,
		func(c context.Context) context.Context { return deps.authContext(c, cfg) },
		cfg.ServerAddr,
		cfg.Token,
		app.HomeDir(),
		direct,
		req,
	)
}

// StartChangesetPushWakeup opens a best-effort push listener for changesetID
// and signals the returned channel whenever checks or changeset status update.
func StartChangesetPushWakeup(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID string) (<-chan struct{}, func()) {
	return events.StartChangesetPushWakeup(
		ctx,
		conn,
		func(c context.Context) context.Context { return deps.authContext(c, cfg) },
		cfg.ServerAddr,
		cfg.Token,
		app.HomeDir(),
		changesetID,
	)
}

func runWatch(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, in workflowWatchOptions) error {
	if in.Once && !in.Inbox {
		return clibase.UserError("invalid_args", "--once can only be used with --inbox", "Usage: gs workflow watch --inbox [--changeset <id>] [--kind <kind>...] [--once] [--timeout 30m] [--json]")
	}
	if len(buildWatchKindFilter(in.Kinds)) > 0 && !in.Inbox {
		return clibase.UserError("invalid_args", "--kind can only be used with --inbox", "Usage: gs workflow watch --inbox [--changeset <id>] [--kind changeset.approved,changeset.ci_approved] [--once] [--json]")
	}
	if in.Inbox && (in.RunID != "" || in.EventKind != "") {
		return clibase.UserError("invalid_args", "--inbox cannot be combined with --run or --event", "Use --inbox (with optional --changeset / --kind) or watch a changeset / --run.")
	}
	if in.RunID != "" && in.Changeset != "" {
		return clibase.UserError("invalid_args", "cannot pass both a changeset and a run id", "Usage: gs workflow watch <wrun_...>")
	}
	if in.Timeout < 0 {
		return clibase.UserError("invalid_args", "--timeout must be zero or positive", "Pass a duration such as --timeout 20m or --timeout 0.")
	}
	watchCtx := ctx
	var cancel context.CancelFunc
	if in.Timeout > 0 {
		watchCtx, cancel = context.WithTimeout(ctx, in.Timeout)
		defer cancel()
	}

	return app.WithSession(watchCtx, func(s clibase.Session) error {
		switch {
		case in.Inbox:
			return watchInbox(app, deps, watchCtx, s, opts, in)
		case in.RunID != "":
			return watchSingleRun(app, deps, watchCtx, s, opts, in)
		default:
			return watchChangeset(app, deps, watchCtx, s, opts, in)
		}
	})
}

func buildWatchKindFilter(raw []string) map[string]struct{} {
	var out map[string]struct{}
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			k := strings.ToLower(strings.TrimSpace(part))
			if k == "" {
				continue
			}
			if out == nil {
				out = make(map[string]struct{})
			}
			out[k] = struct{}{}
		}
	}
	return out
}

func matchesInboxNotification(n *corev1.Notification, filterChangesetID string, kindFilter map[string]struct{}) bool {
	if n == nil {
		return false
	}
	if filterChangesetID != "" && strings.TrimSpace(n.GetChangesetId()) != filterChangesetID {
		return false
	}
	if len(kindFilter) > 0 {
		if _, ok := kindFilter[strings.ToLower(strings.TrimSpace(n.GetKind()))]; !ok {
			return false
		}
	}
	return true
}

func watchInbox(app clibase.App, deps Deps, ctx context.Context, s clibase.Session, opts clibase.Options, in workflowWatchOptions) error {
	filterChangesetID := strings.TrimSpace(in.Changeset)
	if filterChangesetID != "" {
		resolved, err := deps.resolveChangesetID(app, s, filterChangesetID)
		if err != nil {
			return err
		}
		filterChangesetID = strings.TrimSpace(resolved)
	}
	kindFilter := buildWatchKindFilter(in.Kinds)

	const maxSeenNotifIDs = 4096
	seenNotifIDs := map[string]struct{}{}
	seenNotifOrder := make([]string, 0, 128)
	markSeenNotif := func(id string) bool {
		id = strings.TrimSpace(id)
		if id == "" {
			return true
		}
		if _, dup := seenNotifIDs[id]; dup {
			return false
		}
		if len(seenNotifOrder) >= maxSeenNotifIDs {
			evict := seenNotifOrder[0]
			seenNotifOrder = seenNotifOrder[1:]
			delete(seenNotifIDs, evict)
		}
		seenNotifIDs[id] = struct{}{}
		seenNotifOrder = append(seenNotifOrder, id)
		return true
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	evCh, errCh := openPushEventStream(app, deps, streamCtx, s.Conn(), s.Config(), in.Direct, &corev1.WatchEventsRequest{
		IncludeInbox:    true,
		IncludeSnapshot: false,
	})
	for {
		select {
		case err, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if err != nil {
				return err
			}
		case ev, ok := <-evCh:
			if !ok {
				if errCh != nil {
					if err := <-errCh; err != nil {
						return err
					}
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s waiting for matching inbox notification", in.Timeout), "Increase --timeout or run without --timeout.")
				}
				return nil
			}
			if ev.GetKind() != "notification.created" || ev.GetNotification() == nil {
				continue
			}
			n := ev.GetNotification()
			if !markSeenNotif(n.GetId()) {
				continue
			}
			if !matchesInboxNotification(n, filterChangesetID, kindFilter) {
				continue
			}
			out := WatchNotificationOutput{
				ID:          n.GetId(),
				Kind:        n.GetKind(),
				Actor:       clibase.FirstNonEmpty(n.GetActorUsername(), n.GetActorSubjectId()),
				Title:       n.GetTitle(),
				Body:        n.GetBody(),
				ChangesetID: n.GetChangesetId(),
				Href:        n.GetHref(),
				CreatedAt:   n.GetCreatedAt(),
			}
			if opts.JSONOutput() {
				if in.Once {
					return app.WriteJSONOutput(opts, out)
				}
				if raw, merr := json.Marshal(out); merr == nil {
					fmt.Fprintln(app.Stdout(), string(raw))
				}
			} else if !opts.Quiet {
				line := fmt.Sprintf("[%s] %s", out.Kind, out.Title)
				if out.Body != "" {
					line += " — " + out.Body
				}
				fmt.Fprintln(app.Stdout(), line)
			}
			if in.Once {
				return nil
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s waiting for matching inbox notification", in.Timeout), "Increase --timeout or run without --timeout.")
			}
			return nil
		}
	}
}

func watchSingleRun(app clibase.App, deps Deps, ctx context.Context, s clibase.Session, opts clibase.Options, in workflowWatchOptions) error {
	runID := strings.TrimSpace(in.RunID)
	run, err := s.Workflow().GetRun(s.Ctx(), &corev1.GetRunRequest{RunId: runID})
	if err != nil {
		return WrapError(err)
	}
	if sup := strings.TrimSpace(run.GetSupersededByRunId()); sup != "" {
		if !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintf(app.Stderr(), "note: run %s was superseded by %s (watching %s)\n", runID, sup, sup)
		}
		runID = sup
		if latest, gerr := s.Workflow().GetRun(s.Ctx(), &corev1.GetRunRequest{RunId: runID}); gerr == nil && latest != nil {
			run = latest
		}
	}

	seenStatus := map[string]string{}
	handleRun := func(cur *corev1.WorkflowRun) (bool, error) {
		if cur == nil || cur.GetId() != runID {
			return false, nil
		}
		st := workflowRunDisplayStatus(cur)
		if seenStatus[runID] != st {
			seenStatus[runID] = st
			if !opts.Quiet && !opts.JSONOutput() {
				printWatchWorkflowRunLine(app, cur)
			}
		}
		if isTerminalWorkflowRun(cur) {
			out := workflowRunToOutput(cur)
			if opts.JSONOutput() {
				_ = app.WriteJSONOutput(opts, out)
			}
			if isFailedWorkflowRun(cur) {
				if !opts.Quiet && !opts.JSONOutput() {
					printWorkflowRunLogTail(app, s, cur)
				}
				return true, workflowRunFailureError(cur)
			}
			return true, nil
		}
		return false, nil
	}

	if done, herr := handleRun(run); done {
		return herr
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	evCh, errCh := openPushEventStream(app, deps, streamCtx, s.Conn(), s.Config(), in.Direct, &corev1.WatchEventsRequest{
		RunIds:          []string{runID},
		IncludeSnapshot: true,
	})
	for {
		select {
		case serr, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if serr != nil {
				return WrapError(serr)
			}
		case ev, ok := <-evCh:
			if !ok {
				if errCh != nil {
					if serr := <-errCh; serr != nil {
						return WrapError(serr)
					}
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s waiting for workflow run %s", in.Timeout, runID), "")
				}
				return nil
			}
			switch ev.GetKind() {
			case "run.updated":
				if done, herr := handleRun(ev.GetWorkflowRun()); done {
					return herr
				}
			case "resync", "snapshot":
				if refreshed, rerr := s.Workflow().GetRun(s.Ctx(), &corev1.GetRunRequest{RunId: runID}); rerr == nil && refreshed != nil {
					if done, herr := handleRun(refreshed); done {
						return herr
					}
				}
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s waiting for workflow run %s", in.Timeout, runID), "")
			}
			return nil
		}
	}
}

func watchChangeset(app clibase.App, deps Deps, ctx context.Context, s clibase.Session, opts clibase.Options, in workflowWatchOptions) error {
	csID, err := deps.resolveChangesetID(app, s, in.Changeset)
	if err != nil {
		return err
	}
	cs, err := s.GetChangeset(csID)
	if err != nil {
		return WrapError(err)
	}
	csID = cs.GetId()
	handle := clibase.FirstNonEmpty(displayChangesetID(cs), csID)
	patchsetID := cs.GetCurrentPatchsetId()

	verdicts := map[string]*corev1.CheckVerdict{}
	runs := map[string]*corev1.WorkflowRun{}
	seenVerdictStatus := map[string]string{}
	seenRunStatus := map[string]string{}

	observeVerdict := func(v *corev1.CheckVerdict) {
		if v == nil || strings.TrimSpace(v.GetCheckKey()) == "" {
			return
		}
		if patchsetID != "" && v.GetPatchsetId() != "" && v.GetPatchsetId() != patchsetID {
			return
		}
		key := v.GetCheckKey()
		verdicts[key] = v
		st := strings.ToLower(strings.TrimSpace(v.GetStatus()))
		if seenVerdictStatus[key] != st {
			seenVerdictStatus[key] = st
			if !opts.Quiet && !opts.JSONOutput() {
				fmt.Fprintf(app.Stdout(), "check %s: %s\n", key, st)
			}
		}
	}

	observeRun := func(r *corev1.WorkflowRun) {
		if r == nil || strings.TrimSpace(r.GetId()) == "" {
			return
		}
		if in.EventKind != "" && !strings.EqualFold(r.GetEventKind(), in.EventKind) {
			return
		}
		if in.EventKind == "" && patchsetID != "" && r.GetPatchsetId() != "" && r.GetPatchsetId() != patchsetID {
			return
		}
		runs[r.GetId()] = r
		st := workflowRunDisplayStatus(r)
		if seenRunStatus[r.GetId()] != st {
			seenRunStatus[r.GetId()] = st
			if !opts.Quiet && !opts.JSONOutput() {
				printWatchWorkflowRunLine(app, r)
			}
		}
	}

	refreshAll := func() {
		if in.EventKind == "" {
			if resp, cerr := s.Check().ListChecks(s.Ctx(), &corev1.ListChecksRequest{
				ChangesetId: csID,
				PatchsetId:  patchsetID,
			}); cerr == nil && resp != nil {
				for _, v := range resp.GetChecks() {
					observeVerdict(v)
				}
			}
		}
		req := &corev1.ListRunsRequest{
			ChangesetId: csID,
			EventKind:   in.EventKind,
			Limit:       100,
		}
		if in.EventKind == "" && patchsetID != "" {
			req.PatchsetId = patchsetID
		}
		if resp, rerr := s.Workflow().ListRuns(s.Ctx(), req); rerr == nil && resp != nil {
			for _, r := range resp.GetRuns() {
				observeRun(r)
			}
		}
	}

	buildSummary := func() (WatchChangesetSummary, bool, bool) {
		summary := WatchChangesetSummary{
			ChangesetID: csID,
			Changeset:   handle,
			PatchsetID:  patchsetID,
			Status:      "passed",
		}
		allDone := len(verdicts) > 0 || len(runs) > 0
		anyFailed := false

		vKeys := make([]string, 0, len(verdicts))
		for k := range verdicts {
			vKeys = append(vKeys, k)
		}
		sort.Strings(vKeys)
		for _, k := range vKeys {
			v := verdicts[k]
			st := strings.ToLower(strings.TrimSpace(v.GetStatus()))
			if !isTerminalCheckVerdictStatus(st) {
				allDone = false
			}
			if isFailedCheckStatus(st) {
				anyFailed = true
			}
			summary.Checks = append(summary.Checks, WatchCheckVerdictOutput{
				CheckKey:     v.GetCheckKey(),
				Status:       v.GetStatus(),
				Required:     v.GetRequired(),
				EvidenceKind: v.GetActiveEvidence().GetEvidenceKind(),
				RunID:        v.GetActiveEvidence().GetRunId(),
				Summary:      v.GetActiveEvidence().GetSummary(),
			})
		}

		rIDs := make([]string, 0, len(runs))
		for id := range runs {
			rIDs = append(rIDs, id)
		}
		sort.Strings(rIDs)
		for _, id := range rIDs {
			r := runs[id]
			if !isTerminalWorkflowRun(r) {
				allDone = false
			}
			if isFailedWorkflowRun(r) {
				anyFailed = true
			}
			summary.WorkflowRuns = append(summary.WorkflowRuns, workflowRunToOutput(r))
		}

		if len(verdicts) == 0 && len(runs) == 0 {
			summary.Status = "empty"
		} else if anyFailed {
			summary.Status = "failed"
		}
		return summary, allDone, anyFailed
	}

	finalize := func(summary WatchChangesetSummary, anyFailed bool) error {
		if opts.JSONOutput() {
			if err := app.WriteJSONOutput(opts, summary); err != nil {
				return err
			}
		}
		if anyFailed {
			if !opts.Quiet && !opts.JSONOutput() {
				for _, r := range runs {
					if isFailedWorkflowRun(r) {
						printWorkflowRunLogTail(app, s, r)
					}
				}
			}
			return clibase.UserError("watch_failed", fmt.Sprintf("one or more checks or workflow runs failed on %s", handle), fmt.Sprintf("Run gs workflow runs --changeset %s or gs cs checks %s to inspect.", handle, handle))
		}
		return nil
	}

	refreshAll()
	if summary, allDone, anyFailed := buildSummary(); allDone || (in.FailFast && anyFailed) {
		return finalize(summary, anyFailed)
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	evCh, errCh := openPushEventStream(app, deps, streamCtx, s.Conn(), s.Config(), in.Direct, &corev1.WatchEventsRequest{
		ChangesetIds:    []string{csID},
		IncludeSnapshot: true,
	})

	refreshAll()
	if summary, allDone, anyFailed := buildSummary(); allDone || (in.FailFast && anyFailed) {
		return finalize(summary, anyFailed)
	}

	var graceTimer *time.Timer
	var graceC <-chan time.Time
	if len(verdicts) == 0 && len(runs) == 0 && watchAppearGrace > 0 {
		graceTimer = time.NewTimer(watchAppearGrace)
		graceC = graceTimer.C
		defer graceTimer.Stop()
	}

	for {
		select {
		case serr, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if serr != nil {
				return WrapError(serr)
			}
		case ev, ok := <-evCh:
			if !ok {
				if errCh != nil {
					if serr := <-errCh; serr != nil {
						return WrapError(serr)
					}
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s waiting for checks/workflows on %s", in.Timeout, handle), "")
				}
				summary, _, anyFailed := buildSummary()
				return finalize(summary, anyFailed)
			}
			switch ev.GetKind() {
			case "check.updated":
				if in.EventKind == "" {
					observeVerdict(ev.GetCheckVerdict())
				}
			case "run.updated":
				observeRun(ev.GetWorkflowRun())
			case "resync", "snapshot", "changeset.updated":
				refreshAll()
			}
			if len(verdicts) > 0 || len(runs) > 0 {
				if graceTimer != nil {
					graceTimer.Stop()
					graceTimer = nil
					graceC = nil
				}
			}
			if summary, allDone, anyFailed := buildSummary(); allDone || (in.FailFast && anyFailed) {
				return finalize(summary, anyFailed)
			}
		case <-graceC:
			refreshAll()
			summary, _, anyFailed := buildSummary()
			return finalize(summary, anyFailed)
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return clibase.UserError("watch_timeout", fmt.Sprintf("timed out after %s waiting for checks/workflows on %s", in.Timeout, handle), "")
			}
			return nil
		}
	}
}

func printWatchWorkflowRunLine(app clibase.App, run *corev1.WorkflowRun) {
	if run == nil {
		return
	}
	st := workflowRunDisplayStatus(run)
	parts := []string{run.GetId()}
	if runner := clibase.FirstNonEmpty(run.GetAssignedRunnerName(), run.GetAssignedRunnerId()); runner != "" {
		parts = append(parts, "on "+runner)
	}
	if dur := formatCheckRunDuration(workflowRunDurationMs(run)); dur != "" {
		parts = append(parts, dur)
	}
	fmt.Fprintf(app.Stdout(), "workflow %s: %s (%s)\n", clibase.FirstNonEmpty(run.GetWorkflowId(), run.GetId()), st, strings.Join(parts, ", "))
}

func printWorkflowRunLogTail(app clibase.App, s clibase.Session, run *corev1.WorkflowRun) {
	if run == nil || s == nil {
		return
	}
	logs, err := fetchAllDurableRunLogs(s.Ctx(), s.Workflow(), run.GetId())
	if err != nil {
		return
	}
	text := joinWorkflowRunLogs(logs)
	if strings.TrimSpace(text) == "" {
		if msg := strings.TrimSpace(clibase.FirstNonEmpty(run.GetError(), run.GetReason())); msg != "" {
			fmt.Fprintf(app.Stderr(), "workflow %s (%s): %s\n", run.GetWorkflowId(), run.GetId(), msg)
		}
		return
	}
	if excerpts := ExtractFailureExcerpts(text, 30, 30); excerpts != "" {
		fmt.Fprintf(app.Stderr(), "--- failure excerpts from %s (%s); full log: gs workflow logs %s ---\n", run.GetWorkflowId(), run.GetId(), run.GetId())
		fmt.Fprint(app.Stderr(), excerpts)
		return
	}
	fmt.Fprintf(app.Stderr(), "--- last lines of %s (%s); full log: gs workflow logs %s ---\n", run.GetWorkflowId(), run.GetId(), run.GetId())
	fmt.Fprint(app.Stderr(), tailLines(text, 30))
}
