package workflow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type logsCommandOptions struct {
	Changeset string
	Target    string
	EventKind string
	Follow    bool
	Timeout   time.Duration
	JSONL     bool
	Filter    LogFilterOptions
}

func resolveWorkflowLogsArgs(flagChangeset string, args []string) (changeset, target string, err error) {
	flagChangeset = strings.TrimSpace(flagChangeset)
	switch len(args) {
	case 0:
		if flagChangeset != "" {
			return flagChangeset, "", nil
		}
		return "", "", clibase.UserError("invalid_args", "specify a <run-id> or --changeset <id> [workflow]", "Usage: gs workflow logs <run-id> | gs workflow logs --changeset <id> [workflow]")
	case 1:
		return flagChangeset, strings.TrimSpace(args[0]), nil
	case 2:
		if flagChangeset != "" {
			return "", "", clibase.UserError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: gs workflow logs [changeset] <run-id|workflow>")
		}
		return strings.TrimSpace(args[0]), strings.TrimSpace(args[1]), nil
	default:
		return "", "", clibase.UserError("invalid_args", fmt.Sprintf("expected 0 to 2 argument(s), got %d", len(args)), "Usage: gs workflow logs [changeset] <run-id|workflow>")
	}
}

func runLogsWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, in logsCommandOptions) error {
	re, err := in.Filter.Validate()
	if err != nil {
		return err
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if in.Follow && in.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, in.Timeout)
		defer cancel()
	}

	err = app.WithSession(runCtx, func(s clibase.Session) error {
		run, evidenceID, checkKey, err := resolveLogTarget(app, deps, s, in.Changeset, in.Target, in.EventKind)
		if err != nil {
			return err
		}

		// Non-workflow evidence fallback (e.g., local gs ci user_attestation or external check log).
		if run == nil && evidenceID != "" {
			rawLog, err := fetchCheckEvidenceLog(s.Ctx(), s.Check(), evidenceID)
			if err != nil {
				return err
			}
			text := FilterLogText(rawLog, in.Filter, re)
			if in.JSONL {
				emitFollowJSONL(app, FollowJSONLEvent{
					Type:     "log",
					Workflow: checkKey,
					Stream:   "stdout",
					Chunk:    text,
				})
				emitFollowJSONL(app, FollowJSONLEvent{
					Type:     "summary",
					Workflow: checkKey,
					Status:   "completed",
				})
				return nil
			}
			if opts.JSONOutput() {
				payload := map[string]any{
					"evidence_id": evidenceID,
					"check_key":   checkKey,
					"log":         text,
				}
				if in.Filter.Failures {
					payload["failures_only"] = true
				}
				return app.WriteJSONOutput(opts, payload)
			}
			if !opts.Quiet {
				if in.Filter.Failures && text == "" && strings.TrimSpace(rawLog) != "" {
					fmt.Fprintln(app.Stderr(), "note: no failure lines matched; omit --failures or pass --tail <n> to inspect the log")
				}
				_, err := io.WriteString(app.Stdout(), text)
				return err
			}
			return nil
		}

		if in.Follow {
			res, ferr := followWorkflowRun(app, deps, runCtx, s, run, followWorkflowOptions{
				Tail:        in.Filter.Tail,
				Quiet:       opts.Quiet,
				JSONL:       in.JSONL,
				CollectOnly: opts.JSONOutput() || in.Filter.Active(),
				Timeout:     in.Timeout,
			})
			if ferr != nil {
				return ferr
			}
			if res.FinalRun != nil {
				run = res.FinalRun
			}
			if in.JSONL {
				if isFailedWorkflowRun(run) {
					return workflowRunFailureError(run)
				}
				return nil
			}
			if opts.JSONOutput() || in.Filter.Active() {
				raw := joinWorkflowRunLogs(res.Logs)
				text := FilterLogText(raw, in.Filter, re)
				if opts.JSONOutput() {
					payload := map[string]any{
						"run_id":   run.GetId(),
						"workflow": run.GetWorkflowId(),
						"phase":    run.GetPhase(),
						"status":   workflowRunDisplayStatus(run),
						"web_url":  runWebURL(run.GetId()),
						"log":      text,
					}
					if in.Filter.Failures {
						payload["failures_only"] = true
					}
					if err := app.WriteJSONOutput(opts, payload); err != nil {
						return err
					}
				} else if !opts.Quiet {
					if in.Filter.Failures && text == "" && strings.TrimSpace(raw) != "" {
						fmt.Fprintln(app.Stderr(), "note: no failure lines matched; omit --failures or pass --tail <n> to inspect the log")
					}
					if _, err := io.WriteString(app.Stdout(), text); err != nil {
						return err
					}
				}
			}
			if isFailedWorkflowRun(run) {
				return workflowRunFailureError(run)
			}
			return nil
		}

		// Non-follow: fetch all durable logs for the run (plus child steps if pipeline).
		logs, err := fetchAllDurableRunLogs(s.Ctx(), s.Workflow(), run.GetId())
		if err != nil {
			return WrapError(err)
		}
		var stepLogs []stepLogBlock
		if run.GetAction() == "steps" || len(run.GetPipelineSteps()) > 0 {
			for _, child := range listOrderedPipelineChildren(s, run.GetId()) {
				clogs, cerr := fetchAllDurableRunLogs(s.Ctx(), s.Workflow(), child.GetId())
				if cerr == nil && len(clogs) > 0 {
					stepLogs = append(stepLogs, stepLogBlock{Run: child, Logs: clogs})
				}
			}
		}

		if in.JSONL {
			for _, l := range logs {
				emitFollowJSONL(app, FollowJSONLEvent{
					Type:      "log",
					Timestamp: l.GetCreatedAt(),
					RunID:     run.GetId(),
					Workflow:  run.GetWorkflowId(),
					Seq:       l.GetSeq(),
					Stream:    clibase.FirstNonEmpty(l.GetStream(), "stdout"),
					Chunk:     l.GetChunk(),
					Epoch:     l.GetExecutionEpoch(),
				})
			}
			for _, sb := range stepLogs {
				for _, l := range sb.Logs {
					emitFollowJSONL(app, FollowJSONLEvent{
						Type:        "log",
						Timestamp:   l.GetCreatedAt(),
						RunID:       sb.Run.GetId(),
						ParentRunID: run.GetId(),
						Workflow:    run.GetWorkflowId(),
						StepID:      sb.Run.GetStepKey(),
						StepIndex:   sb.Run.GetStepIndex(),
						Seq:         l.GetSeq(),
						Stream:      clibase.FirstNonEmpty(l.GetStream(), "stdout"),
						Chunk:       l.GetChunk(),
						Epoch:       l.GetExecutionEpoch(),
					})
				}
			}
			emitFollowJSONL(app, FollowJSONLEvent{
				Type:       "summary",
				RunID:      run.GetId(),
				Workflow:   run.GetWorkflowId(),
				Status:     workflowRunDisplayStatus(run),
				WebURL:     runWebURL(run.GetId()),
				Error:      clibase.FirstNonEmpty(run.GetError(), run.GetReason()),
				DurationMs: workflowRunDurationMs(run),
			})
			return nil
		}

		raw := renderRunAndStepLogs(logs, stepLogs)
		text := FilterLogText(raw, in.Filter, re)
		if opts.JSONOutput() {
			payload := map[string]any{
				"run_id":   run.GetId(),
				"workflow": run.GetWorkflowId(),
				"phase":    run.GetPhase(),
				"status":   workflowRunDisplayStatus(run),
				"web_url":  runWebURL(run.GetId()),
				"log":      text,
			}
			if in.Filter.Failures {
				payload["failures_only"] = true
			}
			return app.WriteJSONOutput(opts, payload)
		}
		if opts.Quiet {
			return nil
		}
		if in.Filter.Failures && text == "" && strings.TrimSpace(raw) != "" {
			fmt.Fprintln(app.Stderr(), "note: no failure lines matched; omit --failures or pass --tail <n> to inspect the log")
		}
		if text == "" && strings.TrimSpace(raw) == "" && strings.TrimSpace(run.GetError()) != "" {
			fmt.Fprintf(app.Stdout(), "error: %s\n", run.GetError())
			return nil
		}
		_, err = io.WriteString(app.Stdout(), text)
		return err
	})
	if err != nil && in.Follow && in.Timeout > 0 && errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return clibase.UserError("timeout", fmt.Sprintf("timed out after %s waiting for workflow run %s", in.Timeout, strings.TrimSpace(in.Target)), "")
	}
	return err
}

