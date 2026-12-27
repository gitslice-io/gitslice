package automations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/secretmask"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/outbound"
	"gitslice.io/gitslice/server/storage"
)

const (
	// DefaultDaemonCheckTimeout is the fallback execution timeout for a
	// daemon-backed container bash check when the automation omits timeout.
	DefaultDaemonCheckTimeout = 20 * time.Minute
	// DefaultDaemonCheckQueueTimeout bounds how long a daemon-backed check may
	// wait in the CI runner queue before starting. Separating queue wait from
	// execution timeout prevents bursts of queued checks from timing out before
	// a runner slot becomes free.
	DefaultDaemonCheckQueueTimeout = 2 * time.Hour
	// DaemonCheckExecGrace gives the CI daemon a small cushion past
	// spec.Automation.Timeout to emit its own timeout exit/logs before the
	// server's expiry sweeper forcibly terminates the automation run.
	DaemonCheckExecGrace = 2 * time.Minute
)

func daemonCheckTimeout(spec RunSpec) time.Duration {
	if spec.Automation.Timeout > 0 {
		return spec.Automation.Timeout
	}
	return DefaultDaemonCheckTimeout
}

func daemonCheckQueueDeadline(now time.Time, execTimeout time.Duration) time.Time {
	wait := DefaultDaemonCheckQueueTimeout
	if minExec := execTimeout + DaemonCheckExecGrace; minExec > wait {
		wait = minExec
	}
	return now.Add(wait)
}

// OpenChecks lists a run's checks that are still queued or running.
func (e *Engine) OpenChecks(ctx context.Context, run storage.AutomationRun) []*corev1.CheckRun {
	if run.ChangesetID == "" || e.stores.Checks == nil {
		return nil
	}
	checks, err := e.stores.Checks.ListCheckRuns(ctx, run.ChangesetID, run.PatchsetID)
	if err != nil {
		return nil
	}
	var out []*corev1.CheckRun
	for _, check := range checks {
		if check.GetAutomationRunId() == run.ID && (check.GetStatus() == "queued" || check.GetStatus() == "running") {
			out = append(out, check)
		}
	}
	return out
}

// CloseChecks gives a run's open checks a final status. The run is the
// writer, so the events this causes never set its own trigger off again.
func (e *Engine) CloseChecks(ctx context.Context, run storage.AutomationRun, status, summary string) {
	exitCode := int32(-1)
	if status == "passed" {
		exitCode = 0
	} else if status == "failed" {
		exitCode = 1
	}
	ctx = authctx.WithSubjectID(ctx, ActorPrefix+run.ID)
	type checkCanceler interface {
		CancelCheckRun(*corev1.CheckRun)
	}
	canceler, _ := e.launcher.(checkCanceler)
	for _, check := range e.OpenChecks(ctx, run) {
		if _, err := e.stores.Checks.UpdateCheckRunStatus(ctx, check.GetId(), status, exitCode, summary); err != nil && !errors.Is(err, storage.ErrConflict) {
			slog.WarnContext(ctx, "close trigger check", "run", run.ID, "check", check.GetId(), "error", err)
		} else if err == nil {
			if run.Metrics != nil {
				_ = e.stores.Checks.SetCheckRunMetrics(ctx, check.GetId(), run.Metrics)
			}
			if canceler != nil && check.GetDaemonId() != "" {
				canceler.CancelCheckRun(check)
			}
		}
	}
}

// IsPreviewRun reports whether run (or its stored spec) originated from an
// unlanded changeset definition (--from-changeset) and must never write
// authoritative check_results, participate in check reuse, or warm caches.
func IsPreviewRun(run storage.AutomationRun, spec RunSpec) bool {
	return run.IsPreview || spec.IsPreview || strings.TrimSpace(spec.DefinitionTree) != ""
}

// EnsureProjectedChecks creates queued CheckRun rows for a changeset-scoped
// action.bash automation that declares (or implicitly projects via required: true)
// check names, so `gs check list`, the web UI, and `gs submit` immediately see
// the automation as an active check without requiring manual gs-auto check calls.
// Daemon-backed container bash runs (UsesDaemonContainer) skip this step because
// launchDaemonBash creates their real "ci" CheckRun on the slice/account daemon.
// Unlanded preview runs (--from-changeset) are always skipped so they never
// project fake checks onto a changeset.
func (e *Engine) EnsureProjectedChecks(ctx context.Context, run storage.AutomationRun) {
	if e == nil || e.stores.Checks == nil || run.Action != ActionBash || run.ChangesetID == "" || run.PatchsetID == "" {
		return
	}
	if run.IsPreview {
		return
	}
	if run.Status != storage.AutomationRunQueued && run.Status != storage.AutomationRunRunning {
		return
	}
	var spec RunSpec
	if json.Unmarshal(run.Spec, &spec) != nil || len(spec.Automation.Checks) == 0 {
		return
	}
	if IsPreviewRun(run, spec) {
		return
	}
	if e.isDaemonBackedRun(ctx, run) {
		return
	}
	existing := map[string]bool{}
	if runs, err := e.stores.Checks.ListCheckRuns(ctx, run.ChangesetID, run.PatchsetID); err == nil {
		for _, cr := range runs {
			if cr.GetAutomationRunId() == run.ID {
				existing[cr.GetCheckName()] = true
			}
		}
	}
	actorCtx := authctx.WithSubjectID(ctx, ActorPrefix+run.ID)
	for _, localName := range spec.Automation.Checks {
		qualified := CheckID(run.AutomationID, localName)
		if existing[qualified] {
			continue
		}
		_, err := e.stores.Checks.CreateCheckRun(actorCtx, storage.CheckRunInput{
			ChangesetID:     run.ChangesetID,
			PatchsetID:      run.PatchsetID,
			CheckName:       qualified,
			Status:          "queued",
			Provenance:      "automation",
			AutomationRunID: run.ID,
		})
		if err != nil {
			slog.WarnContext(ctx, "create projected automation check", "run", run.ID, "check", qualified, "error", err)
		}
	}
}

// MarkProjectedChecksRunning transitions any queued projected CheckRuns owned
// by run to running once a dispatcher or self-hosted runner claims the run.
func (e *Engine) MarkProjectedChecksRunning(ctx context.Context, run storage.AutomationRun) {
	if e == nil || e.stores.Checks == nil || run.Action != ActionBash || run.ChangesetID == "" || run.PatchsetID == "" {
		return
	}
	actorCtx := authctx.WithSubjectID(ctx, ActorPrefix+run.ID)
	for _, check := range e.OpenChecks(ctx, run) {
		if check.GetStatus() != "queued" {
			continue
		}
		if _, err := e.stores.Checks.UpdateCheckRunStatus(actorCtx, check.GetId(), "running", -1, "running via automation "+run.AutomationID); err != nil && !errors.Is(err, storage.ErrConflict) {
			slog.WarnContext(ctx, "mark projected automation check running", "run", run.ID, "check", check.GetId(), "error", err)
		}
	}
}

