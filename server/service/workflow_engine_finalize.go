package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
)

// OnRunFinalized runs after any WorkflowRun reaches phase="completed":
// revokes ephemeral BYOA keys, updates check verdicts owned by workflow/step,
// advances multi-step pipelines, schedules bounded retries on transient infra
// errors, emits downstream workflow.completed / check.completed events, and
// dispatches operational inbox notifications.
func (e *WorkflowEngine) OnRunFinalized(ctx context.Context, run storage.WorkflowRunRecord) {
	if e == nil || e.stores.Workflows == nil || run.Phase != "completed" {
		return
	}
	if run.ExecutionTarget == "runner" {
		e.mu.Lock()
		runnerSvc := e.runnerSvc
		e.mu.Unlock()
		if runnerSvc != nil {
			runnerSvc.UntrackRun(run.AssignedRunnerID, run.ID)
		}
	}
	e.revokeEphemeralAgentKeyForRun(ctx, run)
	e.notifyRunUpdated(ctx, run)

	inv, invErr := e.stores.Workflows.GetInvocation(ctx, run.InvocationID)
	var wf workflowspec.CompiledWorkflow
	hasSpec := false
	if invErr == nil {
		// Guard against stale or duplicate finalization callbacks for a root run
		// that was already superseded by a newer attempt or manual rerun.
		if run.IsRoot && inv.CurrentRunID != "" && inv.CurrentRunID != run.ID {
			return
		}
		if rev, rerr := e.stores.Workflows.GetRevision(ctx, inv.RevisionDigest); rerr == nil {
			if json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf) == nil {
				hasSpec = true
			}
		}
	}
	if run.ParentRunID != "" {
		if latest, lerr := e.stores.Workflows.GetRun(ctx, run.ID); lerr == nil && latest.SupersededByRunID != "" {
			return
		}
	}

	// 0. Schedule bounded automatic retry on retryable infra/timeout/network failures
	// before recording terminal check verdicts or finalizing the invocation/pipeline.
	if hasSpec && invErr == nil {
		if retried, superseded := e.tryScheduleAutoRetry(ctx, run, inv, wf); retried || superseded {
			return
		}
	}

	// 1. Update check verdicts for checks owned by this workflow or step (producer_mode=workflow|step).
	if hasSpec && run.SubjectID != "" && invErr == nil && !inv.IsPreview && inv.RequirementSetID != "" {
		e.recordWorkflowCheckEvidence(ctx, run, inv, wf)
	}

	// 2. If this is a child step run, advance or conclude the parent pipeline run.
	if run.ParentRunID != "" && hasSpec {
		e.advancePipelineOnChildComplete(ctx, run, inv, wf)
		return
	}

	// 3. Root run completed: update invocation status & emit operational notification.
	if invErr == nil {
		_ = e.stores.Workflows.UpdateInvocationStatus(ctx, inv.ID, run.Conclusion)
	}
	if e.stores.Notifications != nil {
		notification.NotifyWorkflowRunFinished(ctx, notification.WorkflowNotificationDeps{
			Auth:          e.stores.Auth,
			Slices:        e.stores.Slices,
			Workflows:     e.stores.Workflows,
			Notifications: e.stores.Notifications,
		}, run)
	}

	// 4. Emit downstream workflow.completed event guarded by causal depth / fan-out / monotonic trust (H7, H17).
	if e.opts.EmitEvent != nil && invErr == nil && !inv.IsPreview {
		parentEv, _ := e.stores.Workflows.GetWorkflowEvent(ctx, run.EventID)
		rootEventID := firstNonEmptyString(parentEv.RootEventID, run.EventID)
		fanout, _ := e.stores.Workflows.CountEventsByRoot(ctx, rootEventID)
		if parentEv.CausalDepth+1 <= workflowspec.MaxCausalDepth && fanout+1 <= workflowspec.MaxCausalFanout {
			_ = e.opts.EmitEvent(ctx, storage.Event{
				Kind:           storage.EventWorkflowCompleted,
				AccountID:      run.AccountID,
				ActorSubjectID: workflowActorPrefix + run.ID,
				ChangesetID:    run.ChangesetID,
				PatchsetID:     run.PatchsetID,
				CommitID:       run.CommitID,
				TargetRef:      run.TargetRef,
				SliceID:        run.TargetSliceID,
			})
		}
	}
}