type stepLogBlock struct {
	Run  *corev1.WorkflowRun
	Logs []*corev1.WorkflowRunLog
}

func renderRunAndStepLogs(rootLogs []*corev1.WorkflowRunLog, steps []stepLogBlock) string {
	var b strings.Builder
	b.WriteString(joinWorkflowRunLogs(rootLogs))
	for _, sb := range steps {
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
		label := clibase.FirstNonEmpty(sb.Run.GetStepKey(), sb.Run.GetId())
		fmt.Fprintf(&b, "=== step %s (%s) ===\n", label, workflowRunDisplayStatus(sb.Run))
		b.WriteString(joinWorkflowRunLogs(sb.Logs))
	}
	return b.String()
}

func joinWorkflowRunLogs(logs []*corev1.WorkflowRunLog) string {
	var b strings.Builder
	for _, l := range logs {
		if l != nil {
			b.WriteString(l.GetChunk())
		}
	}
	return b.String()
}

func fetchAllDurableRunLogs(ctx context.Context, client corev1.WorkflowServiceClient, runID string) ([]*corev1.WorkflowRunLog, error) {
	if client == nil || strings.TrimSpace(runID) == "" {
		return nil, nil
	}
	var all []*corev1.WorkflowRunLog
	var afterSeq int64
	for page := 0; page < 200; page++ {
		resp, err := client.ListRunLogs(ctx, &corev1.ListRunLogsRequest{
			RunId:    runID,
			AfterSeq: afterSeq,
			Limit:    500,
		})
		if err != nil {
			return all, err
		}
		logs := resp.GetLogs()
		if len(logs) == 0 {
			break
		}
		all = append(all, logs...)
		next := resp.GetNextAfterSeq()
		if next <= afterSeq {
			last := logs[len(logs)-1].GetSeq()
			if last <= afterSeq {
				break
			}
			next = last
		}
		afterSeq = next
		if !resp.GetHasMore() {
			break
		}
	}
	return all, nil
}