// SettleBashChecks closes any still-open projected CheckRuns owned by a
// finished action.bash automation run using the run's terminal outcome. Checks
// that the script already settled explicitly via gs-auto check update are left
// untouched.
func (e *Engine) SettleBashChecks(ctx context.Context, run storage.AutomationRun) {
	if e == nil || e.stores.Checks == nil || run.Action != ActionBash || run.ChangesetID == "" || run.PatchsetID == "" {
		return
	}
	switch run.Status {
	case storage.AutomationRunSucceeded:
		e.CloseChecks(ctx, run, "passed", "passed via automation "+run.AutomationID)
	case storage.AutomationRunFailed:
		summary := strings.TrimSpace(run.Error)
		if summary == "" {
			summary = "failed in automation " + run.AutomationID
		}
		e.CloseChecks(ctx, run, "failed", summary)
	case storage.AutomationRunCanceled:
		summary := strings.TrimSpace(run.Error)
		if summary == "" {
			summary = "canceled in automation " + run.AutomationID
		}
		e.CloseChecks(ctx, run, "canceled", summary)
	default:
		summary := strings.TrimSpace(run.Error)
		if summary == "" {
			summary = "automation " + run.AutomationID + " " + run.Status
		}
		e.CloseChecks(ctx, run, "errored", summary)
	}
}

// SecretsFor returns the values of the named secrets at a folder, and the
// names that have none.
func (e *Engine) SecretsFor(ctx context.Context, folder string, names []string) (map[string]string, []string, error) {
	out := map[string]string{}
	if len(names) == 0 {
		return out, nil, nil
	}
	values, err := e.stores.Slices.SecretValuesAt(ctx, folder)
	if err != nil {
		return nil, nil, err
	}
	var missing []string
	for _, name := range names {
		if value, ok := values[name]; ok {
			out[name] = value
		} else {
			missing = append(missing, name)
		}
	}
	return out, missing, nil
}

// TargetedCheckMatcher is optionally implemented by a CheckLauncher to report
// whether a changeset-scoped container bash run with explicit runs_on targets
// matches a daemon in the slice/account check pool.
type TargetedCheckMatcher interface {
	MatchesPoolRunsOn(ctx context.Context, run storage.AutomationRun, targets []string) bool
}

func (e *Engine) isDaemonBackedRun(ctx context.Context, run storage.AutomationRun) bool {
	if run.Action != ActionBash {
		return false
	}
	var spec RunSpec
	if json.Unmarshal(run.Spec, &spec) != nil || spec.Automation.Action.Bash == nil {
		return false
	}
	b := spec.Automation.Action.Bash
	if run.RunsOn == "" {
		if b.UsesDaemonContainer() {
			return true
		}
		if e.launcher != nil && !e.HasCloudDispatcher() && run.ChangesetID != "" {
			return true
		}
		return false
	}
	if run.ChangesetID != "" && b.HasContainer() {
		if matcher, ok := e.launcher.(TargetedCheckMatcher); ok && matcher.MatchesPoolRunsOn(ctx, run, b.RunsOn) {
			return true
		}
	}
	return false
}

// launchDaemonBash dispatches a containerized action.bash automation (without
// explicit runs_on) to the slice/account automation daemon pool (agentd) as a
// linked CheckRun, waiting until the daemon finishes executing it.
func (e *Engine) launchDaemonBash(ctx context.Context, queued storage.AutomationRun) {
	run, err := e.stores.Automations.ClaimAutomationRun(ctx, queued.ID, RunLease)
	if err != nil {
		return
	}
	fail := func(reason string) {
		if updated, uerr := e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{Status: storage.AutomationRunErrored, Error: reason}); uerr == nil {
			e.CloseChecks(ctx, *updated, "errored", reason)
			e.OnRunFinished(ctx, *updated)
		}
	}
	var spec RunSpec
	if err := json.Unmarshal(run.Spec, &spec); err != nil {
		fail("the run has an unreadable spec")
		return
	}
	if run.ChangesetID == "" || run.PatchsetID == "" {
		fail("container bash automations without runs_on require a changeset event")
		return
	}
	if err := e.ValidateSliceBindingForClaim(ctx, *run); err != nil {
		fail(err.Error())
		return
	}
	if e.launcher == nil {
		fail("this server cannot run daemon container bash automations")
		return
	}
	created, err := e.launcher.LaunchAutomationBash(ctx, *run, spec)
	switch {
	case err != nil && created == 0:
		fail(err.Error())
		return
	case created == 0:
		// Nothing to run: an identical check already passed or was reused.
		if updated, uerr := e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{Status: storage.AutomationRunSucceeded}); uerr == nil {
			e.OnRunFinished(ctx, *updated)
		}
		return
	}
	timeout := daemonCheckTimeout(spec)
	update := storage.AutomationRunUpdate{
		Status:   storage.AutomationRunWaiting,
		Deadline: daemonCheckQueueDeadline(time.Now(), timeout),
	}
	if err != nil {
		update.Error = err.Error()
	}
	if _, err := e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, update); err == nil {
		e.FinishIfDone(ctx, run.ID)
	}
}

// ChecksOutcome is how a run ends once its checks are done: failed if the
// latest attempt of any check it owns failed or errored, else succeeded.
func (e *Engine) ChecksOutcome(ctx context.Context, run storage.AutomationRun) string {
	if run.ChangesetID == "" || e.stores.Checks == nil {
		return storage.AutomationRunSucceeded
	}
	checks, err := e.stores.Checks.ListCheckRuns(ctx, run.ChangesetID, run.PatchsetID)
	if err != nil {
		return storage.AutomationRunSucceeded
	}
	latest := make(map[string]*corev1.CheckRun)
	for _, check := range checks {
		if check.GetAutomationRunId() != run.ID {
			continue
		}
		name := check.GetCheckName()
		if prev, ok := latest[name]; !ok || check.GetAttempt() >= prev.GetAttempt() {
			latest[name] = check
		}
	}
	for _, check := range latest {
		if check.GetStatus() == "failed" || check.GetStatus() == "errored" {
			return storage.AutomationRunFailed
		}
	}
	return storage.AutomationRunSucceeded
}

