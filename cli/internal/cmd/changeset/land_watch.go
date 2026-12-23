package changeset

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/mcpserver"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

var landRequiredCheckPattern = regexp.MustCompile(`required check "([^"]+)"`)

// RerunCheckSummary describes a check run retried before landing.
type RerunCheckSummary struct {
	Name    string `json:"name"`
	RunID   string `json:"run_id"`
	Status  string `json:"status,omitempty"`
	Attempt int32  `json:"attempt,omitempty"`
}

// RerunAutomationSummary describes an automation run retried before landing.
type RerunAutomationSummary struct {
	ID           string `json:"id"`
	AutomationID string `json:"automation_id"`
	Status       string `json:"status,omitempty"`
}

// SkippedRerunSummary describes a failed check or automation run that could not
// be retried automatically (for example, an external CI provider check).
type SkippedRerunSummary struct {
	Name  string `json:"name"`
	RunID string `json:"run_id"`
	Error string `json:"error"`
}

// RetryFailedResult aggregates checks and automations retried by `--retry-failed`.
type RetryFailedResult struct {
	Checks      []RerunCheckSummary      `json:"checks,omitempty"`
	Automations []RerunAutomationSummary `json:"automations,omitempty"`
	Skipped     []SkippedRerunSummary    `json:"skipped,omitempty"`
}

// ResolveLandWatchFlags unifies `--wait`, `--no-watch`, and explicit
// `--watch-timeout` on `gs land`, `gs push --land`, and `gs auto rerun --reland`.
// Default behavior is fast enqueue (`wait=false`); passing `--wait` or an
// explicit `--watch-timeout` enables blocking watch unless `--no-watch` opts out.
func ResolveLandWatchFlags(waitFlag, noWatchFlag, watchTimeoutChanged bool) (bool, error) {
	if waitFlag && noWatchFlag {
		return false, clibase.UserError(
			"invalid_args",
			"cannot use --wait and --no-watch together",
			"Pass --wait (or --watch-timeout) to block until landed, or --no-watch to enqueue and return immediately.",
		)
	}
	if noWatchFlag {
		return false, nil
	}
	return waitFlag || watchTimeoutChanged, nil
}

// ResolveSubmitWatchFlags reconciles `--wait` and `--no-watch` on `gs submit`
// (which watches by default unless `--no-watch` is passed).
func ResolveSubmitWatchFlags(waitFlag, noWatchFlag bool) (bool, error) {
	if waitFlag && noWatchFlag {
		return false, clibase.UserError(
			"invalid_args",
			"cannot use --wait and --no-watch together",
			"Pass --wait (default) to watch checks and publish, or --no-watch to return immediately.",
		)
	}
	return !noWatchFlag, nil
}

func pendingCheckFromLandReason(reason string) string {
	match := landRequiredCheckPattern.FindStringSubmatch(reason)
	if len(match) < 2 {
		return ""
	}
	return strings.TrimSpace(match[1])
}

func isCheckFailureLandReason(reason string) bool {
	lower := strings.ToLower(strings.TrimSpace(reason))
	if !strings.Contains(lower, "required check") {
		return false
	}
	return strings.Contains(lower, "failed") ||
		strings.Contains(lower, "errored") ||
		strings.Contains(lower, "canceled") ||
		strings.Contains(lower, "timed_out")
}

func isLandedState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "landed", "submitted":
		return true
	default:
		return false
	}
}