func fetchCheckEvidenceLog(ctx context.Context, client corev1.CheckServiceClient, evidenceID string) (string, error) {
	if client == nil || strings.TrimSpace(evidenceID) == "" {
		return "", nil
	}
	resp, err := client.GetCheckEvidenceLog(ctx, &corev1.GetCheckEvidenceLogRequest{
		EvidenceId: evidenceID,
		LimitBytes: 1 << 20,
	})
	if err != nil {
		return "", err
	}
	return resp.GetContent(), nil
}

func resolveLogTarget(app clibase.App, deps Deps, s clibase.Session, changeset, target, eventKind string) (*corev1.WorkflowRun, string, string, error) {
	target = strings.TrimSpace(target)
	changeset = strings.TrimSpace(changeset)
	eventKind = strings.TrimSpace(eventKind)

	if isRunTargetID(target) {
		run, err := s.Workflow().GetRun(s.Ctx(), &corev1.GetRunRequest{RunId: target})
		if err != nil {
			return nil, "", "", WrapError(err)
		}
		return run, "", "", nil
	}

	// Resolve against a changeset (either explicit or workspace current).
	csID, err := deps.resolveChangesetID(app, s, changeset)
	if err != nil {
		return nil, "", "", err
	}
	cs, err := s.GetChangeset(csID)
	if err != nil {
		return nil, "", "", WrapError(err)
	}
	patchsetID := cs.GetCurrentPatchsetId()

	// 1. Check verdicts first when target names a check key (handles both workflow-backed checks and evidence-only attestations).
	if target != "" && eventKind == "" {
		if checkResp, cerr := s.Check().ListChecks(s.Ctx(), &corev1.ListChecksRequest{
			ChangesetId: cs.GetId(),
			PatchsetId:  patchsetID,
		}); cerr == nil && checkResp != nil {
			matches := matchNameExactOrPathSuffix(checkResp.GetChecks(), target, func(v *corev1.CheckVerdict) string {
				return v.GetCheckKey()
			})
			if len(matches) == 1 {
				v := matches[0]
				if ev := v.GetActiveEvidence(); ev != nil {
					if runID := strings.TrimSpace(ev.GetRunId()); runID != "" {
						if run, gerr := s.Workflow().GetRun(s.Ctx(), &corev1.GetRunRequest{RunId: runID}); gerr == nil && run != nil {
							return run, "", v.GetCheckKey(), nil
						}
					}
					if ev.GetHasLog() && strings.TrimSpace(ev.GetId()) != "" {
						return nil, ev.GetId(), v.GetCheckKey(), nil
					}
				}
				if prodWF := strings.TrimSpace(v.GetProducerWorkflowId()); prodWF != "" {
					target = prodWF
				}
			}
		}
	}

	// 2. Match workflow runs on this changeset.
	req := &corev1.ListRunsRequest{
		ChangesetId: cs.GetId(),
		EventKind:   eventKind,
		Limit:       100,
	}
	if eventKind == "" && patchsetID != "" {
		req.PatchsetId = patchsetID
	}
	runsResp, err := s.Workflow().ListRuns(s.Ctx(), req)
	if err != nil {
		return nil, "", "", WrapError(err)
	}
	runs := runsResp.GetRuns()
	if target == "" {
		switch len(runs) {
		case 0:
			return nil, "", "", clibase.UserError("run_not_found", fmt.Sprintf("no workflow runs found for changeset %s", clibase.FirstNonEmpty(displayChangesetID(cs), cs.GetId())), "Run gs workflow runs --changeset "+clibase.FirstNonEmpty(displayChangesetID(cs), cs.GetId())+".")
		case 1:
			return runs[0], "", "", nil
		default:
			// Prefer the newest failed run if unambiguous, else ask user to choose.
			var failed []*corev1.WorkflowRun
			for _, r := range runs {
				if isFailedWorkflowRun(r) {
					failed = append(failed, r)
				}
			}
			if len(failed) == 1 {
				return failed[0], "", "", nil
			}
			names := make([]string, 0, len(runs))
			for _, r := range runs {
				names = append(names, fmt.Sprintf("%s (%s)", r.GetWorkflowId(), r.GetId()))
			}
			return nil, "", "", clibase.UserError("ambiguous_workflow", "multiple workflow runs exist for this changeset: "+strings.Join(names, ", "), "Pass a specific run ID or workflow name.")
		}
	}

	latest := latestPatchsetWorkflowRuns(runs, req.PatchsetId)
	candidates := make([]*corev1.WorkflowRun, 0, len(latest))
	for _, r := range latest {
		candidates = append(candidates, r)
	}
	matches := matchNameExactOrPathSuffix(candidates, target, func(r *corev1.WorkflowRun) string {
		return r.GetWorkflowId()
	})
	switch len(matches) {
	case 1:
		return matches[0], "", "", nil
	case 0:
		names := make([]string, 0, len(candidates))
		for _, r := range candidates {
			names = append(names, r.GetWorkflowId())
		}
		sort.Strings(names)
		return nil, "", "", clibase.UserError(
			"run_not_found",
			fmt.Sprintf("no workflow run matching %q on changeset %s", target, clibase.FirstNonEmpty(displayChangesetID(cs), cs.GetId())),
			"Runs there: "+clibase.FirstNonEmpty(strings.Join(names, ", "), "none")+". Run gs workflow runs --changeset "+clibase.FirstNonEmpty(displayChangesetID(cs), cs.GetId())+".",
		)
	default:
		names := make([]string, 0, len(matches))
		for _, m := range matches {
			names = append(names, m.GetWorkflowId())
		}
		sort.Strings(names)
		return nil, "", "", clibase.UserError("ambiguous_workflow", "more than one workflow matches "+target+": "+strings.Join(names, ", "), "Use the full workflow ID or run ID from gs workflow runs.")
	}
}