func (e *WorkflowEngine) recordWorkflowCheckEvidence(ctx context.Context, run storage.WorkflowRunRecord, inv storage.WorkflowInvocationRecord, wf workflowspec.CompiledWorkflow) {
	evKind := "platform_execution"
	if run.ExecutionTarget == "runner" {
		evKind = "runner_execution"
	}
	reportedStatus := "failed"
	switch run.Conclusion {
	case "success":
		reportedStatus = "passed"
	case "skipped":
		reportedStatus = "skipped"
	case "canceled":
		reportedStatus = "canceled"
	case "infra_error", "timed_out":
		reportedStatus = "errored"
	}
	var patchset *corev1.Patchset
	if run.ChangesetID != "" && e.stores.Changesets != nil {
		if cs, err := e.stores.Changesets.Get(ctx, run.ChangesetID); err == nil && cs != nil {
			for _, ps := range cs.GetPatchsets() {
				if ps != nil && ps.GetId() == run.PatchsetID {
					patchset = ps
					break
				}
			}
		}
	}

	epoch := run.ExecutionEpoch
	checksToRecord := make([]workflowspec.CompiledCheck, 0, len(wf.Checks))
	seenCheck := map[string]bool{}
	for _, chk := range wf.Checks {
		checksToRecord = append(checksToRecord, chk)
		seenCheck[chk.Key] = true
	}
	// Also include checks synthesized by hot-file merge rules (recheck:/regenerate:)
	// in the active CheckRequirementSet that target this workflow/step.
	if _, reqs, rerr := e.stores.Workflows.GetRequirementSet(ctx, inv.RequirementSetID); rerr == nil {
		for _, req := range reqs {
			if req.ProducerWorkflowID != run.WorkflowID || seenCheck[req.CheckKey] {
				continue
			}
			checksToRecord = append(checksToRecord, workflowspec.CompiledCheck{
				Key:            req.CheckKey,
				ProducerMode:   workflowspec.CheckProducerMode(req.ProducerMode),
				ProducerStepID: req.ProducerStepID,
				Required:       req.Required,
				LocalCI:        workflowspec.LocalCIPolicy(req.LocalCI),
			})
			seenCheck[req.CheckKey] = true
		}
	}
	for _, chk := range checksToRecord {
		if run.IsRoot && chk.ProducerMode != workflowspec.ProducerWorkflow {
			continue
		}
		if !run.IsRoot && (chk.ProducerMode != workflowspec.ProducerStep || chk.ProducerStepID != run.StepKey) {
			continue
		}
		targetReqSetID := e.resolveCheckTargetRequirementSetID(ctx, run, inv, chk.Key)
		fp := ""
		if patchset != nil && reportedStatus == "passed" {
			if computed, ok := workflowspec.ComputeEvidenceFingerprint(buildEvidenceFingerprintInput(wf, chk, patchset)); ok {
				fp = computed
			}
		}
		evID, _ := objectid.RandomID("cev")
		_, err := e.stores.Workflows.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID:                  evID,
			SubjectID:           run.SubjectID,
			RequirementSetID:    targetReqSetID,
			CheckKey:            chk.Key,
			EvidenceKind:        evKind,
			ReportedStatus:      reportedStatus,
			Conclusion:          run.Conclusion,
			Reason:              run.Reason,
			InvocationID:        run.InvocationID,
			RunID:               run.ID,
			ExecutionEpoch:      &epoch,
			Summary:             run.ErrorMessage,
			DetailsURL:          run.DetailsURL,
			EvidenceFingerprint: fp,
		}, false)
		if err == nil && e.opts.Watch != nil && run.ChangesetID != "" {
			e.opts.Watch.NotifyChangeset(ctx, run.ChangesetID, "check.updated")
		}
	}
}

