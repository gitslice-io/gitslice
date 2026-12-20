package auto

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

var runsWatchEmptyGrace = 10 * time.Second

func formatAutomationRunLine(run AutomationRunOutput) string {
	line := fmt.Sprintf("%s\t%s\t%s\t%s\t%s", run.ID, run.Status, run.Automation, run.Event, run.CreatedAt)
	if run.Duration != "" {
		line += "\t" + run.Duration
	}
	if run.TriggeredBy != "" {
		line += "\tby " + run.TriggeredBy
	}
	if run.Error != "" {
		line += "\t" + oneLineSummary(run.Error)
	} else if run.QueueReason != "" && strings.EqualFold(run.Status, "queued") {
		line += "\t" + oneLineSummary(run.QueueReason)
	}
	return line
}

func listFilteredAutomationRuns(
	app clibase.App,
	s clibase.Session,
	account, automation, changeset, eventKind string,
	limit int,
) ([]*corev1.AutomationRun, error) {
	reqLimit := int32(limit)
	if eventKind != "" && reqLimit > 0 && reqLimit < 200 {
		reqLimit = 200
	}
	req := &corev1.ListAutomationRunsRequest{Limit: reqLimit}
	if changeset != "" {
		id, err := fullAutomationChangesetID(s, changeset)
		if err != nil {
			return nil, err
		}
		req.ChangesetId = id
		// Only pass exact automation_id to the server if it already looks like a
		// full path; otherwise filter client-side so short names like "deploy-web" match.
		if strings.Contains(automation, "/") {
			req.AutomationId = automation
		}
	} else {
		var err error
		if req.Account, err = resolveAutomationAccount(app, s, account); err != nil {
			return nil, err
		}
		req.AutomationId = automation
		if req.AutomationId != "" && !strings.Contains(req.AutomationId, "/") {
			resolvedID, _ := resolveAutomationIDAndDef(app, s, req.Account, req.AutomationId, "", false)
			req.AutomationId = resolvedID
		}
	}
	resp, err := s.Automation().ListAutomationRuns(s.Ctx(), req)
	if err != nil {
		return nil, WrapError(err)
	}
	filtered := make([]*corev1.AutomationRun, 0, len(resp.Runs))
	for _, run := range resp.Runs {
		if changeset != "" && automation != "" && !automationNameMatches(run.GetAutomationId(), automation) {
			continue
		}
		if eventKind != "" && !strings.EqualFold(run.GetEventKind(), eventKind) {
			continue
		}
		filtered = append(filtered, run)
		if limit > 0 && len(filtered) >= limit {
			break
		}
	}
	return filtered, nil
}

func runRuns(app clibase.App, ctx context.Context, opts clibase.Options, account, automation, changeset, eventKind string, limit int, watch bool, timeout time.Duration) error {
	automation = strings.TrimSpace(automation)
	eventKind = strings.TrimSpace(eventKind)
	if !watch {
		var filtered []*corev1.AutomationRun
		if err := app.WithSession(ctx, func(s clibase.Session) error {
			var err error
			filtered, err = listFilteredAutomationRuns(app, s, account, automation, changeset, eventKind, limit)
			return err
		}); err != nil {
			return err
		}
		out := make([]AutomationRunOutput, 0, len(filtered))
		for _, run := range filtered {
			out = append(out, automationRunToOutput(run))
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{"runs": out})
		}
		if opts.Quiet {
			return nil
		}
		if len(out) == 0 {
			fmt.Fprintln(app.Stdout(), "no automation runs")
			return nil
		}
		for _, run := range out {
			fmt.Fprintln(app.Stdout(), formatAutomationRunLine(run))
		}
		return nil
	}

	watchCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		watchCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	seenStatus := map[string]string{}
	startTime := time.Now()
	var finalRuns []*corev1.AutomationRun
	err := app.WithSession(watchCtx, func(s clibase.Session) error {
		for {
			filtered, err := listFilteredAutomationRuns(app, s, account, automation, changeset, eventKind, limit)
			if err != nil {
				return err
			}
			finalRuns = filtered
			allFinal := len(filtered) > 0
			for _, run := range filtered {
				out := automationRunToOutput(run)
				if prev, ok := seenStatus[out.ID]; !ok || prev != out.Status {
					seenStatus[out.ID] = out.Status
					if !opts.JSONOutput() && !opts.Quiet {
						fmt.Fprintln(app.Stdout(), formatAutomationRunLine(out))
					}
				}
				if !automationRunFinal(run.GetStatus()) {
					allFinal = false
				}
			}
			if allFinal {
				return nil
			}
			if len(filtered) == 0 && time.Since(startTime) >= runsWatchEmptyGrace {
				return nil
			}
			select {
			case <-watchCtx.Done():
				if watchCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
					return clibase.UserError("timeout", fmt.Sprintf("timed out after %s waiting for automation runs to finish", timeout), "Pass a longer --timeout or inspect in-flight runs with gs auto runs.")
				}
				return watchCtx.Err()
			case <-time.After(autoFollowPollInterval):
			}
		}
	})
	if err != nil {
		return err
	}

	out := make([]AutomationRunOutput, 0, len(finalRuns))
	var failed []string
	for _, run := range finalRuns {
		item := automationRunToOutput(run)
		out = append(out, item)
		if !strings.EqualFold(item.Status, "succeeded") {
			failed = append(failed, fmt.Sprintf("%s (%s)", item.Automation, item.Status))
		}
	}
	if opts.JSONOutput() {
		if err := app.WriteJSONOutput(opts, map[string]any{"runs": out}); err != nil {
			return err
		}
	} else if !opts.Quiet && len(out) == 0 {
		fmt.Fprintln(app.Stdout(), "no automation runs")
	}
	if len(failed) > 0 {
		return clibase.UserError("automation_failed", "automation run(s) did not succeed: "+strings.Join(failed, ", "), "Inspect logs with gs auto logs <run-id>.")
	}
	return nil
}

