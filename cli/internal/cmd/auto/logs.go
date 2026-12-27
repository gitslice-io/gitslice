package auto

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func resolveAutomationLogsArgs(flagChangeset string, args []string) (changeset, target string, err error) {
	flagChangeset = strings.TrimSpace(flagChangeset)
	switch len(args) {
	case 0:
		if flagChangeset == "" {
			return "", "", clibase.UserError("invalid_args", "pass a run id or --changeset <id> [automation]", "Usage: gs auto logs <run-id> [--follow] | gs auto logs --changeset <id> [automation] [--follow]")
		}
		return flagChangeset, "", nil
	case 1:
		return flagChangeset, strings.TrimSpace(args[0]), nil
	case 2:
		if flagChangeset != "" {
			return "", "", clibase.UserError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: gs auto logs [changeset] <automation> [--follow]")
		}
		return strings.TrimSpace(args[0]), strings.TrimSpace(args[1]), nil
	default:
		return "", "", clibase.UserError("invalid_args", fmt.Sprintf("expected at most 2 arguments, got %d", len(args)), "Usage: gs auto logs [changeset] <run-id|automation> [--follow]")
	}
}

func automationNameMatches(fullID, query string) bool {
	fullID = strings.TrimSpace(fullID)
	query = strings.TrimSpace(query)
	if query == "" {
		return true
	}
	if fullID == query {
		return true
	}
	if idx := strings.LastIndex(fullID, "/"); idx >= 0 && fullID[idx+1:] == query {
		return true
	}
	return false
}

const supersededQueuedPrefix = "superseded by newer queued run "

func extractSupersededRunID(run *corev1.AutomationRun) string {
	if run == nil || run.GetStatus() != "canceled" {
		return ""
	}
	errText := strings.TrimSpace(run.GetError())
	if !strings.HasPrefix(errText, supersededQueuedPrefix) {
		return ""
	}
	rest := strings.TrimSpace(strings.TrimPrefix(errText, supersededQueuedPrefix))
	fields := strings.Fields(rest)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "arun_") {
		return ""
	}
	return fields[0]
}

// resolveSupersedingRun follows a collapse-queued supersession chain (up to 8
// hops) so callers asking for a changeset's deploy logs reach the coalesced
// run that actually shipped the changeset.
func resolveSupersedingRun(s clibase.Session, run *corev1.AutomationRun) (resolved *corev1.AutomationRun, collapsedFrom string) {
	if run == nil {
		return nil, ""
	}
	cur := run
	seen := map[string]bool{cur.GetId(): true}
	for hop := 0; hop < 8; hop++ {
		nextID := extractSupersededRunID(cur)
		if nextID == "" || seen[nextID] {
			break
		}
		nextRun, err := s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: nextID})
		if err != nil || nextRun == nil {
			break
		}
		if collapsedFrom == "" {
			collapsedFrom = cur.GetId()
		}
		seen[nextID] = true
		cur = nextRun
	}
	return cur, collapsedFrom
}

