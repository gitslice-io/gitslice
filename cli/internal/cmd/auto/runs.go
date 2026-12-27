package auto

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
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
	account, automation, changeset, eventKind, rawFolder, status string,
	limit int,
) ([]*corev1.AutomationRun, error) {
	eventKind = strings.TrimSpace(eventKind)
	status = strings.ToLower(strings.TrimSpace(status))
	rawFolder = strings.TrimSpace(rawFolder)

	var folder string
	if rawFolder != "" {
		var err error
		folder, err = automationFolder(app, rawFolder)
		if err != nil {
			return nil, err
		}
	}

	reqLimit := int32(limit)
	if (eventKind != "" || status != "" || folder != "") && reqLimit > 0 && reqLimit < 200 {
		reqLimit = 200
	}
	req := &corev1.ListAutomationRunsRequest{
		Limit:     reqLimit,
		Folder:    folder,
		EventKind: eventKind,
		Status:    status,
	}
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
		acctInput := account
		if strings.TrimSpace(acctInput) == "" && folder != "" {
			acctInput = accountFromCanonicalPath(folder)
		}
		var err error
		if req.Account, err = resolveAutomationAccount(app, s, acctInput); err != nil {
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
		if status != "" && !strings.EqualFold(run.GetStatus(), status) {
			continue
		}
		if folder != "" && run.GetFolder() != "" && !strings.EqualFold(run.GetFolder(), folder) {
			continue
		}
		filtered = append(filtered, run)
		if limit > 0 && len(filtered) >= limit {
			break
		}
	}
	return filtered, nil
}

func runRuns(app clibase.App, ctx context.Context, opts clibase.Options, account, automation, changeset, eventKind, folder, status string, limit int, watch bool, timeout time.Duration) error {
	if limit < 1 || limit > 200 {
		return clibase.UserError("invalid_argument", fmt.Sprintf("invalid --limit %d (must be between 1 and 200)", limit), "Pass a value between 1 and 200.")
	}
	automation = strings.TrimSpace(automation)
	eventKind = strings.TrimSpace(eventKind)
	folder = strings.TrimSpace(folder)
	status = strings.TrimSpace(status)
	if !watch {
		var filtered []*corev1.AutomationRun
		if err := app.WithSession(ctx, func(s clibase.Session) error {
			var err error
			filtered, err = listFilteredAutomationRuns(app, s, account, automation, changeset, eventKind, folder, status, limit)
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
			filtered, err := listFilteredAutomationRuns(app, s, account, automation, changeset, eventKind, folder, status, limit)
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
	runID = strings.TrimSpace(runID)
	if strings.HasPrefix(runID, "run_") {
		var cr *corev1.CheckRun
		if err := app.WithSession(ctx, func(s clibase.Session) error {
			var err error
			cr, err = s.Check().GetCheckRun(s.Ctx(), &corev1.GetCheckRunRequest{RunId: runID})
			return err
		}); err != nil {
			return err
		}
		out := checkRunToDetailOutput(cr)
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, out)
		}
		if opts.Quiet {
			return nil
		}
		printCheckRunDetails(app, out)
		return nil
	}
	var run *corev1.AutomationRun
	var stepRuns []*corev1.AutomationRun
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		run, err = s.Automation().GetAutomationRun(s.Ctx(), &corev1.GetAutomationRunRequest{RunId: runID})
		if err != nil {
			return WrapError(err)
		}
		if run.Action == "steps" {
			stepRuns = listOrderedPipelineChildren(s, run.Id)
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
		if err != nil {
			if grpcstatus.Code(err) == codes.NotFound && fromChangeset == "" {
				return enrichAutomationNotFoundError(s, account, triggerID, ref, err)
			}
			return WrapError(err)
		}
		return nil
	}); err != nil {
		return err
	}
	if follow {
		if !opts.JSONOutput() && !opts.Quiet {
			fmt.Fprintf(app.Stderr(), "started run %s of %s\n", run.Id, run.AutomationId)
			if webURL := runWebURL(run.Id); webURL != "" {
				fmt.Fprintf(app.Stderr(), "view: %s\n", webURL)
			}
		}
		finalRun, followErr := followAutomationRunWithTail(app, ctx, run.Id, 0, opts.JSONOutput() || opts.Quiet)
		if opts.JSONOutput() {
			outRun := finalRun
			if outRun == nil {
				outRun = run
			}
			if jerr := app.WriteJSONOutput(opts, automationRunToOutput(outRun)); jerr != nil {
				return jerr
			}
		}
		return followErr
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

func runCancelBulk(app clibase.App, ctx context.Context, opts clibase.Options, changeset, automation string, queuedOnly bool) error {
	changeset = strings.TrimSpace(changeset)
	automation = strings.TrimSpace(automation)
	var canceled []*corev1.AutomationRun
	var skipped []string
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		runs, err := listFilteredAutomationRuns(app, s, "", automation, changeset, "", "", "", 200)
		if err != nil {
			return err
		}
		for _, run := range runs {
			if automationRunFinal(run.GetStatus()) {
				continue
			}
			if queuedOnly && !strings.EqualFold(run.GetStatus(), "queued") {
				continue
			}
			res, cerr := s.Automation().CancelAutomationRun(s.Ctx(), &corev1.CancelAutomationRunRequest{RunId: run.GetId()})
			if cerr != nil {
				skipped = append(skipped, fmt.Sprintf("%s (%v)", run.GetId(), WrapError(cerr)))
				continue
			}
			canceled = append(canceled, res)
		}
		return nil
	}); err != nil {
		return err
	}

	out := make([]AutomationRunOutput, 0, len(canceled))
	for _, r := range canceled {
		out = append(out, automationRunToOutput(r))
	}
	if opts.JSONOutput() {
		payload := map[string]any{
			"changeset": changeset,
			"count":     len(out),
			"runs":      out,
		}
		if len(skipped) > 0 {
			payload["skipped"] = skipped
		}
		return app.WriteJSONOutput(opts, payload)
	}
	if opts.Quiet {
		return nil
	}
	if len(out) == 0 {
		if queuedOnly {
			fmt.Fprintln(app.Stdout(), "no queued automation runs to cancel")
		} else {
			fmt.Fprintln(app.Stdout(), "no open automation runs to cancel")
		}
		return nil
	}
	for _, r := range out {
		fmt.Fprintf(app.Stdout(), "canceled run %s of %s\n", r.ID, r.Automation)
	}
	fmt.Fprintf(app.Stdout(), "canceled %d run(s)\n", len(out))
	for _, s := range skipped {
		fmt.Fprintf(app.Stderr(), "skipped: %s\n", s)
	}
	return nil
}