// resolveCheckTargetRequirementSetID returns inv.RequirementSetID, or advances to
// subj.ActiveRequirementSetID when the subject re-evaluated while the run was in
// flight and the active requirement set still expects the exact same producer
// workflow and revision digest for checkKey.
func (e *WorkflowEngine) resolveCheckTargetRequirementSetID(ctx context.Context, run storage.WorkflowRunRecord, inv storage.WorkflowInvocationRecord, checkKey string) string {
	target := inv.RequirementSetID
	if e == nil || e.stores.Workflows == nil || run.SubjectID == "" {
		return target
	}
	subj, err := e.stores.Workflows.GetValidationSubject(ctx, run.SubjectID)
	if err != nil || subj.ActiveRequirementSetID == "" || subj.ActiveRequirementSetID == target {
		return target
	}
	_, activeReqs, err := e.stores.Workflows.GetRequirementSet(ctx, subj.ActiveRequirementSetID)
	if err != nil {
		return target
	}
	for _, req := range activeReqs {
		if req.CheckKey != checkKey || req.ProducerWorkflowID != run.WorkflowID {
			continue
		}
		if req.ProducerRevisionDigest != "" && inv.RevisionDigest != "" && req.ProducerRevisionDigest != inv.RevisionDigest {
			return target
		}
		return subj.ActiveRequirementSetID
	}
	return target
}

func requirementSetsEqual(existingReqs, candidateReqs []storage.CheckRequirementRecord) bool {
	if len(existingReqs) != len(candidateReqs) {
		return false
	}
	byKey := make(map[string]storage.CheckRequirementRecord, len(candidateReqs))
	for _, r := range candidateReqs {
		byKey[r.CheckKey] = r
	}
	for _, existing := range existingReqs {
		want, ok := byKey[existing.CheckKey]
		if !ok {
			return false
		}
		if existing.ProducerWorkflowID != want.ProducerWorkflowID ||
			existing.ProducerRevisionDigest != want.ProducerRevisionDigest ||
			existing.ProducerMode != want.ProducerMode ||
			existing.ProducerStepID != want.ProducerStepID ||
			existing.Required != want.Required ||
			existing.LocalCI != want.LocalCI ||
			existing.Applicability != want.Applicability ||
			existing.ApplicabilityReason != want.ApplicabilityReason {
			return false
		}
	}
	return true
}

func (e *WorkflowEngine) advancePipelineOnChildComplete(ctx context.Context, child storage.WorkflowRunRecord, inv storage.WorkflowInvocationRecord, wf workflowspec.CompiledWorkflow) {
	parent, err := e.stores.Workflows.GetRun(ctx, child.ParentRunID)
	if err != nil || parent.Phase == "completed" {
		return
	}
	curStepIdx := child.StepIndex
	stepFailed := child.Conclusion != "success" && child.Conclusion != "skipped"
	continueOnErr := curStepIdx >= 0 && curStepIdx < len(wf.Steps) && wf.Steps[curStepIdx].ContinueOnError

	if stepFailed && !continueOnErr {
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, parent.ID, parent.ExecutionEpoch, child.Conclusion, "step_failed:"+child.StepKey, child.ExitCode)
		if done, gerr := e.stores.Workflows.GetRun(ctx, parent.ID); gerr == nil {
			e.OnRunFinalized(ctx, done)
		}
		return
	}
	nextIdx := curStepIdx + 1
	if nextIdx < len(wf.Steps) {
		_ = e.launchPipelineStep(ctx, parent, inv, wf, nextIdx)
		return
	}
	// All steps finished!
	finalConclusion := "success"
	children, _ := e.stores.Workflows.ListChildRuns(ctx, parent.ID)
	for _, ch := range children {
		if ch.SupersededByRunID != "" {
			continue
		}
		if ch.Conclusion != "success" && ch.Conclusion != "skipped" {
			finalConclusion = ch.Conclusion
			break
		}
	}
	_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, parent.ID, parent.ExecutionEpoch, finalConclusion, "", nil)
	if done, gerr := e.stores.Workflows.GetRun(ctx, parent.ID); gerr == nil {
		e.OnRunFinalized(ctx, done)
	}
}

func (e *WorkflowEngine) revokeEphemeralAgentKeyForRun(ctx context.Context, run storage.WorkflowRunRecord) {
	if e == nil || e.stores.Auth == nil || strings.TrimSpace(run.StateJSON) == "" {
		return
	}
	var st struct {
		EphemeralKeyID          string `json:"ephemeral_key_id"`
		EphemeralActorSubjectID string `json:"ephemeral_actor_subject_id"`
		EphemeralAgentAccount   string `json:"ephemeral_agent_account"`
	}
	if json.Unmarshal([]byte(run.StateJSON), &st) != nil || strings.TrimSpace(st.EphemeralKeyID) == "" {
		return
	}
	// Revoke with a clean server context so an incoming runner API key principal
	// on Connect never blocks server-side revocation of the ephemeral agent key.
	rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := e.stores.Auth.RevokeAPIKey(rctx, st.EphemeralActorSubjectID, st.EphemeralAgentAccount, st.EphemeralKeyID); err != nil {
		// Backward compatibility for runs persisted with a human personal account
		// slug in ephemeral_agent_account before runner.go cleared it.
		if st.EphemeralAgentAccount != "" {
			if _, ferr := e.stores.Auth.RevokeAPIKey(rctx, st.EphemeralActorSubjectID, "", st.EphemeralKeyID); ferr == nil {
				return
			}
		}
		slog.Warn("revoke ephemeral agent API key failed", "run_id", run.ID, "key_id", st.EphemeralKeyID, "error", err)
	}
}