func selectChangesetAutomationRun(runs []*corev1.AutomationRun, changesetLabel, target, eventKind string) (*corev1.AutomationRun, error) {
	target = strings.TrimSpace(target)
	eventKind = strings.TrimSpace(eventKind)
	var matches []*corev1.AutomationRun
	for _, run := range runs {
		if target != "" && !automationNameMatches(run.GetAutomationId(), target) {
			continue
		}
		if eventKind != "" && !strings.EqualFold(run.GetEventKind(), eventKind) {
			continue
		}
		matches = append(matches, run)
	}
	if len(matches) == 0 {
		if target != "" {
			return nil, clibase.UserError("automation_run_not_found",
				fmt.Sprintf("no automation run matching %q for changeset %s", target, changesetLabel),
				fmt.Sprintf("Run gs auto runs --changeset %s to see all runs for this changeset.", changesetLabel))
		}
		return nil, clibase.UserError("automation_run_not_found",
			fmt.Sprintf("no automation runs found for changeset %s", changesetLabel),
			fmt.Sprintf("Run gs auto runs --changeset %s to inspect runs.", changesetLabel))
	}
	// If the caller named a specific automation, newest matching run wins
	// (preferring push runs over earlier changeset runs when no --event was set).
	if target != "" {
		if eventKind == "" {
			for _, run := range matches {
				if run.GetEventKind() == "push" {
					return run, nil
				}
			}
		}
		return matches[0], nil
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	// Multiple automations ran for this changeset: list them so the caller can pick one.
	var names []string
	seen := map[string]bool{}
	for _, run := range matches {
		label := fmt.Sprintf("%s (%s, %s)", run.GetAutomationId(), run.GetEventKind(), run.GetId())
		if !seen[run.GetAutomationId()+"/"+run.GetEventKind()] {
			seen[run.GetAutomationId()+"/"+run.GetEventKind()] = true
			names = append(names, label)
		}
	}
	return nil, clibase.UserError("ambiguous_automation_run",
		fmt.Sprintf("multiple automation runs exist for changeset %s: %s", changesetLabel, strings.Join(names, ", ")),
		fmt.Sprintf("Pass the automation name or run id: gs auto logs --changeset %s <automation> [--follow]", changesetLabel))
}

func resolveAutomationLogRun(app clibase.App, ctx context.Context, changeset, target, eventKind string, waitForAppear bool) (runID, collapsedFrom string, err error) {
	changeset = strings.TrimSpace(changeset)
	target = strings.TrimSpace(target)
	if changeset == "" && strings.HasPrefix(target, "arun_") {
		// Direct run ID lookup: check if it was collapsed into a newer run.
		if err := app.WithSession(ctx, func(s clibase.Session) error {
			run, gerr := s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: target})
			if gerr != nil {
				// Let the caller's log fetch return the server error if GetAutomationRun fails.
				runID = target
				return nil
			}
			resolved, from := resolveSupersedingRun(s, run)
			runID = resolved.GetId()
			collapsedFrom = from
			return nil
		}); err != nil {
			return "", "", err
		}
		return runID, collapsedFrom, nil
	}
	if changeset == "" && !strings.HasPrefix(target, "arun_") && !strings.HasPrefix(target, "run_") {
		if state, serr := readWorkspaceState(app); serr == nil && strings.TrimSpace(state.CurrentChangesetID) != "" {
			changeset = strings.TrimSpace(state.CurrentChangesetID)
		}
	}
	if changeset == "" {
		return target, "", nil
	}

	// Resolve by changeset (+ optional automation name / event kind). When
	// --follow is requested immediately after gs submit, wait briefly for
	// async push fan-out to create the run row.
	deadline := time.Now()
	if waitForAppear {
		deadline = deadline.Add(10 * time.Second)
	}
	var lastErr error
	for {
		err := app.WithSession(ctx, func(s clibase.Session) error {
			fullID, ferr := fullAutomationChangesetID(s, changeset)
			if ferr != nil {
				return ferr
			}
			resp, lerr := s.Automation().ListAutomationRuns(s.Ctx(), &corev1.ListAutomationRunsRequest{
				ChangesetId: fullID,
				Limit:       100,
			})
			if lerr != nil {
				return WrapError(lerr)
			}
			chosen, serr := selectChangesetAutomationRun(resp.GetRuns(), changeset, target, eventKind)
			if serr != nil {
				return serr
			}
			resolved, from := resolveSupersedingRun(s, chosen)
			runID = resolved.GetId()
			collapsedFrom = from
			return nil
		})
		if err == nil {
			return runID, collapsedFrom, nil
		}
		lastErr = err
		if !waitForAppear || !clibase.IsUserErrorCode(err, "automation_run_not_found") || time.Now().After(deadline) {
			return "", "", lastErr
		}
		if serr := sleepWithContext(ctx, 500*time.Millisecond); serr != nil {
			return "", "", serr
		}
	}
}