const maxNotFoundSuggestions = 5

func enrichAutomationNotFoundError(s clibase.Session, account, requestedID, ref string, origErr error) error {
	msg := strings.TrimSpace(grpcstatus.Convert(origErr).Message())
	if msg == "" {
		msg = fmt.Sprintf("automation %q not found", requestedID)
	}
	hasManual := true
	lookupCtx, cancel := context.WithTimeout(s.Ctx(), 3*time.Second)
	defer cancel()
	resp, lerr := s.Automation().ListAutomations(lookupCtx, &corev1.ListAutomationsRequest{
		Scope:     "account_catalog",
		Account:   account,
		Ref:       ref,
		HasManual: &hasManual,
		PageSize:  200,
	})
	var hint string
	if lerr == nil && resp != nil {
		if suggestions := suggestClosestAutomationIDs(requestedID, resp.GetAutomations(), maxNotFoundSuggestions); len(suggestions) > 0 {
			hint = fmt.Sprintf("Did you mean: %s? Run gs auto ls --manual to list all runnable workflows.", strings.Join(suggestions, ", "))
		}
	}
	if hint == "" {
		hint = "Run gs auto ls --manual to list runnable workflows in this account."
	}
	return clibase.Error{
		Code:    "not_found",
		Message: msg,
		Hint:    hint,
		Cause:   origErr,
	}
}

func suggestClosestAutomationIDs(requested string, defs []*corev1.AutomationDefinition, max int) []string {
	if max <= 0 || len(defs) == 0 {
		return nil
	}
	q := strings.ToLower(strings.Trim(strings.TrimSpace(requested), "/"))
	if q == "" {
		return nil
	}
	qBase := lastAutomationSegment(q)
	qTokens := splitAutomationTokens(q)

	type scoredCandidate struct {
		id    string
		tier  int
		dist  int
		fullD int
	}
	seen := make(map[string]bool, len(defs))
	var matches []scoredCandidate
	for _, def := range defs {
		id := strings.TrimSpace(def.GetId())
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		idLow := strings.ToLower(id)
		baseLow := lastAutomationSegment(idLow)
		dFull := editDistance(q, idLow)
		dBase := editDistance(q, baseLow)
		if qBase != q {
			if db := editDistance(qBase, baseLow); db < dBase {
				dBase = db
			}
		}
		dMin := dFull
		if dBase < dMin {
			dMin = dBase
		}

		tier := -1
		switch {
		case baseLow == q || baseLow == qBase && qBase != "":
			tier = 0
		case strings.HasPrefix(idLow, q) || strings.HasPrefix(baseLow, q):
			tier = 1
		case strings.Contains(idLow, q) || (len(baseLow) >= 3 && strings.Contains(q, baseLow)):
			tier = 2
		case hasSharedAutomationToken(qTokens, splitAutomationTokens(idLow)):
			tier = 3
		default:
			maxLen := len(q)
			if len(baseLow) > maxLen {
				maxLen = len(baseLow)
			}
			threshold := maxLen / 2
			if threshold < 3 {
				threshold = 3
			}
			if dMin <= threshold {
				tier = 4
			}
		}
		if tier >= 0 {
			matches = append(matches, scoredCandidate{id: id, tier: tier, dist: dMin, fullD: dFull})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].tier != matches[j].tier {
			return matches[i].tier < matches[j].tier
		}
		if matches[i].dist != matches[j].dist {
			return matches[i].dist < matches[j].dist
		}
		if matches[i].fullD != matches[j].fullD {
			return matches[i].fullD < matches[j].fullD
		}
		return matches[i].id < matches[j].id
	})
	if len(matches) > max {
		matches = matches[:max]
	}
	out := make([]string, len(matches))
	for i, m := range matches {
		out[i] = m.id
	}
	return out
}

func lastAutomationSegment(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

func splitAutomationTokens(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == '/' || r == '-' || r == '_' || r == '.' || r == ' '
	})
}

func hasSharedAutomationToken(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	set := make(map[string]bool, len(a))
	for _, tok := range a {
		if len(tok) >= 2 {
			set[tok] = true
		}
	}
	for _, tok := range b {
		if len(tok) >= 2 && set[tok] {
			return true
		}
	}
	return false
}

func editDistance(a, b string) int {
	if a == b {
		return 0
	}
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := 0; j <= len(b); j++ {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			m := prev[j] + 1
			if ins := curr[j-1] + 1; ins < m {
				m = ins
			}
			if sub := prev[j-1] + cost; sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}