var failingCheckPattern = regexp.MustCompile(`required check "([^"]+)" (?:is failing|status is (?:failed|failure|errored|infra_error|canceled|timed_out))`)

// ReportFailingChecks prints the end of each failing required check's log
// after a blocked submit, so the reason is on screen without another command.
func ReportFailingChecks(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, opts clibase.Options, res *corev1.SubmitStackResponse) {
	if res == nil || opts.Quiet {
		return
	}
	for _, result := range res.GetResults() {
		ReportSingleFailingCheck(app, deps, ctx, conn, cfg, opts, result.GetChangesetId(), result.GetBlockedReason())
	}
}

// ReportSingleFailingCheck prints the end of a single failing required check's log
// extracted from a submit blockedReason.
func ReportSingleFailingCheck(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, opts clibase.Options, changesetID, blockedReason string) {
	if opts.Quiet || conn == nil || strings.TrimSpace(changesetID) == "" || strings.TrimSpace(blockedReason) == "" {
		return
	}
	match := failingCheckPattern.FindStringSubmatch(blockedReason)
	if match == nil {
		return
	}
	callCtx := deps.authContext(ctx, cfg)
	resp, err := corev1.NewCheckServiceClient(conn).ListChecks(callCtx, &corev1.ListChecksRequest{
		ChangesetId: strings.TrimSpace(changesetID),
	})
	if err != nil || resp == nil {
		return
	}
	matches := matchNameExactOrPathSuffix(resp.GetChecks(), match[1], func(v *corev1.CheckVerdict) string {
		return v.GetCheckKey()
	})
	if len(matches) == 1 {
		PrintCheckVerdictLogTail(app, deps, ctx, conn, cfg, matches[0])
	}
}