// linkedCheckRunForAutomation returns the latest daemon CheckRun ID owned by
// an automation run (if any), so `gs auto logs` streams container/daemon check
// logs transparently when the automation executes on a CI daemon.
func linkedCheckRunForAutomation(app clibase.App, ctx context.Context, runID string) string {
	if !strings.HasPrefix(strings.TrimSpace(runID), "arun_") {
		return ""
	}
	var checkRunID string
	_ = app.WithSession(ctx, func(s clibase.Session) error {
		run, err := s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: strings.TrimSpace(runID)})
		if err != nil || run == nil || strings.TrimSpace(run.GetChangesetId()) == "" {
			return nil
		}
		crResp, err := s.Check().ListCheckRuns(s.Ctx(), &corev1.ListCheckRunsRequest{
			ChangesetId: run.GetChangesetId(),
			PatchsetId:  run.GetPatchsetId(),
		})
		if err != nil {
			return nil
		}
		var best *corev1.CheckRun
		for _, cr := range crResp.GetRuns() {
			if cr.GetAutomationRunId() != run.GetId() {
				continue
			}
			if best == nil || cr.GetAttempt() > best.GetAttempt() ||
				(cr.GetAttempt() == best.GetAttempt() && cr.GetCreatedAt() > best.GetCreatedAt()) {
				best = cr
			}
		}
		if best != nil {
			checkRunID = best.GetId()
		}
		return nil
	})
	return checkRunID
}

type logsCommandOptions struct {
	Changeset string
	Target    string
	EventKind string
	Follow    bool
	Timeout   time.Duration
	JSONL     bool
	Filter    LogFilterOptions
}

func runLogsFiltered(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, changeset, target, eventKind string, follow bool, filter LogFilterOptions) error {
	return runLogsWithOptions(app, deps, ctx, opts, logsCommandOptions{
		Changeset: changeset,
		Target:    target,
		EventKind: eventKind,
		Follow:    follow,
		Filter:    filter,
	})
}

func runLogsWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, in logsCommandOptions) error {
	re, err := in.Filter.Validate()
	if err != nil {
		return err
	}
	runID, collapsedFrom, err := resolveAutomationLogRun(app, ctx, in.Changeset, in.Target, in.EventKind, in.Follow)
	if err != nil {
		if in.Target != "" && !strings.HasPrefix(in.Target, "arun_") {
			return runCheckLogsWithOptions(app, deps, ctx, opts, in.Changeset, in.Target, in.Follow, in.Timeout, in.JSONL, in.Filter)
		}
		return err
	}
	if strings.HasPrefix(runID, "run_") {
		return runCheckLogsWithOptions(app, deps, ctx, opts, in.Changeset, runID, in.Follow, in.Timeout, in.JSONL, in.Filter)
	}
	if linked := linkedCheckRunForAutomation(app, ctx, runID); linked != "" {
		return runCheckLogsWithOptions(app, deps, ctx, opts, in.Changeset, linked, in.Follow, in.Timeout, in.JSONL, in.Filter)
	}
	if !in.Filter.Active() {
		return streamResolvedAutomationLogs(app, deps, ctx, opts, in.Changeset, runID, collapsedFrom, in.Follow, in.Timeout, in.JSONL)
	}
	if collapsedFrom != "" && !opts.Quiet && !opts.JSONOutput() && !in.JSONL {
		fmt.Fprintf(app.Stderr(), "note: run %s was collapsed into %s (showing %s)\n", collapsedFrom, runID, runID)
	}
	// Live tail-follow (`gs auto logs -f <run> --tail N`): show the last N
	// buffered lines and keep streaming new chunks until the run completes.
	if in.Follow && !opts.JSONOutput() && !in.JSONL && in.Filter.Tail > 0 && strings.TrimSpace(in.Filter.Grep) == "" && !in.Filter.Failures {
		_, err := followAutomationRunUnified(app, deps, ctx, runID, followAutomationOptions{
			Tail:          in.Filter.Tail,
			Quiet:         opts.Quiet,
			Timeout:       in.Timeout,
			CollapsedFrom: collapsedFrom,
		})
		return err
	}
	all, finalRun, followErr := collectAutomationRunLogs(app, deps, ctx, runID, in.Follow, in.Timeout)
	if followErr != nil && !clibase.IsUserErrorCode(followErr, "automation_failed") {
		return followErr
	}
	var b strings.Builder
	for _, l := range all {
		b.WriteString(l.Chunk)
	}
	raw := b.String()
	text := FilterLogText(raw, in.Filter, re)
	if in.JSONL {
		emitFollowJSONL(app, FollowJSONLEvent{
			Type:   "log",
			RunID:  runID,
			Stream: "stdout",
			Chunk:  text,
		})
		if finalRun != nil {
			out := automationRunToOutput(finalRun)
			emitFollowJSONL(app, FollowJSONLEvent{
				Type:       "summary",
				RunID:      finalRun.GetId(),
				Automation: finalRun.GetAutomationId(),
				Status:     finalRun.GetStatus(),
				WebURL:     runWebURL(finalRun.GetId()),
				Error:      finalRun.GetError(),
				DurationMs: out.DurationMs,
				Run:        &out,
			})
		}
		if in.Follow && finalRun != nil && finalRun.GetStatus() != "succeeded" {
			return automationRunFailureError(finalRun)
		}
		return nil
	}
	if opts.JSONOutput() {
		payload := map[string]any{"run_id": runID, "web_url": runWebURL(runID), "log": text}
		if collapsedFrom != "" {
			payload["collapsed_from"] = collapsedFrom
		}
		if in.Filter.Failures {
			payload["failures_only"] = true
		}
		if finalRun != nil && finalRun.Status != "" {
			payload["status"] = finalRun.Status
		}
		if err := app.WriteJSONOutput(opts, payload); err != nil {
			return err
		}
		if in.Follow && finalRun != nil && finalRun.Status != "succeeded" {
			return automationRunFailureError(finalRun)
		}
		return nil
	}
	if !opts.Quiet {
		if in.Filter.Failures && text == "" && strings.TrimSpace(raw) != "" {
			fmt.Fprintln(app.Stderr(), "note: no failure lines matched; omit --failures or pass --tail <n> to inspect the log")
		}
		fmt.Fprint(app.Stdout(), text)
	}
	if in.Follow && finalRun != nil && finalRun.Status != "succeeded" {
		return automationRunFailureError(finalRun)
	}
	return nil
}