// ReopenForCheckRerun moves a finished (or waiting) check-backed automation run
// back to waiting with a fresh queue-wait deadline when one of its checks is
// rerun or retried (for example via gs auto rerun, gs check rerun,
// AllowPatchsetSecrets, or lost-runner recovery), so FinishIfDone settles the
// updated outcome once the rerun completes.
func (e *Engine) ReopenForCheckRerun(ctx context.Context, runID string) {
	if e == nil || e.stores.Automations == nil || strings.TrimSpace(runID) == "" {
		return
	}
	run, err := e.stores.Automations.GetAutomationRun(ctx, runID)
	if err != nil || run == nil || !e.isDaemonBackedRun(ctx, *run) {
		return
	}
	if !storage.AutomationRunFinal(run.Status) && run.Status != storage.AutomationRunWaiting {
		return
	}
	var spec RunSpec
	_ = json.Unmarshal(run.Spec, &spec)
	timeout := daemonCheckTimeout(spec)
	_, _ = e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{
		storage.AutomationRunWaiting,
		storage.AutomationRunFailed,
		storage.AutomationRunErrored,
		storage.AutomationRunTimedOut,
		storage.AutomationRunCanceled,
		storage.AutomationRunSucceeded,
	}, storage.AutomationRunUpdate{
		Status:   storage.AutomationRunWaiting,
		Error:    "",
		Deadline: daemonCheckQueueDeadline(time.Now(), timeout),
	})
}

// StartCheckExecution switches a waiting daemon-backed automation run from its
// queue-wait deadline to its execution deadline (spec.Automation.Timeout +
// DaemonCheckExecGrace) once a CI daemon starts executing its check. When other
// open checks owned by the same run are still queued, the deadline is never
// shortened below the existing queue deadline.
func (e *Engine) StartCheckExecution(ctx context.Context, runID string) {
	if e == nil || e.stores.Automations == nil || strings.TrimSpace(runID) == "" {
		return
	}
	run, err := e.stores.Automations.GetAutomationRun(ctx, runID)
	if err != nil || run == nil || run.Status != storage.AutomationRunWaiting || !e.isDaemonBackedRun(ctx, *run) {
		return
	}
	var spec RunSpec
	_ = json.Unmarshal(run.Spec, &spec)
	deadline := time.Now().Add(daemonCheckTimeout(spec) + DaemonCheckExecGrace)
	daemonID := ""
	for _, check := range e.OpenChecks(ctx, *run) {
		if check.GetStatus() == "running" && daemonID == "" && strings.TrimSpace(check.GetDaemonId()) != "" {
			daemonID = strings.TrimSpace(check.GetDaemonId())
		}
		if check.GetStatus() == "queued" {
			if !run.Deadline.IsZero() && run.Deadline.After(deadline) {
				deadline = run.Deadline
			}
		}
	}
	_, _ = e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunWaiting}, storage.AutomationRunUpdate{
		Status:         storage.AutomationRunWaiting,
		Error:          run.Error,
		Deadline:       deadline,
		RunnerDaemonID: daemonID,
	})
}

// FinishIfDone ends a waiting or callback-claimed run once every check it
// reported or launched has a result. For check-backed runs, it also re-settles
// a previously failed/errored/timed-out run when rerun child checks finish so
// the parent automation stays consistent with its latest check attempts.
func (e *Engine) FinishIfDone(ctx context.Context, runID string) {
	run, err := e.stores.Automations.GetAutomationRun(ctx, runID)
	if err != nil {
		return
	}
	if len(e.OpenChecks(ctx, *run)) > 0 {
		return
	}
	inCallback := run.Status == storage.AutomationRunRunning && !run.Deadline.IsZero()
	isOpen := run.Status == storage.AutomationRunWaiting || inCallback
	canResettleCheck := e.isDaemonBackedRun(ctx, *run) && storage.AutomationRunFinal(run.Status)
	if !isOpen && !canResettleCheck {
		return
	}
	outcome := e.ChecksOutcome(ctx, *run)
	if !isOpen && outcome == run.Status {
		return
	}
	// Preserve timed_out when settleExpired closes open checks as "errored";
	// only re-settle a timed-out run if a subsequent check rerun passes.
	if !isOpen && run.Status == storage.AutomationRunTimedOut && outcome != storage.AutomationRunSucceeded {
		return
	}
	errMsg := run.Error
	if outcome == storage.AutomationRunSucceeded {
		errMsg = ""
	}
	from := []string{storage.AutomationRunWaiting, storage.AutomationRunRunning}
	if canResettleCheck {
		from = append(from, run.Status)
	}
	if updated, err := e.stores.Automations.UpdateAutomationRun(ctx, run.ID, from, storage.AutomationRunUpdate{
		Status: outcome,
		Error:  errMsg,
	}); err == nil {
		e.OnRunFinished(ctx, *updated)
	}
}

// sendHTTP makes one attempt of an http action.
func (e *Engine) sendHTTP(ctx context.Context, queued storage.AutomationRun) {
	var spec RunSpec
	_ = json.Unmarshal(queued.Spec, &spec)
	if isSerializedConcurrency(spec.Automation.Concurrency) {
		if !e.CanStartSerialized(ctx, queued) {
			return
		}
	}
	run, err := e.stores.Automations.ClaimAutomationRun(ctx, queued.ID, RunLease)
	if err != nil {
		return
	}
	if err := e.ValidateSliceBindingForClaim(ctx, *run); err != nil {
		if updated, uerr := e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{
			Status: storage.AutomationRunErrored,
			Error:  err.Error(),
		}); uerr == nil && updated != nil {
			e.OnRunFinished(ctx, *updated)
		}
		return
	}
	waitForCallback := spec.Automation.Action.HTTP != nil && spec.Automation.Action.HTTP.WaitForCallback
	status, errText, final := e.sendHTTPOnce(ctx, *run)
	update := storage.AutomationRunUpdate{ResponseStatus: status, Error: errText}
	switch {
	case errText == "" && waitForCallback:
		timeout := spec.Automation.Timeout
		if timeout <= 0 {
			timeout = DefaultTimeout
		}
		update.Status = storage.AutomationRunWaiting
		update.Deadline = time.Now().Add(timeout)
		_, _ = e.stores.Automations.AppendAutomationRunLog(ctx, run.ID, "stdout", fmt.Sprintf(
			"delivered: the endpoint answered %d; waiting for callback until %s.\n", status, update.Deadline.UTC().Format(time.RFC3339)))
	case errText == "":
		update.Status = storage.AutomationRunSucceeded
		// An http action ends when the endpoint takes the post; say so, so a
		// reader does not take "succeeded" for the endpoint's own result.
		_, _ = e.stores.Automations.AppendAutomationRunLog(ctx, run.ID, "stdout", fmt.Sprintf(
			"delivered: the endpoint answered %d. An http automation ends here; what the endpoint does next is not tracked (set wait_for_callback: true or use a worker with gs.waitForCallback to wait for its result).\n", status))
	case final || run.Attempt >= run.MaxAttempts:
		update.Status = storage.AutomationRunFailed
	default:
		update.Status = storage.AutomationRunQueued
		update.NextAttemptAt = time.Now().Add(outbound.RetryDelay(run.Attempt))
	}
	updated, err := e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, update)
	if err != nil && !errors.Is(err, storage.ErrConflict) {
		slog.Warn("record trigger http attempt", "run", run.ID, "error", err)
	} else if err == nil && storage.AutomationRunFinal(updated.Status) {
		e.OnRunFinished(ctx, *updated)
	}
}