// PrintCheckVerdictLogTail prints failure excerpts and/or trailing log lines of
// a failing v2 CheckVerdict to stderr (reading WorkflowService.ListRunLogs when
// backed by a WorkflowRun, or CheckService.GetCheckEvidenceLog otherwise).
func PrintCheckVerdictLogTail(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, verdict *corev1.CheckVerdict) {
	if verdict == nil || conn == nil {
		return
	}
	callCtx := deps.authContext(ctx, cfg)
	ev := verdict.GetActiveEvidence()
	runID := strings.TrimSpace(ev.GetRunId())
	checkKey := verdict.GetCheckKey()

	var text string
	if runID != "" {
		if logs, err := fetchAllDurableRunLogs(callCtx, corev1.NewWorkflowServiceClient(conn), runID); err == nil {
			text = joinWorkflowRunLogs(logs)
		}
	} else if ev != nil && ev.GetHasLog() && strings.TrimSpace(ev.GetId()) != "" {
		if content, err := fetchCheckEvidenceLog(callCtx, corev1.NewCheckServiceClient(conn), ev.GetId()); err == nil {
			text = content
		}
	}

	if strings.TrimSpace(text) == "" {
		detail := ""
		if summary := strings.TrimSpace(ev.GetSummary()); summary != "" {
			detail = " (" + summary + ")"
		}
		if runID != "" {
			fmt.Fprintf(app.Stderr(), "failing check %s (%s)%s; inspect: gs workflow logs %s | rerun: gs workflow rerun %s\n", checkKey, runID, detail, runID, runID)
		} else {
			fmt.Fprintf(app.Stderr(), "failing check %s%s\n", checkKey, detail)
		}
		return
	}
	suffix := ""
	if runID != "" {
		suffix = fmt.Sprintf("; full log: gs workflow logs %s | rerun: gs workflow rerun %s", runID, runID)
	}
	if excerpts := ExtractFailureExcerpts(text, 30, 30); excerpts != "" {
		fmt.Fprintf(app.Stderr(), "--- failure excerpts from %s%s ---\n", checkKey, suffix)
		fmt.Fprint(app.Stderr(), excerpts)
		fmt.Fprintf(app.Stderr(), "--- last lines of %s ---\n", checkKey)
		fmt.Fprint(app.Stderr(), tailLines(text, 10))
		return
	}
	fmt.Fprintf(app.Stderr(), "--- last lines of %s%s ---\n", checkKey, suffix)
	fmt.Fprint(app.Stderr(), tailLines(text, 30))
}