var autoFollowPollInterval = 1500 * time.Millisecond

func automationRunFailureError(run *corev1.AutomationRun) error {
	msg := fmt.Sprintf("automation run %s ended with status %s", run.GetId(), run.GetStatus())
	if run.GetError() != "" {
		msg += ": " + run.GetError()
	}
	hint := ""
	if webURL := runWebURL(run.GetId()); webURL != "" {
		hint = "view: " + webURL
	}
	return clibase.UserError("automation_failed", msg, hint)
}

type automationStepLogsSnapshot struct {
	StepIndex  int32
	StepID     string
	StepName   string
	Status     string
	SkipReason string
	Run        *corev1.AutomationRun
	Logs       []*corev1.AutomationRunLog
}

func listOrderedPipelineChildren(s clibase.Session, parentRunID string) []*corev1.AutomationRun {
	resp, err := s.Automation().ListAutomationRuns(s.Ctx(), &corev1.ListAutomationRunsRequest{
		ParentRunId: parentRunID,
		Limit:       200,
	})
	if err != nil || len(resp.GetRuns()) == 0 {
		return nil
	}
	children := append([]*corev1.AutomationRun(nil), resp.GetRuns()...)
	hasStepIndex := false
	for _, c := range children {
		if c.GetStepIndex() > 0 {
			hasStepIndex = true
			break
		}
	}
	if hasStepIndex {
		sort.SliceStable(children, func(i, j int) bool {
			return children[i].GetStepIndex() < children[j].GetStepIndex()
		})
	}
	return children
}

func drainAutomationRunLogs(s clibase.Session, runID string, after int64) ([]*corev1.AutomationRunLog, int64, error) {
	var out []*corev1.AutomationRunLog
	for {
		resp, err := s.Automation().ListAutomationRunLogs(s.Ctx(), &corev1.ListAutomationRunLogsRequest{
			RunId:    runID,
			AfterSeq: after,
		})
		if err != nil {
			return out, after, WrapError(err)
		}
		if len(resp.Logs) == 0 {
			return out, after, nil
		}
		out = append(out, resp.Logs...)
		next := resp.Logs[len(resp.Logs)-1].Seq
		if next <= after {
			return out, after, nil
		}
		after = next
	}
}