func waitForLandEntry(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	changesetID string,
	initial *corev1.LandQueueEntry,
	timeout time.Duration,
) (*corev1.LandQueueEntry, error) {
	client := corev1.NewChangesetServiceClient(conn)
	waitCfg := resolveWaitConfig(deps.ChangesetWait)
	deadline := time.Now().Add(timeout)
	entry := initial
	lastPrintedState := strings.ToLower(strings.TrimSpace(entry.GetState()))
	seenValidating := lastPrintedState == "validating"
	lastSummary := ""
	lastPendingCheck := ""
	step := 0

	var progressOut io.Writer
	var daemons CheckDaemonWatcher
	if !opts.Quiet && !opts.JSONOutput() {
		progressOut = app.Stderr()
		if deps.NewCheckDaemonWatch != nil {
			daemons = deps.NewCheckDaemonWatch(progressOut)
		}
	}
	progress := NewCheckProgressWatch(progressOut)
	progress.WaitAll = deps.WaitAllChecks
	progress.LocalRequired = deps.WorkspaceRequiredChecksForChangeset
	progress.AuthContext = deps.authContext

	var (
		pushWakeCh   <-chan struct{}
		stopPushWake func()
	)
	if conn != nil && deps.ChangesetWait == nil && deps.StartChangesetPushWakeup != nil {
		pushWakeCh, stopPushWake = deps.StartChangesetPushWakeup(ctx, conn, cfg, changesetID)
		defer func() {
			if stopPushWake != nil {
				stopPushWake()
			}
		}()
	}

	pollChecks := func(cur *corev1.LandQueueEntry) {
		pendingCheck := pendingCheckFromLandReason(cur.GetFailureReason())
		// Observe live check transitions and capture FailedRuns without aborting
		// before the server transitions the land entry to its terminal state.
		_ = progress.Poll(ctx, conn, cfg, changesetID, pendingCheck)
		if daemons != nil && pendingCheck != "" {
			daemons.Look(ctx, conn, cfg, changesetID, pendingCheck, pendingCheck != lastPendingCheck)
		}
		lastPendingCheck = pendingCheck
	}

	manualBlockedSince := time.Time{}
	lastManualKey := ""
	lastManualSummary := ""
	lastManualHint := ""
	printedManualKey := ""

	inspectManualGate := func(cur *corev1.LandQueueEntry) (bool, string, string) {
		state := strings.ToLower(strings.TrimSpace(cur.GetState()))
		if isTerminalLandState(state) || state == "landing" || state == "bisecting" {
			return false, "", ""
		}
		blockers, ok := detectStaticManualLandBlockers(ctx, conn, deps, cfg, changesetID)
		if !ok {
			return false, "", ""
		}
		key, summaryText, hintText := formatManualLandBlockers(blockers)
		return true, key + "\x00" + summaryText, hintText
	}

	if !isTerminalLandState(entry.GetState()) {
		if progressOut != nil {
			label := clibase.FirstNonEmpty(entry.GetChangesetHandle(), model.ShortChangesetID(changesetID), changesetID)
			if pos := entry.GetPosition(); pos > 0 {
				fmt.Fprintf(progressOut, "waiting for %s to land (%s, position %d)...\n", label, entry.GetState(), pos)
			} else {
				fmt.Fprintf(progressOut, "waiting for %s to land (%s)...\n", label, entry.GetState())
			}
		}
		pollChecks(entry)
	}

	for !isTerminalLandState(entry.GetState()) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			label := clibase.FirstNonEmpty(entry.GetChangesetHandle(), model.ShortChangesetID(changesetID), changesetID)
			msg := fmt.Sprintf("timed out waiting for %s to land (last state: %s)", label, entry.GetState())
			hint := fmt.Sprintf("Run gs land --status %s --wait to keep watching.", label)
			if lastManualSummary != "" {
				msg = fmt.Sprintf("timed out waiting for %s to land; blocked on manual gate(s): %s", label, lastManualSummary)
				if lastManualHint != "" {
					hint = lastManualHint
				}
			}
			return entry, clibase.UserError("land_wait_timeout", msg, hint)
		}
		delay := waitCfg.PublishPollDelay(step, "pending_publish")
		step++
		if delay > remaining {
			delay = remaining
		}
		if pushWakeCh != nil {
			if err := SleepOrWakeWithContext(ctx, delay, pushWakeCh); err != nil {
				return entry, err
			}
		} else if err := waitCfg.Sleep(ctx, delay); err != nil {
			return entry, err
		}
		next, err := client.GetLandStatus(deps.authContext(ctx, cfg), &corev1.GetLandStatusRequest{
			ChangesetId: changesetID,
			EntryId:     entry.GetId(),
		})
		if err != nil {
			return entry, err
		}
		entry = next
		pollChecks(entry)
		if progressOut != nil {
			state := strings.ToLower(strings.TrimSpace(entry.GetState()))
			label := clibase.FirstNonEmpty(entry.GetChangesetHandle(), model.ShortChangesetID(changesetID), changesetID)
			summary := progress.RequiredSummary(changesetID)
			embeddedSummary := false
			if shouldPrintLandStateTransition(lastPrintedState, state, seenValidating) {
				if state == "validating" && summary != "" {
					fmt.Fprintf(progressOut, "land %s: %s (%s)\n", label, entry.GetState(), summary)
					lastSummary = summary
					embeddedSummary = true
				} else {
					fmt.Fprintf(progressOut, "land %s: %s\n", label, entry.GetState())
				}
				lastPrintedState = state
				if state == "validating" {
					seenValidating = true
				}
			}
			if !embeddedSummary && !isTerminalLandState(state) && state != "landing" && summary != "" && summary != lastSummary {
				fmt.Fprintf(progressOut, "checks %s: %s\n", label, summary)
				lastSummary = summary
			}
		}
		if manualOnly, keyAndSummary, hintText := inspectManualGate(entry); manualOnly {
			key, summaryText, _ := strings.Cut(keyAndSummary, "\x00")
			if key != lastManualKey {
				lastManualKey = key
				lastManualSummary = summaryText
				lastManualHint = hintText
				manualBlockedSince = time.Now()
			}
			if progressOut != nil && key != printedManualKey && !(key == "ci_approval" && progress.CIApprovalHint(changesetID) != "") {
				printedManualKey = key
				if hintText != "" {
					fmt.Fprintf(progressOut, "blocked on manual gate(s): %s — %s\n", summaryText, hintText)
				} else {
					fmt.Fprintf(progressOut, "blocked on manual gate(s): %s\n", summaryText)
				}
			}
			if manualGateFailFastWindow >= 0 && time.Since(manualBlockedSince) >= manualGateFailFastWindow {
				label := clibase.FirstNonEmpty(entry.GetChangesetHandle(), model.ShortChangesetID(changesetID), changesetID)
				hint := hintText
				if hint == "" {
					hint = fmt.Sprintf("Run gs cs status %s to inspect remaining blockers.", label)
				}
				return entry, clibase.UserError(
					"land_manual_gate_blocked",
					fmt.Sprintf("%s is queued for auto-merge but blocked on manual gate(s): %s", label, summaryText),
					hint,
				)
			}
		} else {
			manualBlockedSince = time.Time{}
			lastManualKey = ""
			lastManualSummary = ""
			lastManualHint = ""
		}
	}

	// One final poll to flush any final check transition and gather failing check
	// log tails if the land queue evicted this changeset.
	pollChecks(entry)
	if !isLandedState(entry.GetState()) && progressOut != nil && deps.PrintCheckRunLogTail != nil && len(progress.FailedRuns) > 0 {
		for _, failedRun := range progress.FailedRuns {
			deps.PrintCheckRunLogTail(ctx, conn, cfg, failedRun)
		}
	}
	return entry, nil
}