func runShow(app clibase.App, ctx context.Context, opts clibase.Options, runID string) error {
	var run *corev1.AutomationRun
	var stepRuns []*corev1.AutomationRun
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		run, err = s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: strings.TrimSpace(runID)})
		if err != nil {
			return WrapError(err)
		}
		if run.Action == "steps" {
			resp, serr := s.Automation().ListAutomationRuns(s.Ctx(), &corev1.ListAutomationRunsRequest{
				ParentRunId: run.Id,
				Limit:       200,
			})
			if serr == nil {
				stepRuns = resp.Runs
			}
		}
		return nil
	}); err != nil {
		return err
	}
	out := automationRunToOutput(run)
	for _, sr := range stepRuns {
		out.Steps = append(out.Steps, automationRunToOutput(sr))
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	printAutomationRunDetails(app, out)
	return nil
}

func runRun(app clibase.App, ctx context.Context, opts clibase.Options, account, triggerID, ref, changeset, fromChangeset string, rawInputs []string, yes, follow bool) error {
	inputs := map[string]string{}
	for _, raw := range rawInputs {
		key, value, ok := strings.Cut(raw, "=")
		if !ok || strings.TrimSpace(key) == "" {
			return clibase.UserError("invalid_argument", "--input "+raw+" is not key=value", "")
		}
		inputs[strings.TrimSpace(key)] = value
	}
	triggerID = strings.TrimSpace(triggerID)
	var run *corev1.AutomationRun
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		if account, err = resolveAutomationAccount(app, s, account); err != nil {
			return err
		}
		resolvedID, def := resolveAutomationIDAndDef(app, s, account, triggerID, ref, fromChangeset != "")
		triggerID = resolvedID
		if fromChangeset == "" {
			// The landed definition's prompts; a changeset's definition is
			// checked by the server alone.
			if def != nil {
				if err := promptMissingInputsAndConfirm(app, opts, def, inputs, yes); err != nil {
					return err
				}
			}
		} else {
			changeset = fromChangeset
		}
		req := &corev1.RunAutomationRequest{Account: account, AutomationId: triggerID, Ref: ref, Inputs: inputs, DefinitionFromChangeset: fromChangeset != ""}
		if changeset != "" {
			if req.ChangesetId, err = fullAutomationChangesetID(s, changeset); err != nil {
				return err
			}
		}
		run, err = s.Automation().RunAutomation(s.Ctx(), req)
		return WrapError(err)
	}); err != nil {
		return err
	}
	if follow && !opts.JSONOutput() {
		if !opts.Quiet {
			fmt.Fprintf(app.Stderr(), "started run %s of %s\n", run.Id, run.AutomationId)
		}
		_, err := followAutomationRun(app, ctx, run.Id)
		return err
	}
	return printAutomationRun(app, opts, "queued", run)
}

func automationRunFinal(status string) bool {
	switch status {
	case "succeeded", "failed", "errored", "canceled", "timed_out":
		return true
	}
	return false
}

func promptMissingInputsAndConfirm(app clibase.App, opts clibase.Options, def *corev1.AutomationDefinition, inputs map[string]string, yes bool) error {
	reader := bufio.NewReader(app.Stdin())
	interactive := !opts.NonInteractive && clibase.IsTerminal(app.Stdin())

	for _, spec := range def.GetInputs() {
		if _, ok := inputs[spec.GetName()]; ok {
			continue
		}
		if !spec.GetRequired() || spec.GetDefaultValue() != "" {
			continue
		}
		if !interactive {
			return clibase.UserError("invalid_argument", fmt.Sprintf("required input %q is missing", spec.GetName()), fmt.Sprintf("Pass --input %s=<value>.", spec.GetName()))
		}
		prompt := spec.GetName()
		if len(spec.GetOptions()) > 0 {
			prompt += " (" + strings.Join(spec.GetOptions(), "|") + ")"
		}
		if spec.GetDescription() != "" {
			prompt += " - " + spec.GetDescription()
		}
		fmt.Fprintf(app.Stderr(), "%s: ", prompt)
		line, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		val := strings.TrimSpace(line)
		if val == "" {
			return clibase.UserError("invalid_argument", fmt.Sprintf("required input %q is empty", spec.GetName()), "")
		}
		inputs[spec.GetName()] = val
	}

	if confirm := def.GetManual().GetConfirm(); confirm != "" && !yes {
		if !interactive {
			return clibase.UserError("confirmation_required", confirm, "Pass --yes to confirm non-interactively.")
		}
		fmt.Fprintf(app.Stderr(), "%s [y/N]: ", confirm)
		line, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		ans := strings.ToLower(strings.TrimSpace(line))
		if ans != "y" && ans != "yes" {
			return clibase.UserError("canceled", "automation run canceled", "")
		}
	}
	return nil
}

func runAction(app clibase.App, ctx context.Context, opts clibase.Options, runID, action string) error {
	var run *corev1.AutomationRun
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		switch action {
		case "rerun":
			run, err = s.Automation().RerunAutomationRun(s.Ctx(), &corev1.RerunAutomationRunRequest{RunId: strings.TrimSpace(runID)})
		default:
			run, err = s.Automation().CancelAutomationRun(s.Ctx(), &corev1.CancelAutomationRunRequest{RunId: strings.TrimSpace(runID)})
		}
		return WrapError(err)
	}); err != nil {
		return err
	}
	verb := "queued"
	if action == "cancel" {
		verb = "canceled"
	}
	return printAutomationRun(app, opts, verb, run)
}