func (e *WorkflowEngine) notifyRunUpdated(ctx context.Context, run storage.WorkflowRunRecord) {
	if e == nil {
		return
	}
	e.mu.RLock()
	w := e.opts.Watch
	e.mu.RUnlock()
	if w != nil {
		w.NotifyWorkflowRun(ctx, run)
	}
}

func (e *WorkflowEngine) notifyRunCanceled(ctx context.Context, account, runID, reason string) {
	if e == nil {
		return
	}
	e.mu.RLock()
	rsvc := e.runnerSvc
	e.mu.RUnlock()
	if rsvc != nil {
		rsvc.NotifyCancelWorkflowRun(ctx, account, runID, 0, reason)
	}
}

// CancelOpenRunsForChangeset cancels all non-terminal workflow runs for
// changesetID belonging to patchsets other than currentPatchsetID (or all
// patchsets when currentPatchsetID is empty), immediately notifies connected
// runners so they stop executing obsolete checks, revokes ephemeral BYOA agent
// keys, and emits run-updated notifications.
func (e *WorkflowEngine) CancelOpenRunsForChangeset(ctx context.Context, account, changesetID, currentPatchsetID, reason string) []string {
	if e == nil || e.stores.Workflows == nil || strings.TrimSpace(changesetID) == "" {
		return nil
	}
	canceledIDs, err := e.stores.Workflows.CancelOpenRunsForChangesetBeforePatchset(ctx, changesetID, currentPatchsetID)
	if err != nil || len(canceledIDs) == 0 {
		return nil
	}
	if strings.TrimSpace(reason) == "" {
		reason = "superseded"
	}
	for _, rid := range canceledIDs {
		runAccount := account
		if canceledRun, gerr := e.stores.Workflows.GetRun(ctx, rid); gerr == nil {
			if strings.TrimSpace(runAccount) == "" {
				runAccount = canceledRun.AccountID
			}
			e.notifyRunCanceled(ctx, runAccount, rid, reason)
			e.revokeEphemeralAgentKeyForRun(ctx, canceledRun)
			e.notifyRunUpdated(ctx, canceledRun)
		} else {
			e.notifyRunCanceled(ctx, runAccount, rid, reason)
		}
	}
	return canceledIDs
}