// manualGateFailFastWindow is how long waitForLandEntry waits after all checks
// stop running and only manual gates remain before failing fast. Overridable in tests.
var manualGateFailFastWindow = 30 * time.Second

func isManualLandGateBlockerKind(kind string) bool {
	switch kind {
	case "ci_approval", "secrets_allowance", "approval", "changes_requested", "conflicts":
		return true
	default:
		return false
	}
}

func detectStaticManualLandBlockers(
	ctx context.Context,
	conn *grpc.ClientConn,
	deps Deps,
	cfg workspace.UserConfig,
	changesetID string,
) ([]ReadinessBlocker, bool) {
	if conn == nil || strings.TrimSpace(changesetID) == "" {
		return nil, false
	}
	callCtx := deps.authContext(ctx, cfg)
	cs, err := corev1.NewChangesetServiceClient(conn).GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: changesetID})
	if err != nil || cs == nil || isTerminalChangesetStatus(cs.GetStatus()) {
		return nil, false
	}
	patchsetID := cs.GetCurrentPatchsetId()
	var data ReadinessData
	if resp, err := corev1.NewCheckServiceClient(conn).ListCheckRuns(callCtx, &corev1.ListCheckRunsRequest{
		ChangesetId: changesetID,
		PatchsetId:  patchsetID,
	}); err == nil {
		data.CheckRuns = mcpserver.LatestPatchsetCheckRuns(resp.GetRuns(), patchsetID)
	}
	if resp, err := corev1.NewAutomationServiceClient(conn).ListAutomationRuns(callCtx, &corev1.ListAutomationRunsRequest{
		ChangesetId: changesetID,
		Limit:       50,
	}); err == nil {
		data.AutomationRuns = currentPatchsetAutomationRuns(resp.GetRuns(), patchsetID)
		for _, ar := range data.AutomationRuns {
			switch strings.ToLower(strings.TrimSpace(ar.GetStatus())) {
			case "queued", "running", "waiting":
				return nil, false
			}
		}
	}
	summary := BuildReadinessSummary(cs, data)
	if summary == nil || len(summary.Blockers) == 0 {
		return nil, false
	}
	for _, c := range summary.RequiredChecks {
		if c.State == "running" {
			return nil, false
		}
	}
	for _, c := range summary.OtherChecks {
		if c.State == "running" {
			return nil, false
		}
	}
	for _, b := range summary.Blockers {
		if !isManualLandGateBlockerKind(b.Kind) {
			return nil, false
		}
	}
	return summary.Blockers, true
}

