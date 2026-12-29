package workflow

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

var runsWatchEmptyGrace = 10 * time.Second

// RunsFilterOptions configures `gs workflow runs`.
type RunsFilterOptions struct {
	Account      string
	WorkflowID   string
	Changeset    string
	PatchsetID   string
	EventKind    string
	Folder       string
	Phase        string
	Conclusion   string
	IncludeSteps bool
	Limit        int
	Watch        bool
	Timeout      time.Duration
}

func listFilteredWorkflowRuns(app clibase.App, s clibase.Session, opts RunsFilterOptions) ([]*corev1.WorkflowRun, error) {
	eventKind := strings.TrimSpace(opts.EventKind)
	phase := strings.ToLower(strings.TrimSpace(opts.Phase))
	conclusion := strings.ToLower(strings.TrimSpace(opts.Conclusion))
	rawFolder := strings.TrimSpace(opts.Folder)
	workflowID := strings.TrimSpace(opts.WorkflowID)
	changeset := strings.TrimSpace(opts.Changeset)

	var folder string
	if rawFolder != "" {
		var err error
		folder, err = workflowFolder(app, rawFolder)
		if err != nil {
			return nil, err
		}
	}

	reqLimit := int32(opts.Limit)
	if (eventKind != "" || phase != "" || conclusion != "" || folder != "") && reqLimit > 0 && reqLimit < 200 {
		reqLimit = 200
	}
	req := &corev1.ListRunsRequest{
		PatchsetId:   strings.TrimSpace(opts.PatchsetID),
		Folder:       folder,
		EventKind:    eventKind,
		Phase:        phase,
		Conclusion:   conclusion,
		IncludeSteps: opts.IncludeSteps,
		Limit:        reqLimit,
	}
	if changeset != "" {
		id, err := fullWorkflowChangesetID(s, changeset)
		if err != nil {
			return nil, err
		}
		req.ChangesetId = id
		if strings.Contains(workflowID, "/") {
			req.WorkflowId = workflowID
		}
	} else {
		acctInput := opts.Account
		if strings.TrimSpace(acctInput) == "" && folder != "" {
			acctInput = accountFromCanonicalPath(folder)
		}
		var err error
		if req.Account, err = resolveWorkflowAccount(app, s, acctInput); err != nil {
			return nil, err
		}
		req.WorkflowId = workflowID
		if req.WorkflowId != "" && !strings.Contains(req.WorkflowId, "/") {
			resolvedID, _ := resolveWorkflowIDAndDef(app, s, req.Account, req.WorkflowId, "", false)
			req.WorkflowId = resolvedID
		}
	}

	resp, err := s.Workflow().ListRuns(s.Ctx(), req)
	if err != nil {
		return nil, WrapError(err)
	}
	filtered := make([]*corev1.WorkflowRun, 0, len(resp.GetRuns()))
	for _, run := range resp.GetRuns() {
		if run == nil {
			continue
		}
		if changeset != "" && workflowID != "" && !workflowNameMatches(run.GetWorkflowId(), workflowID) {
			continue
		}
		if eventKind != "" && !strings.EqualFold(run.GetEventKind(), eventKind) {
			continue
		}
		if phase != "" && !strings.EqualFold(run.GetPhase(), phase) {
			continue
		}
		if conclusion != "" && !strings.EqualFold(run.GetConclusion(), conclusion) {
			continue
		}
		if folder != "" && run.GetFolder() != "" && !strings.EqualFold(run.GetFolder(), folder) {
			continue
		}
		filtered = append(filtered, run)
		if opts.Limit > 0 && len(filtered) >= opts.Limit {
			break
		}
	}
	return filtered, nil
}

