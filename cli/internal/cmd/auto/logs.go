package auto

import (
	"context"
	"fmt"
	"regexp"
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
			return "", "", clibase.UserError("invalid_args", "pass a run id or --changeset <id> [automation]", "Usage: gs automation logs <run-id> [--follow] | gs automation logs --changeset <id> [automation] [--follow]")
		}
		return flagChangeset, "", nil
	case 1:
		return flagChangeset, strings.TrimSpace(args[0]), nil
	case 2:
		if flagChangeset != "" {
			return "", "", clibase.UserError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: gs automation logs [changeset] <automation> [--follow]")
		}
		return strings.TrimSpace(args[0]), strings.TrimSpace(args[1]), nil
	default:
		return "", "", clibase.UserError("invalid_args", fmt.Sprintf("expected at most 2 arguments, got %d", len(args)), "Usage: gs automation logs [changeset] <run-id|automation> [--follow]")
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

func runLogsFiltered(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, changeset, target, eventKind string, follow bool, tail int, grepPattern string, grepContext int) error {
	if tail < 0 {
		return clibase.UserError("invalid_args", "--tail must be non-negative", "Pass --tail <n> with n >= 0.")
	}
	if grepContext < 0 {
		return clibase.UserError("invalid_args", "--context must be non-negative", "Pass --context <n> with n >= 0.")
	}
	var re *regexp.Regexp
	if strings.TrimSpace(grepPattern) != "" {
		var err error
		re, err = regexp.Compile(grepPattern)
		if err != nil {
			return clibase.UserError("invalid_args", fmt.Sprintf("invalid --grep regular expression %q: %v", grepPattern, err), "Pass a valid Go regular expression to --grep.")
		}
	}
	runID, collapsedFrom, err := resolveAutomationLogRun(app, ctx, changeset, target, eventKind, follow)
	if err != nil {
		if target != "" && !strings.HasPrefix(target, "arun_") {
			return runCheckLogs(app, deps, ctx, opts, changeset, target, follow, tail, grepPattern, grepContext)
		}
		return err
	}
	if strings.HasPrefix(runID, "run_") {
		return runCheckLogs(app, deps, ctx, opts, changeset, runID, follow, tail, grepPattern, grepContext)
	}
	if linked := linkedCheckRunForAutomation(app, ctx, runID); linked != "" {
		return runCheckLogs(app, deps, ctx, opts, changeset, linked, follow, tail, grepPattern, grepContext)
	}
	if re == nil && tail == 0 {
		return streamResolvedAutomationLogs(app, ctx, opts, changeset, runID, collapsedFrom, follow)
	}
	if collapsedFrom != "" && !opts.Quiet && !opts.JSONOutput() {
		fmt.Fprintf(app.Stderr(), "note: run %s was collapsed into %s (showing %s)\n", collapsedFrom, runID, runID)
	}
	var all []*corev1.AutomationRunLog
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var after int64
		for {
			resp, err := s.Automation().ListAutomationRunLogs(s.Ctx(), &corev1.ListAutomationRunLogsRequest{RunId: strings.TrimSpace(runID), AfterSeq: after})
			if err != nil {
				return WrapError(err)
			}
			if len(resp.Logs) == 0 {
				return nil
			}
			all = append(all, resp.Logs...)
			after = resp.Logs[len(resp.Logs)-1].Seq
		}
	}); err != nil {
		return err
	}
	var b strings.Builder
	for _, l := range all {
		b.WriteString(l.Chunk)
	}
	text := b.String()
	if re != nil {
		text = GrepLines(text, re, grepContext)
	}
	if tail > 0 {
		text = tailLines(text, tail)
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"run_id": runID, "log": text})
	}
	if !opts.Quiet {
		fmt.Fprint(app.Stdout(), text)
	}
	return nil
}

func streamResolvedAutomationLogs(app clibase.App, ctx context.Context, opts clibase.Options, changeset, runID, collapsedFrom string, follow bool) error {
	if collapsedFrom != "" && !opts.Quiet && !opts.JSONOutput() {
		if changeset != "" {
			fmt.Fprintf(app.Stderr(), "note: run %s for changeset %s was collapsed into %s (showing %s)\n", collapsedFrom, changeset, runID, runID)
		} else {
			fmt.Fprintf(app.Stderr(), "note: run %s was collapsed into %s (showing %s)\n", collapsedFrom, runID, runID)
		}
	}
	if follow && !opts.JSONOutput() {
		_, err := followAutomationRun(app, ctx, runID)
		return err
	}
	var all []*corev1.AutomationRunLog
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var after int64
		for {
			resp, err := s.Automation().ListAutomationRunLogs(s.Ctx(), &corev1.ListAutomationRunLogsRequest{RunId: strings.TrimSpace(runID), AfterSeq: after})
			if err != nil {
				return WrapError(err)
			}
			if len(resp.Logs) == 0 {
				return nil
			}
			all = append(all, resp.Logs...)
			after = resp.Logs[len(resp.Logs)-1].Seq
		}
	}); err != nil {
		return err
	}
	if opts.JSONOutput() {
		lines := make([]map[string]any, 0, len(all))
		for _, l := range all {
			lines = append(lines, map[string]any{"seq": l.Seq, "stream": l.Stream, "chunk": l.Chunk, "created_at": l.CreatedAt})
		}
		payload := map[string]any{"run_id": runID, "logs": lines}
		if collapsedFrom != "" {
			payload["collapsed_from"] = collapsedFrom
		}
		return app.WriteJSONOutput(opts, payload)
	}
	for _, l := range all {
		printRunLogChunk(app, l)
	}
	return nil
}