func (e *WorkflowEngine) tryScheduleAutoRetry(ctx context.Context, run storage.WorkflowRunRecord, inv storage.WorkflowInvocationRecord, wf workflowspec.CompiledWorkflow) (retried bool, superseded bool) {
	if run.SupersededByRunID != "" {
		return false, true
	}
	// Never waste capacity retrying obsolete validation subjects or closed/superseded patchsets.
	if run.SubjectID != "" {
		if subj, serr := e.stores.Workflows.GetValidationSubject(ctx, run.SubjectID); serr == nil && subj.Status != "" && subj.Status != "active" {
			return false, false
		}
		if run.ChangesetID != "" && run.PatchsetID != "" && e.stores.Changesets != nil {
			if cs, cerr := e.stores.Changesets.Get(ctx, run.ChangesetID); cerr == nil && cs != nil {
				if cs.GetStatus() != "draft" {
					return false, false
				}
				if curPS := cs.GetCurrentPatchsetId(); curPS != "" && curPS != run.PatchsetID {
					return false, false
				}
			}
		}
	}

	if run.ParentRunID != "" {
		step, ok := compiledStepForRun(wf, run)
		if !ok {
			return false, false
		}
		if step.Retry.MaxAttempts <= 1 || run.Attempt >= step.Retry.MaxAttempts || inv.AttemptsUsed >= inv.MaxAttempts {
			return false, false
		}
		if !shouldAutoRetryRun(step.Retry, run) {
			return false, false
		}
		nextChild := e.buildRetryRunRecord(run, wf, step.ID)
		created, err := e.stores.Workflows.RetryChildStep(ctx, run.InvocationID, run.ParentRunID, run.ID, nextChild, step.Retry.MaxAttempts)
		if err != nil {
			if errors.Is(err, storage.ErrConflict) || errors.Is(err, storage.ErrStaleEpoch) {
				return false, true
			}
			if !errors.Is(err, storage.ErrRetryBudgetSpent) {
				slog.WarnContext(ctx, "auto-retry child step failed", "run_id", run.ID, "parent_run_id", run.ParentRunID, "step", run.StepKey, "error", err)
			}
			return false, false
		}
		e.scheduleRetryDispatch(ctx, created)
		return true, false
	}

	if inv.MaxAttempts <= 1 || inv.AttemptsUsed >= inv.MaxAttempts {
		return false, false
	}
	if !shouldAutoRetryRun(wf.Retry, run) {
		return false, false
	}
	nextRun := e.buildRetryRunRecord(run, wf, "")
	nextRun.RootRunID = nextRun.ID
	created, err := e.stores.Workflows.ReplaceRootRun(ctx, run.InvocationID, run.ID, nextRun, false)
	if err != nil {
		if errors.Is(err, storage.ErrConflict) {
			return false, true
		}
		if !errors.Is(err, storage.ErrRetryBudgetSpent) {
			slog.WarnContext(ctx, "auto-retry root run failed", "run_id", run.ID, "invocation_id", run.InvocationID, "error", err)
		}
		return false, false
	}
	e.scheduleRetryDispatch(ctx, created)
	return true, false
}

func compiledStepForRun(wf workflowspec.CompiledWorkflow, run storage.WorkflowRunRecord) (workflowspec.CompiledStep, bool) {
	if run.StepIndex >= 0 && run.StepIndex < len(wf.Steps) {
		st := wf.Steps[run.StepIndex]
		if run.StepKey == "" || st.ID == run.StepKey {
			return st, true
		}
	}
	for _, st := range wf.Steps {
		if st.ID == run.StepKey {
			return st, true
		}
	}
	return workflowspec.CompiledStep{}, false
}

// effectiveWorkflowForRun projects the compiled step's execution fields onto a
// shallow copy of wf when run is a child step of a multi-step pipeline so runner
// routing, assignment building, token minting, and HTTP archive/cache endpoints
// execute each step with its own runs_on, bash/agent/http config, services,
// caches, egress, timeout, and secrets.
func effectiveWorkflowForRun(wf workflowspec.CompiledWorkflow, run storage.WorkflowRunRecord) workflowspec.CompiledWorkflow {
	if run.IsRoot || len(wf.Steps) == 0 {
		return wf
	}
	step, ok := compiledStepForRun(wf, run)
	if !ok {
		return wf
	}
	eff := wf
	eff.ExecutorKind = step.ExecutorKind
	eff.Bash = step.Bash
	eff.Worker = step.Worker
	eff.HTTP = step.HTTP
	eff.Agent = step.Agent
	eff.Uses = step.Uses
	eff.RunsOn = step.RunsOn
	if step.TimeoutMS > 0 {
		eff.TimeoutMS = step.TimeoutMS
	}
	if step.Egress != "" {
		eff.Egress = step.Egress
	}
	eff.Network = step.Network
	eff.Secrets = step.Secrets
	eff.Reveal = step.Reveal
	eff.Capabilities = step.Capabilities
	return eff
}