func runRunsWithDeps(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, filter RunsFilterOptions) error {
	if filter.Limit < 1 || filter.Limit > 200 {
		return clibase.UserError("invalid_argument", fmt.Sprintf("invalid --limit %d (must be between 1 and 200)", filter.Limit), "Pass a value between 1 and 200.")
	}
	if !filter.Watch {
		var filtered []*corev1.WorkflowRun
		if err := app.WithSession(ctx, func(s clibase.Session) error {
			var err error
			filtered, err = listFilteredWorkflowRuns(app, s, filter)
			return err
		}); err != nil {
			return err
		}
		out := make([]WorkflowRunOutput, 0, len(filtered))
		for _, run := range filtered {
			out = append(out, workflowRunToOutput(run))
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{"runs": out})
		}
		if opts.Quiet {
			return nil
		}
		if len(out) == 0 {
			fmt.Fprintln(app.Stdout(), "no workflow runs")
			return nil
		}
		for _, run := range out {
			fmt.Fprintln(app.Stdout(), formatWorkflowRunLine(run))
		}
		return nil
	}

	watchCtx := ctx
	var cancel context.CancelFunc
	if filter.Timeout > 0 {
		watchCtx, cancel = context.WithTimeout(ctx, filter.Timeout)
		defer cancel()
	}

	seenStatus := map[string]string{}
	startTime := time.Now()
	var finalRuns []*corev1.WorkflowRun
	err := app.WithSession(watchCtx, func(s clibase.Session) error {
		const maxWatchRunIDs = 64

		var watchCSID, watchAccount string
		if strings.TrimSpace(filter.Changeset) != "" {
			var err error
			if watchCSID, err = fullWorkflowChangesetID(s, filter.Changeset); err != nil {
				return err
			}
		} else {
			var resolvedFolder string
			if strings.TrimSpace(filter.Folder) != "" {
				var err error
				resolvedFolder, err = workflowFolder(app, filter.Folder)
				if err != nil {
					return err
				}
			}
			acctInput := filter.Account
			if strings.TrimSpace(acctInput) == "" && resolvedFolder != "" {
				acctInput = accountFromCanonicalPath(resolvedFolder)
			}
			var err error
			if watchAccount, err = resolveWorkflowAccount(app, s, acctInput); err != nil {
				return err
			}
		}

		refreshRuns := func() (allFinal bool, inFlightIDs []string, rerr error) {
			filtered, err := listFilteredWorkflowRuns(app, s, filter)
			if err != nil {
				return false, nil, err
			}
			finalRuns = filtered
			allFinal = len(filtered) > 0
			for _, run := range filtered {
				out := workflowRunToOutput(run)
				if prev, ok := seenStatus[out.ID]; !ok || prev != out.Status {
					seenStatus[out.ID] = out.Status
					if !opts.JSONOutput() && !opts.Quiet {
						fmt.Fprintln(app.Stdout(), formatWorkflowRunLine(out))
					}
				}
				if !isTerminalWorkflowRun(run) {
					allFinal = false
					if len(inFlightIDs) < maxWatchRunIDs {
						inFlightIDs = append(inFlightIDs, run.GetId())
					}
				}
			}
			return allFinal, inFlightIDs, nil
		}

		allFinal, inFlightIDs, err := refreshRuns()
		if err != nil {
			return err
		}
		if allFinal {
			return nil
		}

		var (
			evCh       <-chan *corev1.WatchEvent
			errCh      <-chan error
			pollTicker *time.Ticker
			pollC      <-chan time.Time
		)
		streamCtx, streamCancel := context.WithCancel(watchCtx)
		defer streamCancel()
		defer func() {
			if pollTicker != nil {
				pollTicker.Stop()
			}
		}()

		enablePollFallback := func() {
			streamCancel()
			evCh = nil
			errCh = nil
			if pollTicker == nil {
				interval := workflowFollowPollInterval
				if interval <= 0 {
					interval = 1500 * time.Millisecond
				}
				pollTicker = time.NewTicker(interval)
				pollC = pollTicker.C
			}
		}

		if s.Conn() != nil {
			req := &corev1.WatchEventsRequest{
				RunIds:          inFlightIDs,
				IncludeSnapshot: true,
			}
			if watchCSID != "" {
				req.ChangesetIds = []string{watchCSID}
			} else if watchAccount != "" {
				req.AccountWorkflows = []string{watchAccount}
			}
			evCh, errCh = openPushEventStream(app, deps, streamCtx, s.Conn(), s.Config(), false, req)
		} else {
			enablePollFallback()
		}

		if allFinal, _, err = refreshRuns(); err != nil {
			return err
		}
		if allFinal {
			return nil
		}

		var emptyTimer *time.Timer
		var emptyC <-chan time.Time
		syncEmptyGrace := func() {
			if len(finalRuns) > 0 {
				if emptyTimer != nil {
					emptyTimer.Stop()
					emptyTimer = nil
					emptyC = nil
				}
				return
			}
			if emptyTimer == nil {
				remaining := runsWatchEmptyGrace - time.Since(startTime)
				if remaining <= 0 {
					remaining = time.Millisecond
				}
				emptyTimer = time.NewTimer(remaining)
				emptyC = emptyTimer.C
			}
		}
		defer func() {
			if emptyTimer != nil {
				emptyTimer.Stop()
			}
		}()
		syncEmptyGrace()

		isRelevant := func(ev *corev1.WatchEvent) bool {
			if ev == nil {
				return false
			}
			switch ev.GetKind() {
			case "account.workflows.updated", "run.updated", "resync", "changeset.updated", "snapshot":
				return true
			default:
				return false
			}
		}

		for {
			select {
			case serr, ok := <-errCh:
				if !ok {
					errCh = nil
					continue
				}
				if serr != nil {
					if grpcstatus.Code(serr) == codes.Unimplemented {
						enablePollFallback()
						continue
					}
					return WrapError(serr)
				}
			case ev, ok := <-evCh:
				if !ok {
					evCh = nil
					if errCh != nil {
						if serr := <-errCh; serr != nil {
							if grpcstatus.Code(serr) == codes.Unimplemented {
								enablePollFallback()
								continue
							}
							return WrapError(serr)
						}
					}
					if watchCtx.Err() != nil {
						if filter.Timeout > 0 && errors.Is(watchCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
							return clibase.UserError("timeout", fmt.Sprintf("timed out after %s waiting for workflow runs to finish", filter.Timeout), "Pass a longer --timeout or inspect in-flight runs with gs workflow runs.")
						}
						return watchCtx.Err()
					}
					enablePollFallback()
					continue
				}
				shouldRefresh := isRelevant(ev)
			drainLoop:
				for {
					select {
					case extra, eok := <-evCh:
						if !eok {
							evCh = nil
							break drainLoop
						}
						if isRelevant(extra) {
							shouldRefresh = true
						}
					default:
						break drainLoop
					}
				}
				if !shouldRefresh {
					continue
				}
				allFinal, _, err := refreshRuns()
				if err != nil {
					return err
				}
				if allFinal {
					return nil
				}
				syncEmptyGrace()
			case <-emptyC:
				emptyTimer = nil
				emptyC = nil
				allFinal, _, err := refreshRuns()
				if err != nil {
					return err
				}
				if allFinal || len(finalRuns) == 0 {
					return nil
				}
			case <-pollC:
				allFinal, _, err := refreshRuns()
				if err != nil {
					return err
				}
				if allFinal {
					return nil
				}
				if len(finalRuns) == 0 && time.Since(startTime) >= runsWatchEmptyGrace {
					return nil
				}
			case <-watchCtx.Done():
				if filter.Timeout > 0 && errors.Is(watchCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
					return clibase.UserError("timeout", fmt.Sprintf("timed out after %s waiting for workflow runs to finish", filter.Timeout), "Pass a longer --timeout or inspect in-flight runs with gs workflow runs.")
				}
				return watchCtx.Err()
			}
		}
	})
	if err != nil {
		return err
	}

	out := make([]WorkflowRunOutput, 0, len(finalRuns))
	var failed []string
	for _, run := range finalRuns {
		item := workflowRunToOutput(run)
		out = append(out, item)
		if isFailedWorkflowRun(run) {
			failed = append(failed, fmt.Sprintf("%s (%s)", item.Workflow, item.Status))
		}
	}
	if opts.JSONOutput() {
		if err := app.WriteJSONOutput(opts, map[string]any{"runs": out}); err != nil {
			return err
		}
	} else if !opts.Quiet && len(out) == 0 {
		fmt.Fprintln(app.Stdout(), "no workflow runs")
	}
	if len(failed) > 0 {
		return clibase.UserError("workflow_failed", "workflow run(s) did not succeed: "+strings.Join(failed, ", "), "Inspect logs with gs workflow logs <run-id>.")
	}
	return nil
}