func collectPipelineStepLogs(s clibase.Session, parent *corev1.AutomationRun) []automationStepLogsSnapshot {
	children := listOrderedPipelineChildren(s, parent.GetId())
	entries := buildOrderedPipelineEntries(parent, children)
	if len(entries) == 0 {
		return nil
	}
	snapshots := make([]automationStepLogsSnapshot, 0, len(entries))
	for _, e := range entries {
		if e.child == nil {
			if strings.EqualFold(e.status, "skipped") {
				snapshots = append(snapshots, automationStepLogsSnapshot{
					StepIndex:  e.index,
					StepID:     e.stepID,
					StepName:   pipelineStepDisplayName(e),
					Status:     "skipped",
					SkipReason: e.skipReason,
				})
			}
			continue
		}
		logs, _, _ := drainAutomationRunLogs(s, e.child.GetId(), 0)
		snapshots = append(snapshots, automationStepLogsSnapshot{
			StepIndex: e.index,
			StepID:    e.stepID,
			StepName:  pipelineStepDisplayName(e),
			Status:    e.child.GetStatus(),
			Run:       e.child,
			Logs:      logs,
		})
	}
	return snapshots
}

func collectAutomationRunWithStepsLogs(app clibase.App, deps Deps, ctx context.Context, runID string, follow bool, timeout time.Duration) ([]*corev1.AutomationRunLog, []automationStepLogsSnapshot, *corev1.AutomationRun, error) {
	runID = strings.TrimSpace(runID)
	if follow {
		res, err := followAutomationRunUnified(app, deps, ctx, runID, followAutomationOptions{
			CollectOnly: true,
			Timeout:     timeout,
		})
		if res == nil {
			return nil, nil, nil, err
		}
		return res.ParentLogs, res.StepSnapshots, res.FinalRun, err
	}
	var parentLogs []*corev1.AutomationRunLog
	var stepLogs []automationStepLogsSnapshot
	var finalRun *corev1.AutomationRun
	err := app.WithSession(ctx, func(s clibase.Session) error {
		chunk, _, derr := drainAutomationRunLogs(s, runID, 0)
		if derr != nil {
			return derr
		}
		parentLogs = chunk
		if run, gerr := s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: runID}); gerr == nil && run != nil {
			finalRun = run
			if run.GetAction() == "steps" {
				stepLogs = collectPipelineStepLogs(s, run)
			}
		}
		return nil
	})
	return parentLogs, stepLogs, finalRun, err
}

func collectAutomationRunLogs(app clibase.App, deps Deps, ctx context.Context, runID string, follow bool, timeout time.Duration) ([]*corev1.AutomationRunLog, *corev1.AutomationRun, error) {
	parentLogs, stepLogs, finalRun, err := collectAutomationRunWithStepsLogs(app, deps, ctx, runID, follow, timeout)
	if err != nil && !clibase.IsUserErrorCode(err, "automation_failed") {
		return nil, finalRun, err
	}
	if len(stepLogs) == 0 {
		return parentLogs, finalRun, err
	}
	all := append([]*corev1.AutomationRunLog(nil), parentLogs...)
	for _, st := range stepLogs {
		all = append(all, st.Logs...)
	}
	return all, finalRun, err
}

func serializeRunLogEntries(logs []*corev1.AutomationRunLog) []map[string]any {
	lines := make([]map[string]any, 0, len(logs))
	for _, l := range logs {
		lines = append(lines, map[string]any{"seq": l.Seq, "stream": l.Stream, "chunk": l.Chunk, "created_at": l.CreatedAt})
	}
	return lines
}