func formatManualLandBlockers(blockers []ReadinessBlocker) (key, summaryText, hintText string) {
	var kinds []string
	var summaries []string
	var cmds []string
	seenCmd := map[string]bool{}
	for _, b := range blockers {
		kinds = append(kinds, b.Kind)
		if s := strings.TrimSpace(b.Summary); s != "" {
			summaries = append(summaries, s)
		}
		if r := strings.TrimSpace(b.Remediation); r != "" && !seenCmd[r] {
			seenCmd[r] = true
			cmds = append(cmds, r)
		}
	}
	key = strings.Join(kinds, ",")
	summaryText = strings.Join(summaries, "; ")
	if len(cmds) > 0 {
		hintText = "Resolve with: " + strings.Join(cmds, " && ")
	}
	return key, summaryText, hintText
}

func shouldPrintLandStateTransition(prevState, nextState string, seenValidating bool) bool {
	prev := strings.ToLower(strings.TrimSpace(prevState))
	next := strings.ToLower(strings.TrimSpace(nextState))
	if next == "" || next == prev {
		return false
	}
	if isTerminalLandState(next) || next == "failed" || next == "bisecting" || next == "landing" {
		return true
	}
	if seenValidating && (next == "queued" || next == "validating") {
		return false
	}
	return true
}

func retryFailedBeforeLand(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	cs *corev1.Changeset,
) (RetryFailedResult, error) {
	var res RetryFailedResult
	var err error
	if deps.RerunFailedChecks != nil {
		res, err = deps.RerunFailedChecks(ctx, conn, cfg, cs)
	} else {
		res, err = rerunFailedChecksDirect(deps.authContext(ctx, cfg), conn, cs)
	}
	if err != nil {
		return RetryFailedResult{}, err
	}

	if !opts.Quiet && !opts.JSONOutput() {
		for _, chk := range res.Checks {
			fmt.Fprintf(app.Stdout(), "rerunning %s as %s (attempt %d)\n", chk.Name, chk.RunID, chk.Attempt)
		}
		for _, ar := range res.Automations {
			fmt.Fprintf(app.Stdout(), "rerunning automation %s as %s\n", ar.AutomationID, ar.ID)
		}
		for _, sk := range res.Skipped {
			fmt.Fprintf(app.Stderr(), "could not rerun %s (%s): %s\n", sk.Name, sk.RunID, sk.Error)
		}
	}

	if len(res.Checks) == 0 && len(res.Automations) == 0 && len(res.Skipped) > 0 {
		handle := clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.GetId())
		return res, clibase.UserError(
			"rerun_failed",
			fmt.Sprintf("could not rerun any of the %d failed check(s) on %s", len(res.Skipped), handle),
			"External checks such as github-ci require a new patchset or retrying from their provider.",
		)
	}
	return res, nil
}