type triggerCommandOptions struct {
	Account        string
	WorkflowID     string
	Ref            string
	Changeset      string
	FromChangeset  string
	RawInputs      []string
	IdempotencyKey string
	ConfirmToken   string
	DryRun         bool
	Yes            bool
	Follow         bool
	Timeout        time.Duration
	JSONL          bool
}

func runTriggerWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, in triggerCommandOptions) error {
	inputs := map[string]string{}
	for _, raw := range in.RawInputs {
		key, val, ok := strings.Cut(raw, "=")
		if !ok || strings.TrimSpace(key) == "" {
			return clibase.UserError("invalid_argument", "--input "+raw+" is not key=value", "Pass inputs as -i key=value.")
		}
		inputs[strings.TrimSpace(key)] = val
	}

	var (
		triggerResp *corev1.TriggerWorkflowResponse
		finalRun    *corev1.WorkflowRun
		followRes   followWorkflowResult
	)
	runCtx := ctx
	var cancel context.CancelFunc
	if in.Follow && in.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, in.Timeout)
		defer cancel()
	}

	if err := app.WithSession(runCtx, func(s clibase.Session) error {
		acct, err := resolveWorkflowAccount(app, s, in.Account)
		if err != nil {
			return err
		}
		fromCS := strings.TrimSpace(in.FromChangeset)
		csHandle := clibase.FirstNonEmpty(fromCS, strings.TrimSpace(in.Changeset))
		csID := ""
		if csHandle != "" {
			csID, err = fullWorkflowChangesetID(s, csHandle)
			if err != nil {
				return err
			}
		}
		wfID, def := resolveWorkflowIDAndDef(app, s, acct, in.WorkflowID, in.Ref, fromCS != "")

		// Interactive confirmation when manual.confirm is declared and --yes / --confirm-token not set.
		if !in.DryRun && !in.Yes && strings.TrimSpace(in.ConfirmToken) == "" && def != nil && def.GetManual() != nil && strings.TrimSpace(def.GetManual().GetConfirm()) != "" {
			if opts.NonInteractive {
				return clibase.UserError("confirmation_required", def.GetManual().GetConfirm(), "Pass --yes or --confirm-token to confirm.")
			}
			fmt.Fprintf(app.Stderr(), "%s [y/N]: ", def.GetManual().GetConfirm())
			line, _ := bufio.NewReader(app.Stdin()).ReadString('\n')
			ans := strings.ToLower(strings.TrimSpace(line))
			if ans != "y" && ans != "yes" {
				return clibase.UserError("cancelled", "workflow run cancelled", "")
			}
		}

		req := &corev1.TriggerWorkflowRequest{
			Account:                 acct,
			WorkflowId:              wfID,
			Ref:                     strings.TrimSpace(in.Ref),
			ChangesetId:             csID,
			Inputs:                  inputs,
			DefinitionFromChangeset: fromCS != "",
			IdempotencyKey:          strings.TrimSpace(in.IdempotencyKey),
			ConfirmToken:            strings.TrimSpace(in.ConfirmToken),
			DryRun:                  in.DryRun,
		}
		resp, err := s.Workflow().TriggerWorkflow(s.Ctx(), req)
		if err != nil {
			return WrapError(err)
		}

		// Two-step server confirmation challenge: handle transparently when --yes
		// or interactive confirmation is approved, otherwise return challenge/token.
		if resp.GetConfirmationRequired() && !in.DryRun && resp.GetConfirmToken() != "" {
			confirmed := in.Yes
			if !confirmed && !opts.NonInteractive {
				msg := clibase.FirstNonEmpty(resp.GetConfirmMessage(), "Confirm triggering workflow "+wfID)
				fmt.Fprintf(app.Stderr(), "%s [y/N]: ", msg)
				line, _ := bufio.NewReader(app.Stdin()).ReadString('\n')
				ans := strings.ToLower(strings.TrimSpace(line))
				confirmed = ans == "y" || ans == "yes"
			}
			if confirmed {
				req.ConfirmToken = resp.GetConfirmToken()
				resp, err = s.Workflow().TriggerWorkflow(s.Ctx(), req)
				if err != nil {
					return WrapError(err)
				}
			}
		}
		triggerResp = resp
		finalRun = resp.GetRun()

		if in.Follow && finalRun != nil && !in.DryRun && !resp.GetConfirmationRequired() {
			if !opts.Quiet && !opts.JSONOutput() && !in.JSONL {
				fmt.Fprintf(app.Stderr(), "triggered %s (%s)\n", finalRun.GetWorkflowId(), finalRun.GetId())
			}
			fres, ferr := followWorkflowRun(app, deps, runCtx, s, finalRun, followWorkflowOptions{
				Quiet:       opts.Quiet,
				JSONL:       in.JSONL,
				CollectOnly: opts.JSONOutput(),
				Timeout:     in.Timeout,
			})
			if ferr != nil {
				return ferr
			}
			followRes = fres
			if fres.FinalRun != nil {
				finalRun = fres.FinalRun
			}
		}
		return nil
	}); err != nil {
		if in.Follow && in.Timeout > 0 && errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return clibase.UserError("timeout", fmt.Sprintf("timed out after %s waiting for workflow run", in.Timeout), "")
		}
		return err
	}

	if triggerResp == nil {
		return nil
	}
	if triggerResp.GetConfirmationRequired() || in.DryRun {
		if opts.JSONOutput() {
			payload := map[string]any{
				"confirmation_required": triggerResp.GetConfirmationRequired(),
				"confirm_token":         triggerResp.GetConfirmToken(),
				"confirm_message":       triggerResp.GetConfirmMessage(),
				"dry_run":               in.DryRun,
			}
			if finalRun != nil {
				payload["run"] = workflowRunToOutput(finalRun)
			}
			return app.WriteJSONOutput(opts, payload)
		}
		if !opts.Quiet {
			if msg := strings.TrimSpace(triggerResp.GetConfirmMessage()); msg != "" {
				fmt.Fprintln(app.Stdout(), msg)
			}
			if tok := strings.TrimSpace(triggerResp.GetConfirmToken()); tok != "" {
				fmt.Fprintf(app.Stdout(), "confirm_token: %s\n", tok)
			}
			if in.DryRun && !triggerResp.GetConfirmationRequired() {
				fmt.Fprintf(app.Stdout(), "dry-run ok: workflow %s ready to trigger\n", in.WorkflowID)
			}
		}
		if triggerResp.GetConfirmationRequired() && !in.DryRun {
			return clibase.UserError("confirmation_required", clibase.FirstNonEmpty(triggerResp.GetConfirmMessage(), "confirmation required to trigger workflow"), "Re-run with --confirm-token "+triggerResp.GetConfirmToken()+" or --yes.")
		}
		return nil
	}

	out := workflowRunToOutput(finalRun)
	if in.JSONL {
		if in.Follow && isFailedWorkflowRun(finalRun) {
			return workflowRunFailureError(finalRun)
		}
		return nil
	}
	if opts.JSONOutput() {
		payload := map[string]any{
			"run":          out,
			"deduplicated": triggerResp.GetDeduplicated(),
		}
		if in.Follow && len(followRes.Logs) > 0 {
			payload["log"] = joinWorkflowRunLogs(followRes.Logs)
		}
		if err := app.WriteJSONOutput(opts, payload); err != nil {
			return err
		}
		if in.Follow && isFailedWorkflowRun(finalRun) {
			return workflowRunFailureError(finalRun)
		}
		return nil
	}
	if !opts.Quiet && !in.Follow {
		suffix := ""
		if triggerResp.GetDeduplicated() {
			suffix = " (deduplicated)"
		}
		fmt.Fprintf(app.Stdout(), "triggered %s as %s (%s)%s\n", out.Workflow, out.ID, out.Status, suffix)
		if out.WebURL != "" {
			fmt.Fprintf(app.Stdout(), "view: %s\n", out.WebURL)
		}
	}
	if in.Follow && isFailedWorkflowRun(finalRun) {
		return workflowRunFailureError(finalRun)
	}
	return nil
}