func streamResolvedAutomationLogs(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, changeset, runID, collapsedFrom string, follow bool, timeout time.Duration, jsonl bool) error {
	if collapsedFrom != "" && !opts.Quiet && !opts.JSONOutput() && !jsonl {
		if changeset != "" {
			fmt.Fprintf(app.Stderr(), "note: run %s for changeset %s was collapsed into %s (showing %s)\n", collapsedFrom, changeset, runID, runID)
		} else {
			fmt.Fprintf(app.Stderr(), "note: run %s was collapsed into %s (showing %s)\n", collapsedFrom, runID, runID)
		}
	}
	if follow && !opts.JSONOutput() {
		if collapsedFrom != "" && jsonl {
			emitFollowJSONL(app, FollowJSONLEvent{
				Type:         "superseded",
				RunID:        collapsedFrom,
				SupersededBy: runID,
				WebURL:       runWebURL(runID),
			})
		}
		_, err := followAutomationRunUnified(app, deps, ctx, runID, followAutomationOptions{
			Quiet:         opts.Quiet,
			JSONL:         jsonl,
			Timeout:       timeout,
			CollapsedFrom: collapsedFrom,
		})
		return err
	}
	all, stepLogs, finalRun, err := collectAutomationRunWithStepsLogs(app, deps, ctx, runID, follow, timeout)
	if err != nil && !clibase.IsUserErrorCode(err, "automation_failed") {
		return err
	}
	if jsonl {
		if collapsedFrom != "" {
			emitFollowJSONL(app, FollowJSONLEvent{
				Type:         "superseded",
				RunID:        collapsedFrom,
				SupersededBy: runID,
				WebURL:       runWebURL(runID),
			})
		}
		for _, l := range all {
			streamName := strings.TrimSpace(l.GetStream())
			if streamName == "" {
				streamName = "stdout"
			}
			emitFollowJSONL(app, FollowJSONLEvent{
				Type:      "log",
				Timestamp: l.GetCreatedAt(),
				RunID:     runID,
				Seq:       l.GetSeq(),
				Stream:    streamName,
				Chunk:     l.GetChunk(),
			})
		}
		for i, st := range stepLogs {
			num := st.StepIndex
			if num <= 0 {
				num = int32(i + 1)
			}
			name := clibase.FirstNonEmpty(st.StepID, fmt.Sprintf("step_%d", num))
			if st.Run == nil {
				emitFollowJSONL(app, FollowJSONLEvent{
					Type:        "step",
					ParentRunID: runID,
					StepIndex:   num,
					StepID:      name,
					StepName:    clibase.FirstNonEmpty(st.StepName, name),
					Status:      clibase.FirstNonEmpty(st.Status, "skipped"),
					SkipReason:  st.SkipReason,
				})
				continue
			}
			emitFollowJSONL(app, FollowJSONLEvent{
				Type:        "step",
				RunID:       st.Run.GetId(),
				ParentRunID: runID,
				StepIndex:   num,
				StepID:      name,
				StepName:    clibase.FirstNonEmpty(st.StepName, name),
				Status:      st.Run.GetStatus(),
				WebURL:      runWebURL(st.Run.GetId()),
				Error:       st.Run.GetError(),
			})
			for _, l := range st.Logs {
				streamName := strings.TrimSpace(l.GetStream())
				if streamName == "" {
					streamName = "stdout"
				}
				emitFollowJSONL(app, FollowJSONLEvent{
					Type:        "log",
					Timestamp:   l.GetCreatedAt(),
					RunID:       st.Run.GetId(),
					ParentRunID: runID,
					StepIndex:   num,
					StepID:      name,
					Seq:         l.GetSeq(),
					Stream:      streamName,
					Chunk:       l.GetChunk(),
				})
			}
		}
		if finalRun != nil {
			out := automationRunToOutput(finalRun)
			emitFollowJSONL(app, FollowJSONLEvent{
				Type:       "summary",
				RunID:      finalRun.GetId(),
				Automation: finalRun.GetAutomationId(),
				Status:     finalRun.GetStatus(),
				WebURL:     runWebURL(finalRun.GetId()),
				Error:      finalRun.GetError(),
				DurationMs: out.DurationMs,
				Run:        &out,
			})
		}
		if follow && finalRun != nil && finalRun.GetStatus() != "succeeded" {
			return automationRunFailureError(finalRun)
		}
		return nil
	}
	if opts.JSONOutput() {
		effectiveRunID := runID
		if finalRun != nil && strings.TrimSpace(finalRun.GetId()) != "" {
			effectiveRunID = finalRun.GetId()
		}
		payload := map[string]any{
			"run_id":  effectiveRunID,
			"web_url": runWebURL(effectiveRunID),
			"logs":    serializeRunLogEntries(all),
		}
		if collapsedFrom != "" {
			payload["collapsed_from"] = collapsedFrom
		}
		if finalRun != nil && finalRun.GetStatus() != "" {
			payload["status"] = finalRun.GetStatus()
		}
		if len(stepLogs) > 0 {
			stepsPayload := make([]map[string]any, 0, len(stepLogs))
			for i, st := range stepLogs {
				num := int(st.StepIndex)
				if num <= 0 && st.Run != nil {
					num = int(st.Run.GetStepIndex())
				}
				if num <= 0 {
					num = i + 1
				}
				name := st.StepID
				if name == "" && st.Run != nil {
					name = st.Run.GetStepId()
				}
				if name == "" {
					name = fmt.Sprintf("step_%d", num)
				}
				if st.Run == nil {
					item := map[string]any{
						"step_index": num,
						"step_id":    name,
						"status":     clibase.FirstNonEmpty(st.Status, "skipped"),
					}
					if st.StepName != "" {
						item["step_name"] = st.StepName
					}
					if st.SkipReason != "" {
						item["skip_reason"] = st.SkipReason
					}
					stepsPayload = append(stepsPayload, item)
					continue
				}
				item := map[string]any{
					"run_id":     st.Run.GetId(),
					"step_index": num,
					"step_id":    name,
					"status":     st.Run.GetStatus(),
					"web_url":    runWebURL(st.Run.GetId()),
					"logs":       serializeRunLogEntries(st.Logs),
				}
				if st.StepName != "" && st.StepName != name {
					item["step_name"] = st.StepName
				}
				stepsPayload = append(stepsPayload, item)
			}
			payload["steps"] = stepsPayload
		}
		if err := app.WriteJSONOutput(opts, payload); err != nil {
			return err
		}
		if follow && finalRun != nil && finalRun.GetStatus() != "succeeded" {
			return automationRunFailureError(finalRun)
		}
		return nil
	}
	if opts.Quiet {
		return nil
	}
	for _, l := range all {
		printRunLogChunk(app, l)
	}
	for i, st := range stepLogs {
		num := int(st.StepIndex)
		if num <= 0 && st.Run != nil {
			num = int(st.Run.GetStepIndex())
		}
		if num <= 0 {
			num = i + 1
		}
		name := st.StepID
		if name == "" && st.Run != nil {
			name = st.Run.GetStepId()
		}
		if name == "" {
			name = fmt.Sprintf("step_%d", num)
		}
		if st.Run == nil {
			if strings.EqualFold(st.Status, "skipped") {
				fmt.Fprintln(app.Stderr(), formatSkippedStepLine(orderedPipelineEntry{
					index:      int32(num),
					stepID:     name,
					stepName:   clibase.FirstNonEmpty(st.StepName, name),
					status:     st.Status,
					skipReason: st.SkipReason,
				}))
			}
			continue
		}
		fmt.Fprintf(app.Stderr(), "==> step %d: %s (%s)\n", num, clibase.FirstNonEmpty(st.StepName, name), st.Run.GetId())
		for _, l := range st.Logs {
			printRunLogChunk(app, l)
		}
		if st.Run.GetDetailsUrl() != "" {
			fmt.Fprintf(app.Stderr(), "details (%s): %s\n", clibase.FirstNonEmpty(st.StepName, name), st.Run.GetDetailsUrl())
		}
		if automationRunFinal(st.Run.GetStatus()) {
			msg := fmt.Sprintf("<== step %d: %s %s", num, clibase.FirstNonEmpty(st.StepName, name), st.Run.GetStatus())
			if st.Run.GetError() != "" {
				msg += " (" + oneLineSummary(st.Run.GetError()) + ")"
			}
			fmt.Fprintln(app.Stderr(), msg)
		}
	}
	return nil
}

func followAutomationRun(app clibase.App, ctx context.Context, runID string) (*corev1.AutomationRun, error) {
	return followAutomationRunWithTail(app, ctx, runID, 0, false)
}

func followAutomationRunWithTail(app clibase.App, ctx context.Context, runID string, tailLines int, quiet bool) (*corev1.AutomationRun, error) {
	res, err := followAutomationRunUnified(app, Deps{}, ctx, runID, followAutomationOptions{
		Tail:  tailLines,
		Quiet: quiet,
	})
	if res == nil {
		return nil, err
	}
	return res.FinalRun, err
}