func (e *Engine) sendHTTPOnce(ctx context.Context, run storage.AutomationRun) (int, string, bool) {
	var spec RunSpec
	if err := json.Unmarshal(run.Spec, &spec); err != nil || spec.Automation.Action.HTTP == nil {
		return 0, "the run has no http action", true
	}
	action := spec.Automation.Action.HTTP
	secrets, missing, err := e.SecretsFor(ctx, run.Folder, spec.Automation.Secrets)
	if err != nil {
		return 0, "read secrets: " + err.Error(), false
	}
	if len(missing) > 0 {
		return 0, fmt.Sprintf("no secret %s applies at %s", strings.Join(missing, ", "), run.Folder), true
	}
	masker := secretmask.New(secretValues(secrets))
	expand := func(value string) string {
		return SecretRef.ReplaceAllStringFunc(value, func(ref string) string {
			return secrets[SecretRef.FindStringSubmatch(ref)[1]]
		})
	}
	target := expand(action.URL)
	if _, err := e.opts.OutboundPolicy.ValidateURL(target); err != nil {
		return 0, masker.Mask(err.Error()), true
	}
	headers := make(map[string]string, len(action.Headers)+4)
	for name, value := range action.Headers {
		headers[name] = expand(value)
	}
	headers["X-Gitslice-Event"] = run.EventKind
	headers["X-Gitslice-Event-ID"] = run.EventID
	headers["X-Gitslice-Trigger"] = run.AutomationID
	headers["X-Gitslice-Trigger-Run"] = run.ID

	body := run.Payload
	if action.WaitForCallback {
		cbURL := e.CallbackURL(run.ID)
		if cbURL == "" {
			return 0, "wait_for_callback requires GITSLICE_TRIGGER_DISPATCH_URL or GITSLICE_CALLBACK_BASE_URL to be configured", true
		}
		headers["X-Gitslice-Callback-URL"] = cbURL
		payloadMap := map[string]any{}
		if len(body) > 0 {
			_ = json.Unmarshal(body, &payloadMap)
		}
		payloadMap["callback_url"] = cbURL
		if marshaled, err := json.Marshal(payloadMap); err == nil {
			body = marshaled
		}
	}

	signSecret := ""
	if action.Sign != "" {
		signSecret = secrets[action.Sign]
	}
	res, err := outbound.PostSignedJSON(ctx, outbound.PostJSONRequest{
		Client:     e.client,
		URL:        target,
		Body:       body,
		UserAgent:  userAgent,
		Headers:    headers,
		SignSecret: signSecret,
	})
	if err != nil {
		text, final := outbound.DescribeSendError(err)
		return 0, masker.Mask(text), final
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return res.StatusCode, "the endpoint answered " + res.Status, false
	}
	return res.StatusCode, "", false
}

func secretValues(secrets map[string]string) []string {
	out := make([]string, 0, len(secrets))
	for _, value := range secrets {
		out = append(out, value)
	}
	return out
}

// mustWait reports whether a serial run must wait for another open run:
// one already running or waiting, or an older queued one.
func mustWait(run storage.AutomationRun, open []storage.AutomationRun) bool {
	for _, other := range open {
		if other.ID == run.ID {
			continue
		}
		if other.Status == storage.AutomationRunRunning || other.Status == storage.AutomationRunWaiting {
			return true
		}
		if other.CreatedAt.Before(run.CreatedAt) || (other.CreatedAt.Equal(run.CreatedAt) && other.ID < run.ID) {
			return true
		}
	}
	return false
}

// CanStartSerialized reports whether a serialized run (serial or
// collapse-queued) is eligible to start now (no other running/waiting or older
// queued run in the same group or automation).
func (e *Engine) CanStartSerialized(ctx context.Context, run storage.AutomationRun) bool {
	var open []storage.AutomationRun
	var err error
	if run.ConcurrencyGroup != "" {
		open, err = e.stores.Automations.OpenAutomationRunsInGroup(ctx, run.Account, run.ConcurrencyGroup)
	} else {
		open, err = e.stores.Automations.OpenAutomationRuns(ctx, run.Account, run.AutomationID, "")
	}
	if err != nil {
		return false
	}
	return !mustWait(run, open)
}

// post hands a worker or bash run to the dispatcher, which claims it with
// StartRun. A post that is lost is posted again when its hold ends.
func (e *Engine) post(ctx context.Context, run storage.AutomationRun) {
	if run.Action == ActionBash && run.RunsOn != "" {
		// Self-hosted runner daemons claim runs_on jobs directly via
		// POST /automation-runner/claim rather than Cloudflare trigger-dispatch.
		return
	}
	if !e.DispatchConfigured() {
		if updated, err := e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunQueued}, storage.AutomationRunUpdate{
			Status: storage.AutomationRunErrored, Error: "this server runs no automation workers or containers: GITSLICE_TRIGGER_DISPATCH_URL is not set",
		}); err == nil {
			e.OnRunFinished(ctx, *updated)
		}
		return
	}
	var spec RunSpec
	_ = json.Unmarshal(run.Spec, &spec)
	if isSerializedConcurrency(spec.Automation.Concurrency) {
		if !e.CanStartSerialized(ctx, run) {
			return // its turn comes after the older runs
		}
	}
	if active, err := e.stores.Automations.CountActiveAutomationRuns(ctx, run.Account); err != nil || active >= MaxActivePerAccount {
		return
	}
	if run.Action == ActionBash {
		if activeBash, err := e.stores.Automations.CountActiveAutomationRunsByAction(ctx, run.Account, ActionBash); err != nil || activeBash >= MaxActiveBashPerAccount {
			return
		}
	}
	body, _ := json.Marshal(map[string]any{"run_id": run.ID, "action": run.Action, "ts": time.Now().Unix()})
	res, err := outbound.PostSignedJSON(ctx, outbound.PostJSONRequest{
		Client:           e.dispatch,
		URL:              e.opts.DispatchURL + "/run",
		Body:             body,
		UserAgent:        userAgent,
		SignHeader:       "X-Gitslice-Dispatch-Signature",
		Signature:        e.sign("dispatch", string(body)),
		MaxResponseBytes: maxResponse,
	})
	if err != nil {
		slog.Warn("post automation run to dispatcher", "run", run.ID, "action", run.Action, "error", err)
		return
	}
	if res.StatusCode/100 != 2 {
		slog.Warn("dispatcher refused automation run", "run", run.ID, "action", run.Action, "status", res.StatusCode, "body", string(res.Body))
	}
}

