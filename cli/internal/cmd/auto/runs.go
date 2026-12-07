package auto

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func runRuns(app clibase.App, ctx context.Context, opts clibase.Options, account, automation, changeset, eventKind string, limit int) error {
	automation = strings.TrimSpace(automation)
	eventKind = strings.TrimSpace(eventKind)
	var resp *corev1.ListAutomationRunsResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		reqLimit := int32(limit)
		if eventKind != "" && reqLimit > 0 && reqLimit < 200 {
			reqLimit = 200
		}
		req := &corev1.ListAutomationRunsRequest{Limit: reqLimit}
		if changeset != "" {
			id, err := fullAutomationChangesetID(s, changeset)
			if err != nil {
				return err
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
				return err
			}
			req.AutomationId = automation
			if req.AutomationId != "" && !strings.Contains(req.AutomationId, "/") {
				resolvedID, _ := resolveAutomationIDAndDef(app, s, req.Account, req.AutomationId, "", false)
				req.AutomationId = resolvedID
			}
		}
		var err error
		resp, err = s.Automation().ListAutomationRuns(s.Ctx(), req)
		return WrapError(err)
	}); err != nil {
		return err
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
		line := fmt.Sprintf("%s\t%s\t%s\t%s\t%s", run.ID, run.Status, run.Automation, run.Event, run.CreatedAt)
		if run.Duration != "" {
			line += "\t" + run.Duration
		}
		if run.TriggeredBy != "" {
			line += "\tby " + run.TriggeredBy
		}
		if run.Error != "" {
			line += "\t" + oneLineSummary(run.Error)
		}
		fmt.Fprintln(app.Stdout(), line)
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

func runRerunFailed(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, changesetHandle string) error {
	var rerunRuns []*corev1.AutomationRun
	var fullCSID string
	if err := deps.withChangesetSession(app, ctx, changesetHandle, func(s clibase.Session, changesetID string) error {
		cs, err := s.GetChangeset(changesetID)
		if err != nil {
			return WrapError(err)
		}
		fullCSID = cs.GetId()
		resp, err := s.Automation().ListAutomationRuns(s.Ctx(), &corev1.ListAutomationRunsRequest{
			Account:     cs.GetAuthoringSlice().GetAccount(),
			ChangesetId: fullCSID,
			Limit:       100,
		})
		if err != nil {
			return WrapError(err)
		}
		latestByAuto := map[string]*corev1.AutomationRun{}
		for _, run := range resp.GetRuns() {
			if run.GetPatchsetId() != "" && cs.GetCurrentPatchsetId() != "" && run.GetPatchsetId() != cs.GetCurrentPatchsetId() {
				continue
			}
			if _, seen := latestByAuto[run.GetAutomationId()]; !seen {
				latestByAuto[run.GetAutomationId()] = run
			}
		}
		for _, run := range latestByAuto {
			st := run.GetStatus()
			if st != "failed" && st != "errored" && st != "timed_out" {
				continue
			}
			again, err := s.Automation().RerunAutomationRun(s.Ctx(), &corev1.RerunAutomationRunRequest{RunId: run.GetId()})
			if err != nil {
				return WrapError(err)
			}
			rerunRuns = append(rerunRuns, again)
		}
		return nil
	}); err != nil {
		return err
	}
	if len(rerunRuns) == 0 {
		// Fall back to CheckService failed-check reruns for legacy/direct check runs.
		if err := runCheckRerunFailed(app, deps, ctx, opts, changesetHandle); err == nil {
			return nil
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"changeset_id": fullCSID,
				"rerun_count":  0,
				"runs":         rerunRuns,
			})
		}
		if !opts.Quiet {
			fmt.Fprintln(app.Stdout(), "no failed automation runs on current patchset")
		}
		return nil
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{
			"changeset_id": fullCSID,
			"rerun_count":  len(rerunRuns),
			"runs":         rerunRuns,
		})
	}
	for _, run := range rerunRuns {
		if err := printAutomationRun(app, opts, "queued", run); err != nil {
			return err
		}
	}
	return nil
}