func runCancelSingle(app clibase.App, ctx context.Context, opts clibase.Options, runID, reason, idempotencyKey, confirmToken string, dryRun bool) error {
	runID = strings.TrimSpace(runID)
	var resp *corev1.CancelRunResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		resp, err = s.Workflow().CancelRun(s.Ctx(), &corev1.CancelRunRequest{
			RunId:          runID,
			Reason:         strings.TrimSpace(reason),
			IdempotencyKey: strings.TrimSpace(idempotencyKey),
			ConfirmToken:   strings.TrimSpace(confirmToken),
			DryRun:         dryRun,
		})
		return WrapError(err)
	}); err != nil {
		return err
	}
	if resp.GetConfirmationRequired() {
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"confirmation_required": true,
				"confirm_token":         resp.GetConfirmToken(),
				"confirm_message":       resp.GetConfirmMessage(),
			})
		}
		return clibase.UserError("confirmation_required", clibase.FirstNonEmpty(resp.GetConfirmMessage(), "confirmation required to cancel run"), "Re-run with --confirm-token "+resp.GetConfirmToken())
	}
	out := workflowRunToOutput(resp.GetRun())
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	if dryRun {
		fmt.Fprintf(app.Stdout(), "dry-run ok: %s would be canceled\n", runID)
		return nil
	}
	fmt.Fprintf(app.Stdout(), "canceled %s (%s)\n", clibase.FirstNonEmpty(out.ID, runID), clibase.FirstNonEmpty(out.Status, "canceled"))
	return nil
}