func (e *Engine) postCancel(runID string) {
	ctx, cancel := context.WithTimeout(context.Background(), dispatchWindow)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"run_id": runID, "ts": time.Now().Unix()})
	_, err := outbound.PostSignedJSON(ctx, outbound.PostJSONRequest{
		Client:           e.dispatch,
		URL:              e.opts.DispatchURL + "/cancel",
		Body:             body,
		UserAgent:        userAgent,
		SignHeader:       "X-Gitslice-Dispatch-Signature",
		Signature:        e.sign("dispatch", string(body)),
		MaxResponseBytes: maxResponse,
	})
	if err != nil {
		slog.Warn("post automation cancel to dispatcher", "run", runID, "error", err)
	}
}

// settleExpired ends or retries runs whose dispatcher went quiet, and times
// out runs that waited too long for callbacks.
func (e *Engine) settleExpired(ctx context.Context) {
	expired, err := e.stores.Automations.ExpiredAutomationRuns(ctx, dueBatch)
	if err != nil {
		return
	}
	for _, run := range expired {
		switch run.Status {
		case storage.AutomationRunRunning:
			if !run.Deadline.IsZero() {
				if !run.Deadline.After(time.Now()) {
					reason := "timed out waiting for callbacks"
					if updated, err := e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{Status: storage.AutomationRunTimedOut, Error: reason}); err == nil {
						e.CloseChecks(ctx, *updated, "errored", "the trigger run "+reason)
						e.OnRunFinished(ctx, *updated)
					}
					continue
				}
				_, _ = e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{
					Status: storage.AutomationRunWaiting, Deadline: run.Deadline,
				})
				continue
			}
			if run.Attempt < run.MaxAttempts {
				next := time.Now()
				if run.Action == ActionHTTP {
					next = next.Add(outbound.RetryDelay(run.Attempt))
				}
				_, _ = e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{
					Status: storage.AutomationRunQueued, Error: "interrupted; trying again", NextAttemptAt: next,
				})
				continue
			}
			reason := "interrupted: the run stopped before it finished; rerun it if it is safe to repeat"
			if updated, err := e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{Status: storage.AutomationRunErrored, Error: reason}); err == nil {
				e.CloseChecks(ctx, *updated, "errored", "the trigger run was interrupted")
				e.OnRunFinished(ctx, *updated)
			}
		case storage.AutomationRunWaiting:
			reason := e.waitingTimeoutReason(ctx, run)
			checkSummary := "the trigger run " + reason
			if e.isDaemonBackedRun(ctx, run) {
				checkSummary = reason
			}
			if updated, err := e.stores.Automations.UpdateAutomationRun(ctx, run.ID, []string{storage.AutomationRunWaiting}, storage.AutomationRunUpdate{Status: storage.AutomationRunTimedOut, Error: reason}); err == nil {
				e.CloseChecks(ctx, *updated, "errored", checkSummary)
				if updated.Action == ActionSteps {
					e.cancelPipelineChildren(ctx, updated.ID, reason)
				}
				e.OnRunFinished(ctx, *updated)
			}
		}
	}
}

func (e *Engine) waitingTimeoutReason(ctx context.Context, run storage.AutomationRun) string {
	if e.isDaemonBackedRun(ctx, run) {
		for _, check := range e.OpenChecks(ctx, run) {
			if check.GetStatus() == "running" {
				return "timed out waiting for CI check to finish"
			}
		}
		return "timed out waiting in runner queue"
	}
	if run.Action == ActionSteps {
		return "timed out waiting for pipeline steps to finish"
	}
	return "timed out waiting for callbacks"
}

// ResolveManual finds a manual-capable automation at the head of ref and
// returns its definition and definition commit id.
//
// With definitionTree set (a changeset patchset's result tree), the
// automation is read from that tree instead, and the returned commit is "".
func (e *Engine) ResolveManual(ctx context.Context, account, triggerID, ref, definitionTree string) (Match, string, error) {
	if ref == "" {
		ref = DefaultRef
	}
	treeID, headCommit := definitionTree, ""
	if treeID == "" {
		var err error
		if treeID, headCommit, err = e.headTree(ctx, ref); err != nil {
			return Match{}, "", err
		}
	}
	matches, problems, err := Resolve(ctx, e.opts.Tree, treeID, Event{Kind: EventManual, Account: account, Ref: ref, Only: triggerID})
	if err != nil {
		return Match{}, "", err
	}
	if len(matches) == 0 {
		for _, problem := range problems {
			return Match{}, "", fmt.Errorf("%w: %s: %s", storage.ErrInvalid, problem.File, problem.Message)
		}
		return Match{}, "", fmt.Errorf("%w: no automation %s at the head of %s", storage.ErrNotFound, triggerID, ref)
	}
	if !contains(matches[0].Automation.On, EventManual) {
		return Match{}, "", fmt.Errorf("%w: automation %s does not listen for manual", storage.ErrInvalid, triggerID)
	}
	if definitionTree != "" {
		matches[0].DefinitionTree = definitionTree
	}
	return matches[0], headCommit, nil
}

// ManualRunCapabilities summarizes the fully resolved privileged execution
// capabilities of an automation (including bound action.uses templates, agent
// actions, daemon containers, and multi-step pipeline steps).
type ManualRunCapabilities struct {
	UsesSecrets    bool
	RevealsSecrets bool
	UsesSelfHosted bool
	UsesAgent      bool
	// UsesAgentWrites reports whether an agent action may mint a write-capable
	// token (any role other than "reader").
	UsesAgentWrites     bool
	UsesDaemonContainer bool
}

// RequiresAdminForPreview reports whether executing this automation from an
// unlanded changeset definition (--from-changeset) requires account-admin
// authority.
func (c ManualRunCapabilities) RequiresAdminForPreview() bool {
	return c.UsesSecrets || c.RevealsSecrets || c.UsesSelfHosted || c.UsesAgent || c.UsesDaemonContainer
}