func followAutomationRun(app clibase.App, ctx context.Context, runID string) (*corev1.AutomationRun, error) {
	runID = strings.TrimSpace(runID)
	var after int64
	var finalRun *corev1.AutomationRun
	shownDetails := ""
	childAfter := map[string]int64{}
	childHeader := map[string]bool{}
	childDetails := map[string]string{}
	childDone := map[string]bool{}
	drainChildren := func(s clibase.Session) {
		resp, err := s.Automation().ListAutomationRuns(s.Ctx(), &corev1.ListAutomationRunsRequest{
			ParentRunId: runID,
			Limit:       200,
		})
		if err != nil {
			return
		}
		for i, child := range resp.Runs {
			num := int(child.StepIndex)
			if num <= 0 {
				num = i + 1
			}
			name := child.StepId
			if name == "" {
				name = fmt.Sprintf("step_%d", num)
			}
			if !childHeader[child.Id] {
				childHeader[child.Id] = true
				fmt.Fprintf(app.Stderr(), "==> step %d: %s (%s)\n", num, name, child.Id)
			}
			for {
				lresp, lerr := s.Automation().ListAutomationRunLogs(s.Ctx(), &corev1.ListAutomationRunLogsRequest{
					RunId:    child.Id,
					AfterSeq: childAfter[child.Id],
				})
				if lerr != nil || len(lresp.Logs) == 0 {
					break
				}
				for _, l := range lresp.Logs {
					printRunLogChunk(app, l)
					childAfter[child.Id] = l.Seq
				}
			}
			if child.DetailsUrl != "" && child.DetailsUrl != childDetails[child.Id] {
				childDetails[child.Id] = child.DetailsUrl
				fmt.Fprintf(app.Stderr(), "details (%s): %s\n", name, child.DetailsUrl)
			}
			if automationRunFinal(child.Status) && !childDone[child.Id] {
				childDone[child.Id] = true
				msg := fmt.Sprintf("<== step %d: %s %s", num, name, child.Status)
				if child.Error != "" {
					msg += " (" + oneLineSummary(child.Error) + ")"
				}
				fmt.Fprintln(app.Stderr(), msg)
			}
		}
	}
	err := app.WithSession(ctx, func(s clibase.Session) error {
		for {
			resp, err := s.Automation().ListAutomationRunLogs(s.Ctx(), &corev1.ListAutomationRunLogsRequest{RunId: runID, AfterSeq: after})
			if err != nil {
				return WrapError(err)
			}
			for _, l := range resp.Logs {
				printRunLogChunk(app, l)
				after = l.Seq
			}
			run, err := s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: runID})
			if err != nil {
				return WrapError(err)
			}
			finalRun = run
			if run.DetailsUrl != "" && run.DetailsUrl != shownDetails {
				shownDetails = run.DetailsUrl
				fmt.Fprintf(app.Stderr(), "details: %s\n", run.DetailsUrl)
			}
			if run.Action == "steps" {
				drainChildren(s)
			}
			if automationRunFinal(run.Status) {
				// Drain any final lines emitted right before status flipped.
				tail, terr := s.Automation().ListAutomationRunLogs(s.Ctx(), &corev1.ListAutomationRunLogsRequest{RunId: runID, AfterSeq: after})
				if terr == nil {
					for _, l := range tail.Logs {
						printRunLogChunk(app, l)
						after = l.Seq
					}
				}
				if run.Action == "steps" {
					drainChildren(s)
				}
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(1500 * time.Millisecond):
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if finalRun != nil && finalRun.Status != "succeeded" {
		msg := fmt.Sprintf("automation run %s ended with status %s", finalRun.Id, finalRun.Status)
		if finalRun.Error != "" {
			msg += ": " + finalRun.Error
		}
		return finalRun, clibase.UserError("automation_failed", msg, "")
	}
	return finalRun, nil
}