func runCancelBulk(app clibase.App, ctx context.Context, opts clibase.Options, changeset, workflowFilter, reason string, queuedOnly bool) error {
	var canceled []WorkflowRunOutput
	var skipped []SkippedRerunOutput
	var resolvedCS string
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		resolvedCS, err = fullWorkflowChangesetID(s, changeset)
		if err != nil {
			return err
		}
		resp, err := s.Workflow().ListRuns(s.Ctx(), &corev1.ListRunsRequest{
			ChangesetId: resolvedCS,
			Limit:       200,
		})
		if err != nil {
			return WrapError(err)
		}
		for _, run := range resp.GetRuns() {
			if run == nil || isTerminalWorkflowRun(run) {
				continue
			}
			phase := strings.ToLower(strings.TrimSpace(run.GetPhase()))
			if queuedOnly && phase != "queued" {
				continue
			}
			if workflowFilter != "" && !workflowNameMatches(run.GetWorkflowId(), workflowFilter) {
				continue
			}
			cres, cerr := s.Workflow().CancelRun(s.Ctx(), &corev1.CancelRunRequest{
				RunId:  run.GetId(),
				Reason: strings.TrimSpace(reason),
			})
			if cerr != nil {
				skipped = append(skipped, SkippedRerunOutput{
					Name:  run.GetWorkflowId(),
					RunID: run.GetId(),
					Error: grpcBlockReason(cerr),
				})
				continue
			}
			if cres.GetConfirmationRequired() {
				skipped = append(skipped, SkippedRerunOutput{
					Name:  run.GetWorkflowId(),
					RunID: run.GetId(),
					Error: clibase.FirstNonEmpty(cres.GetConfirmMessage(), "confirmation required"),
				})
				continue
			}
			canceled = append(canceled, workflowRunToOutput(cres.GetRun()))
		}
		return nil
	}); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{
			"changeset_id": resolvedCS,
			"canceled":     canceled,
			"skipped":      skipped,
		})
	}
	if opts.Quiet {
		return nil
	}
	if len(canceled) == 0 && len(skipped) == 0 {
		fmt.Fprintf(app.Stdout(), "no open workflow runs matched for %s\n", changeset)
		return nil
	}
	for _, r := range canceled {
		fmt.Fprintf(app.Stdout(), "canceled %s (%s)\n", r.ID, r.Workflow)
	}
	for _, sk := range skipped {
		fmt.Fprintf(app.Stderr(), "could not cancel %s (%s): %s\n", sk.Name, sk.RunID, sk.Error)
	}
	return nil
}

func workflowRunFailureError(run *corev1.WorkflowRun) error {
	if run == nil {
		return clibase.UserError("workflow_failed", "workflow run did not succeed", "")
	}
	st := workflowRunDisplayStatus(run)
	msg := fmt.Sprintf("workflow run %s (%s) ended with status %s", run.GetId(), clibase.FirstNonEmpty(run.GetWorkflowId(), run.GetId()), st)
	if e := strings.TrimSpace(clibase.FirstNonEmpty(run.GetError(), run.GetReason())); e != "" {
		msg += ": " + oneLineSummary(e)
	}
	hint := fmt.Sprintf("Inspect logs with gs workflow logs %s --failures", run.GetId())
	if webURL := runWebURL(run.GetId()); webURL != "" {
		hint += " | view: " + webURL
	}
	return clibase.UserError("workflow_failed", msg, hint)
}