// EffectiveCapabilities derives the complete effective capability set of auto
// at (headCommit, treeID), resolving any action.uses templates and inspecting
// every step of a multi-step pipeline.
func (e *Engine) EffectiveCapabilities(ctx context.Context, account, headCommit, treeID string, auto Automation, hasChangeset bool) (ManualRunCapabilities, error) {
	var caps ManualRunCapabilities
	if err := e.collectCapabilities(ctx, account, headCommit, treeID, auto, hasChangeset, &caps, 0); err != nil {
		return ManualRunCapabilities{}, err
	}
	return caps, nil
}

func (e *Engine) collectCapabilities(ctx context.Context, account, headCommit, treeID string, auto Automation, hasChangeset bool, caps *ManualRunCapabilities, depth int) error {
	if depth > 4 {
		return fmt.Errorf("%w: template resolution depth exceeded", storage.ErrInvalid)
	}
	if len(auto.Secrets) > 0 || len(auto.SecretBindings) > 0 {
		caps.UsesSecrets = true
	}
	if len(auto.Reveal) > 0 {
		caps.RevealsSecrets = true
	}
	switch auto.Action.Kind {
	case ActionBash:
		if b := auto.Action.Bash; b != nil {
			if b.HasRunsOn() {
				caps.UsesSelfHosted = true
			}
			if b.UsesDaemonContainer() || b.HasContainer() || (hasChangeset && e != nil && e.launcher != nil && !e.HasCloudDispatcher()) {
				caps.UsesDaemonContainer = true
			}
		}
	case ActionAgent:
		caps.UsesAgent = true
		if ag := auto.Action.Agent; ag != nil {
			if ag.HasRunsOn() {
				caps.UsesSelfHosted = true
			}
			if !strings.EqualFold(strings.TrimSpace(ag.Role), "reader") {
				caps.UsesAgentWrites = true
			}
		} else {
			caps.UsesAgentWrites = true
		}
	case ActionUses:
		if uses := auto.Action.Uses; uses != nil {
			if len(uses.RunsOn) > 0 {
				caps.UsesSelfHosted = true
			}
			if uses.Image != "" {
				caps.UsesDaemonContainer = true
			}
			ref, err := ParseUsesRef(uses.Ref)
			if err != nil {
				return err
			}
			loaded, err := ResolveTemplate(ctx, e.opts.Tree, e.templates, account, headCommit, treeID, ref)
			if err != nil {
				return err
			}
			if err := e.collectCapabilities(ctx, account, loaded.CommitID, loaded.RootTreeID, loaded.Automation, hasChangeset, caps, depth+1); err != nil {
				return err
			}
		}
	case ActionSteps:
		for _, step := range auto.Action.Steps {
			stepAuto := Automation{
				Secrets:        step.Secrets,
				SecretBindings: step.SecretBindings,
				Reveal:         step.Reveal,
				Action:         step.Action,
			}
			if err := e.collectCapabilities(ctx, account, headCommit, treeID, stepAuto, hasChangeset, caps, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// ManualRunRequest describes one manual automation invocation to plan and
// authorize against an immutable resolved snapshot.
type ManualRunRequest struct {
	Account                 string
	AutomationID            string
	Ref                     string
	ChangesetID             string
	Changeset               *corev1.Changeset // Optional pre-fetched changeset (avoids TOCTOU re-reads)
	DefinitionFromChangeset bool
	DefinitionTree          string // Optional direct override (used by NewManualRun compatibility wrapper)
	Inputs                  map[string]string
}

// ManualRunPlan is an immutable, single-resolution manual run plan: definition,
// snapshot commit/tree, pinned changeset/patchset, bound template, validated
// inputs, and effective capabilities are resolved once before authorization,
// and EnqueueManualRun enqueues this exact plan without re-resolving.
type ManualRunPlan struct {
	Account            string
	Ref                string
	Match              Match
	HeadCommit         string
	TreeID             string
	Changeset          *corev1.Changeset
	ChangesetID        string
	PatchsetID         string
	CommitID           string
	IsPreview          bool
	PreviewChangesetID string
	PreviewPatchsetID  string
	ResolvedAutomation Automation
	ValidatedInputs    map[string]string
	TemplateID         string
	TemplateFolder     string
	TemplateCommitID   string
	TemplateTreeID     string
	Capabilities       ManualRunCapabilities
	SliceBinding       *CompiledSliceBinding
}

// PrepareManualRun resolves the target changeset/patchset, definition tree,
// templates, inputs, and full effective capabilities exactly once, returning an
// immutable ManualRunPlan ready for authorization and EnqueueManualRun.
func (e *Engine) PrepareManualRun(ctx context.Context, req ManualRunRequest) (*ManualRunPlan, error) {
	account := strings.TrimSpace(req.Account)
	triggerID := strings.TrimSpace(req.AutomationID)
	ref := strings.TrimSpace(req.Ref)
	if ref == "" {
		ref = DefaultRef
	}
	changesetID := strings.TrimSpace(req.ChangesetID)
	cs := req.Changeset
	if cs != nil {
		if changesetID == "" {
			changesetID = strings.TrimSpace(cs.GetId())
		}
	} else if changesetID != "" {
		var err error
		cs, err = e.stores.Changesets.Get(ctx, changesetID)
		if err != nil {
			return nil, err
		}
	}

	var (
		patchsetID         string
		commitID           string
		definitionTree     = strings.TrimSpace(req.DefinitionTree)
		isPreview          = definitionTree != ""
		previewChangesetID string
		previewPatchsetID  string
	)
	if cs != nil {
		if !strings.EqualFold(strings.TrimSpace(cs.GetAuthoringSlice().GetAccount()), account) {
			return nil, fmt.Errorf("%w: changeset %s is not in account %s", storage.ErrInvalid, cs.GetId(), account)
		}
		patchsetID = strings.TrimSpace(cs.GetCurrentPatchsetId())
		commitID = strings.TrimSpace(cs.GetCommitId())
		if req.DefinitionFromChangeset {
			switch cs.GetStatus() {
			case "submitted", "pending_publish", "abandoned":
				return nil, fmt.Errorf("%w: changeset %s is %s; only an open changeset's definitions can be tried", storage.ErrConflict, storage.ShortChangesetID(cs.GetId()), cs.GetStatus())
			}
			if csTargetRef := strings.TrimSpace(cs.GetTargetRef()); csTargetRef != "" && csTargetRef != ref {
				return nil, fmt.Errorf("%w: changeset %s targets %s, not %s", storage.ErrInvalid, storage.ShortChangesetID(cs.GetId()), csTargetRef, ref)
			}
			for _, ps := range cs.GetPatchsets() {
				if ps.GetId() == patchsetID {
					definitionTree = strings.TrimSpace(ps.GetResultTreeId())
					previewPatchsetID = ps.GetId()
					break
				}
			}
			if definitionTree == "" {
				return nil, fmt.Errorf("%w: changeset %s has no result tree for its current patchset", storage.ErrConflict, storage.ShortChangesetID(cs.GetId()))
			}
			isPreview = true
			previewChangesetID = cs.GetId()
		} else if isPreview {
			previewChangesetID = cs.GetId()
			previewPatchsetID = patchsetID
		}
	} else if req.DefinitionFromChangeset {
		return nil, fmt.Errorf("%w: definition_from_changeset needs changeset_id", storage.ErrInvalid)
	}

	match, headCommit, err := e.ResolveManual(ctx, account, triggerID, ref, definitionTree)
	if err != nil {
		return nil, err
	}
	treeID := definitionTree
	if treeID == "" && headCommit != "" {
		if treeID, err = e.stores.Repository.RootTreeForCommit(ctx, headCommit); err != nil {
			return nil, err
		}
	}

	resolvedAuto := match.Automation
	var validatedInputs map[string]string
	templateID, templateFolder, templateCommitID, templateTreeID := "", "", "", ""
	if match.Automation.Action.Kind == ActionUses && match.Automation.Action.Uses != nil {
		callerInputs := cloneStringMap(req.Inputs)
		if len(match.Automation.Inputs) > 0 {
			callerSubset := map[string]string{}
			for k := range match.Automation.Inputs {
				if v, ok := req.Inputs[k]; ok {
					callerSubset[k] = v
				}
			}
			checked, err := ValidateInputs(match.Automation.Inputs, callerSubset)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", storage.ErrInvalid, err)
			}
			if callerInputs == nil {
				callerInputs = map[string]string{}
			}
			for k, v := range checked {
				callerInputs[k] = v
			}
		}
		usesRef, err := ParseUsesRef(match.Automation.Action.Uses.Ref)
		if err != nil {
			return nil, err
		}
		loaded, err := ResolveTemplate(ctx, e.opts.Tree, e.templates, account, headCommit, treeID, usesRef)
		if err != nil {
			return nil, err
		}
		bound, err := BindTemplate(match.Automation, account, loaded, callerInputs, nil)
		if err != nil {
			return nil, err
		}
		resolvedAuto = bound.Automation
		validatedInputs = bound.Inputs
		templateID = bound.TemplateID
		templateFolder = bound.TemplateFolder
		templateCommitID = bound.TemplateCommitID
		templateTreeID = bound.TemplateTreeID
	} else {
		validatedInputs, err = ValidateInputs(match.Automation.Inputs, req.Inputs)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", storage.ErrInvalid, err)
		}
	}

	caps, err := e.EffectiveCapabilities(ctx, account, headCommit, treeID, resolvedAuto, changesetID != "")
	if err != nil {
		return nil, err
	}
	// Preserve caller-declared uses overrides (e.g. runs_on/image) in case
	// template binding normalized them.
	if match.Automation.Action.Kind == ActionUses && match.Automation.Action.Uses != nil {
		if len(match.Automation.Action.Uses.RunsOn) > 0 {
			caps.UsesSelfHosted = true
		}
		if match.Automation.Action.Uses.Image != "" {
			caps.UsesDaemonContainer = true
		}
	}

	var sliceBinding *CompiledSliceBinding
	if strings.TrimSpace(resolvedAuto.Slice) != "" {
		if !e.SliceWorkflowBindingsEnabled() {
			return nil, fmt.Errorf("automation %q declares slice %q, but slice-bound workflows are disabled (GITSLICE_ENABLE_SLICE_WORKFLOW_BINDINGS=0): %w",
				match.ID, resolvedAuto.Slice, storage.ErrConflict)
		}
		pinnedCommit := commitID
		if pinnedCommit == "" {
			pinnedCommit = headCommit
		}
		binding, berr := e.CompileSliceBinding(ctx, account, match.Folder, headCommit, treeID, pinnedCommit, resolvedAuto, changesetID != "")
		if berr != nil {
			return nil, berr
		}
		if gerr := e.CheckSliceBindingGrant(ctx, account, match.ID, match.Folder, binding); gerr != nil {
			return nil, gerr
		}
		sliceBinding = binding
	}

	return &ManualRunPlan{
		Account:            account,
		Ref:                ref,
		Match:              match,
		HeadCommit:         headCommit,
		TreeID:             treeID,
		Changeset:          cs,
		ChangesetID:        changesetID,
		PatchsetID:         patchsetID,
		CommitID:           commitID,
		IsPreview:          isPreview,
		PreviewChangesetID: previewChangesetID,
		PreviewPatchsetID:  previewPatchsetID,
		ResolvedAutomation: resolvedAuto,
		ValidatedInputs:    validatedInputs,
		TemplateID:         templateID,
		TemplateFolder:     templateFolder,
		TemplateCommitID:   templateCommitID,
		TemplateTreeID:     templateTreeID,
		Capabilities:       caps,
		SliceBinding:       sliceBinding,
	}, nil
}

// EnqueueManualRun enqueues the exact previously resolved and authorized
// ManualRunPlan without re-resolving the changeset, patchset, ref head, or
// templates.
func (e *Engine) EnqueueManualRun(ctx context.Context, plan *ManualRunPlan, actor, triggeredBy, triggeredByKind string, envelope []byte) (*storage.AutomationRun, error) {
	if plan == nil {
		return nil, fmt.Errorf("%w: manual run plan is required", storage.ErrInvalid)
	}
	id, err := objectid.RandomID("evt_manual")
	if err != nil {
		return nil, err
	}
	info := &eventInfo{
		account:     plan.Account,
		ref:         plan.Ref,
		changesetID: plan.ChangesetID,
		patchsetID:  plan.PatchsetID,
		commitID:    plan.CommitID,
	}
	// Build the run using the already-bound ResolvedAutomation so newRun does
	// not re-resolve action.uses templates.
	resolvedMatch := plan.Match
	resolvedMatch.Automation = plan.ResolvedAutomation
	run, err := e.newRunWithResolvedTemplate(
		info, resolvedMatch, EventManual, id, plan.HeadCommit, envelope, 0,
		actor, triggeredBy, triggeredByKind, plan.ValidatedInputs,
		plan.TemplateID, plan.TemplateFolder, plan.TemplateCommitID, plan.TemplateTreeID,
		plan.IsPreview, plan.PreviewChangesetID, plan.PreviewPatchsetID,
		plan.SliceBinding,
	)
	if err != nil {
		return nil, err
	}
	created, err := e.stores.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{run})
	if err != nil {
		return nil, err
	}
	if len(created) == 0 {
		return nil, storage.ErrConflict
	}
	e.EnsureProjectedChecks(ctx, created[0])
	e.notifyRunnerJobQueued(ctx, created[0])
	if plan.ResolvedAutomation.Concurrency == ConcurrencyCollapseQueued {
		e.collapseQueued(ctx, plan.Account, plan.Match.ID, created[0].ConcurrencyGroup, created[0].ID)
	}
	return &created[0], nil
}

// NewManualRun queues a run of one automation by hand, at the head of ref,
// optionally about a changeset. With definitionTree set, the automation is
// read from that tree (see ResolveManual).
func (e *Engine) NewManualRun(ctx context.Context, account, triggerID, ref, changesetID, definitionTree string, inputs map[string]string, actor, triggeredBy, triggeredByKind string, envelope []byte) (*storage.AutomationRun, error) {
	plan, err := e.PrepareManualRun(ctx, ManualRunRequest{
		Account:        account,
		AutomationID:   triggerID,
		Ref:            ref,
		ChangesetID:    changesetID,
		DefinitionTree: definitionTree,
		Inputs:         inputs,
	})
	if err != nil {
		return nil, err
	}
	return e.EnqueueManualRun(ctx, plan, actor, triggeredBy, triggeredByKind, envelope)
}

// RerunOptions captures the principal requesting a rerun so audit attribution
// reflects the actual requester rather than the original run's actor.
type RerunOptions struct {
	ActorSubjectID  string
	TriggeredBy     string
	TriggeredByKind string
}

// Rerun queues a finished run's trigger again for the same event, preserving
// the original run's actor when called internally (e.g. flake retry).
func (e *Engine) Rerun(ctx context.Context, run storage.AutomationRun) (*storage.AutomationRun, error) {
	return e.RerunWithActor(ctx, run, RerunOptions{
		TriggeredBy:     run.TriggeredBy,
		TriggeredByKind: run.TriggeredByKind,
	})
}

// RerunWithActor queues a finished run again for the same event, recording
// rerun_of and the actual requesting principal, using a unique rerun event ID
// (no 200-row counter cap), and rejecting detached standalone pipeline-child
// reruns.
func (e *Engine) RerunWithActor(ctx context.Context, run storage.AutomationRun, opts RerunOptions) (*storage.AutomationRun, error) {
	if !storage.AutomationRunFinal(run.Status) {
		return nil, fmt.Errorf("%w: run %s has not finished", storage.ErrConflict, run.ID)
	}
	if strings.TrimSpace(run.ParentRunID) != "" {
		return nil, fmt.Errorf("%w: cannot rerun pipeline step %s independently; rerun parent pipeline run %s instead", storage.ErrInvalid, run.ID, run.ParentRunID)
	}
	if run.Action == "" {
		return nil, fmt.Errorf("%w: run %s is a triggers file that does not parse; fix it and push again", storage.ErrInvalid, run.ID)
	}
	base, _, _ := strings.Cut(run.EventID, ".rerun.")
	if len(base) > 180 {
		sum := sha256.Sum256([]byte(base))
		base = "evt_" + hex.EncodeToString(sum[:16])
	}
	suffix, err := objectid.RandomID("rr")
	if err != nil {
		return nil, err
	}

	var spec RunSpec
	_ = json.Unmarshal(run.Spec, &spec)
	isPreview := IsPreviewRun(run, spec)

	if (strings.TrimSpace(run.TargetSliceID) != "" || spec.SliceBinding != nil || strings.TrimSpace(spec.Automation.Slice) != "") && !e.SliceWorkflowBindingsEnabled() {
		return nil, fmt.Errorf("cannot rerun slice-bound automation %q while slice-bound workflows are disabled (GITSLICE_ENABLE_SLICE_WORKFLOW_BINDINGS=0): %w",
			run.AutomationID, storage.ErrConflict)
	}
	if err := e.ValidateSliceBindingForClaim(ctx, run); err != nil {
		return nil, err
	}
	again := run
	again.ID, again.Status, again.Error, again.Attempt, again.ResponseStatus, again.State = "", storage.AutomationRunQueued, "", 0, 0, nil
	again.DetailsURL = ""
	again.RunnerDaemonID = ""
	again.Outputs = nil
	again.Metrics = nil
	again.ParentRunID, again.StepIndex, again.StepID = "", 0, ""
	again.Deadline, again.LeaseUntil, again.StartedAt, again.FinishedAt = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	again.RerunOf = run.ID
	again.IsPreview = isPreview
	if again.ConfigFile == "" {
		again.ConfigFile = spec.ConfigFile
	}
	if strings.TrimSpace(opts.TriggeredBy) != "" {
		again.TriggeredBy = strings.TrimSpace(opts.TriggeredBy)
	}
	if strings.TrimSpace(opts.TriggeredByKind) != "" {
		again.TriggeredByKind = strings.TrimSpace(opts.TriggeredByKind)
	}
	again.EventID = base + ".rerun." + suffix

	// Update payload sender & rerun_of so downstream scripts observe the actual
	// requesting principal and rerun provenance.
	if len(again.Payload) > 0 {
		payloadMap := map[string]any{}
		if json.Unmarshal(again.Payload, &payloadMap) == nil {
			payloadMap["id"] = again.EventID
			payloadMap["rerun_of"] = run.ID
			if strings.TrimSpace(opts.ActorSubjectID) != "" || strings.TrimSpace(opts.TriggeredBy) != "" {
				sender, _ := payloadMap["sender"].(map[string]any)
				if sender == nil {
					sender = map[string]any{}
				}
				if strings.TrimSpace(opts.TriggeredBy) != "" {
					sender["username"] = strings.TrimSpace(opts.TriggeredBy)
				}
				if strings.TrimSpace(opts.TriggeredByKind) != "" {
					sender["kind"] = strings.TrimSpace(opts.TriggeredByKind)
				}
				if strings.TrimSpace(opts.ActorSubjectID) != "" {
					sender["subject_id"] = strings.TrimSpace(opts.ActorSubjectID)
				}
				payloadMap["sender"] = sender
			}
			if encoded, merr := json.Marshal(payloadMap); merr == nil {
				again.Payload = encoded
			}
		}
	}

	created, err := e.stores.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{again})
	if err != nil {
		return nil, err
	}
	if len(created) == 0 {
		return nil, storage.ErrConflict
	}
	e.EnsureProjectedChecks(ctx, created[0])
	e.notifyRunnerJobQueued(ctx, created[0])
	return &created[0], nil
}
