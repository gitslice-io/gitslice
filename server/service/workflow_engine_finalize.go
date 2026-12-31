package service

import (
	"context"
	"encoding/json"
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
		if rev, rerr := e.stores.Workflows.GetRevision(ctx, inv.RevisionDigest); rerr == nil {
			if json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf) == nil {
				hasSpec = true
			}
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