func rerunFailedChecksDirect(callCtx context.Context, conn *grpc.ClientConn, cs *corev1.Changeset) (RetryFailedResult, error) {
	var out RetryFailedResult
	if conn == nil || cs == nil {
		return out, nil
	}
	patchsetID := cs.GetCurrentPatchsetId()
	linkedAutoRunIDs := map[string]bool{}

	checkClient := corev1.NewCheckServiceClient(conn)
	if resp, err := checkClient.ListCheckRuns(callCtx, &corev1.ListCheckRunsRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  patchsetID,
	}); err == nil {
		latest := mcpserver.LatestPatchsetCheckRuns(resp.GetRuns(), patchsetID)
		for _, run := range latest {
			if run == nil {
				continue
			}
			if aid := strings.TrimSpace(run.GetAutomationRunId()); aid != "" {
				linkedAutoRunIDs[aid] = true
			}
			if !IsFailedCheckStatus(run.GetStatus()) {
				continue
			}
			next, rerr := checkClient.RerunCheck(callCtx, &corev1.RerunCheckRequest{RunId: run.GetId()})
			if rerr != nil {
				out.Skipped = append(out.Skipped, SkippedRerunSummary{
					Name:  run.GetCheckName(),
					RunID: run.GetId(),
					Error: grpcStatusMessage(rerr),
				})
				continue
			}
			out.Checks = append(out.Checks, RerunCheckSummary{
				Name:    next.GetCheckName(),
				RunID:   next.GetId(),
				Status:  next.GetStatus(),
				Attempt: next.GetAttempt(),
			})
		}
	} else if grpcstatus.Code(err) != codes.Unimplemented {
		return out, err
	}

	autoClient := corev1.NewAutomationServiceClient(conn)
	if resp, err := autoClient.ListAutomationRuns(callCtx, &corev1.ListAutomationRunsRequest{
		Account:     cs.GetAuthoringSlice().GetAccount(),
		ChangesetId: cs.GetId(),
		Limit:       100,
	}); err == nil {
		latestByAuto := map[string]*corev1.AutomationRun{}
		for _, run := range resp.GetRuns() {
			if run == nil {
				continue
			}
			if run.GetPatchsetId() != "" && patchsetID != "" && run.GetPatchsetId() != patchsetID {
				continue
			}
			if _, seen := latestByAuto[run.GetAutomationId()]; !seen {
				latestByAuto[run.GetAutomationId()] = run
			}
		}
		for _, run := range latestByAuto {
			if linkedAutoRunIDs[run.GetId()] {
				continue
			}
			st := strings.ToLower(strings.TrimSpace(run.GetStatus()))
			if st != "failed" && st != "errored" && st != "timed_out" {
				continue
			}
			again, rerr := autoClient.RerunAutomationRun(callCtx, &corev1.RerunAutomationRunRequest{RunId: run.GetId()})
			if rerr != nil {
				out.Skipped = append(out.Skipped, SkippedRerunSummary{
					Name:  run.GetAutomationId(),
					RunID: run.GetId(),
					Error: grpcStatusMessage(rerr),
				})
				continue
			}
			out.Automations = append(out.Automations, RerunAutomationSummary{
				ID:           again.GetId(),
				AutomationID: again.GetAutomationId(),
				Status:       again.GetStatus(),
			})
		}
	} else if grpcstatus.Code(err) != codes.Unimplemented {
		return out, err
	}
	return out, nil
}

func grpcStatusMessage(err error) string {
	if err == nil {
		return ""
	}
	if st, ok := grpcstatus.FromError(err); ok {
		if st.Message() != "" {
			return st.Message()
		}
		return st.Code().String()
	}
	return err.Error()
}