func (e *WorkflowEngine) buildRetryRunRecord(run storage.WorkflowRunRecord, wf workflowspec.CompiledWorkflow, stepKey string) storage.WorkflowRunRecord {
	nextID, _ := objectid.RandomID("wrun")
	now := time.Now().UTC()
	backoff := e.retryBackoff(run.Attempt)
	var nextAttemptAt *time.Time
	deadlineBase := now
	if backoff > 0 {
		t := now.Add(backoff)
		nextAttemptAt = &t
		deadlineBase = t
	}
	deadline := queuedRunDeadline(deadlineBase, workflowRunExecutionTimeout(wf, stepKey))

	next := run
	next.ID = nextID
	next.Attempt = run.Attempt + 1
	next.ExecutionEpoch = 1
	next.RerunOf = run.ID
	next.SupersededByRunID = ""
	next.Phase = "queued"
	next.WaitingReason = "none"
	next.Conclusion = "none"
	next.Reason = "none"
	next.ErrorMessage = ""
	next.ResponseStatus = 0
	next.QueueReason = ""
	next.AssignedRunnerID = ""
	next.StateJSON = ""
	next.CallbackTokenHash = ""
	next.ExitCode = nil
	next.MetricsJSON = "{}"
	next.DetailsURL = ""
	next.LogObjectKey = ""
	next.LogArchivedSeq = 0
	next.MinRetainedSeq = 0
	next.NextAttemptAt = nextAttemptAt
	next.Deadline = &deadline
	next.StartedAt = nil
	next.FinishedAt = nil
	next.CreatedAt = now
	next.UpdatedAt = now
	return next
}

func (e *WorkflowEngine) scheduleRetryDispatch(ctx context.Context, created storage.WorkflowRunRecord) {
	e.notifyRunUpdated(ctx, created)
	if e.opts.Watch != nil && created.ChangesetID != "" {
		e.opts.Watch.NotifyChangeset(ctx, created.ChangesetID, "check.updated")
	}
	if created.NextAttemptAt != nil && created.NextAttemptAt.After(time.Now().UTC()) {
		wakeAt := created.NextAttemptAt.UTC()
		pendingSeq, _ := e.preArmAlarm(ctx, wakeAt)
		e.resolveAlarm(ctx, pendingSeq, true, wakeAt)
		wait := time.Until(wakeAt) + 5*time.Millisecond
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		time.AfterFunc(wait, func() {
			if e == nil || e.stores.Workflows == nil {
				return
			}
			dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			fresh, gerr := e.stores.Workflows.GetRun(dctx, created.ID)
			if gerr != nil || fresh.Phase != "queued" || fresh.SupersededByRunID != "" {
				return
			}
			if err := e.DispatchRun(dctx, fresh); err != nil {
				slog.WarnContext(dctx, "dispatch auto-retry workflow run failed", "run_id", fresh.ID, "workflow_id", fresh.WorkflowID, "attempt", fresh.Attempt, "error", err)
			}
		})
		return
	}
	go func(r storage.WorkflowRunRecord) {
		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := e.DispatchRun(dctx, r); err != nil {
			slog.WarnContext(dctx, "dispatch auto-retry workflow run failed", "run_id", r.ID, "workflow_id", r.WorkflowID, "attempt", r.Attempt, "error", err)
		}
	}(created)
}

func shouldAutoRetryRun(policy workflowspec.RetrySpec, run storage.WorkflowRunRecord) bool {
	if policy.MaxAttempts <= 1 || run.SupersededByRunID != "" {
		return false
	}
	conclusion := strings.ToLower(strings.TrimSpace(run.Conclusion))
	reason := strings.ToLower(strings.TrimSpace(run.Reason))
	if conclusion != "infra_error" && conclusion != "timed_out" {
		return false
	}
	if conclusion == "infra_error" && isNonRetryableInfraReason(reason) {
		return false
	}
	conditions := policy.On
	if len(conditions) == 0 {
		conditions = []string{"infra"}
	}
	for _, cond := range conditions {
		switch strings.ToLower(strings.TrimSpace(cond)) {
		case "infra":
			if conclusion == "infra_error" {
				return true
			}
		case "timeout":
			if conclusion == "timed_out" {
				return true
			}
		case "network":
			if conclusion == "infra_error" && isNetworkInfraReason(reason) {
				return true
			}
		}
	}
	return false
}

func isNonRetryableInfraReason(reason string) bool {
	switch reason {
	case "config_error",
		"hosted_unavailable",
		"assignment_error",
		"invalid_working_dir",
		"invalid_build_context",
		"missing_agent_spec",
		"grant_required",
		"superseded",
		"canceled_by_user",
		"user_canceled":
		return true
	default:
		return false
	}
}

func isNetworkInfraReason(reason string) bool {
	switch reason {
	case "checkout_error", "dial_error", "http_error", "network_error", "connection_reset":
		return true
	default:
		return strings.Contains(reason, "network") ||
			strings.Contains(reason, "http") ||
			strings.Contains(reason, "dial") ||
			strings.Contains(reason, "checkout")
	}
}
