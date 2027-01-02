package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
)

// DispatchRun delivers a queued WorkflowRun to its designated execution_target:
// hosted (Cloudflare workflow-dispatch), runner (unified RunnerService push / Doorbell),
// or server (outbound HTTP / multi-step pipeline coordinator).
func (e *WorkflowEngine) DispatchRun(ctx context.Context, run storage.WorkflowRunRecord) error {
	if e == nil || e.stores.Workflows == nil || run.Phase != "queued" || run.SupersededByRunID != "" {
		return nil
	}
	if run.NextAttemptAt != nil && run.NextAttemptAt.After(time.Now().UTC()) {
		return nil
	}
	switch run.ExecutionTarget {
	case "hosted":
		return e.dispatchHostedRun(ctx, run)
	case "runner":
		return e.dispatchRunnerRun(ctx, run)
	case "server":
		return e.dispatchServerRun(ctx, run)
	default:
		return nil
	}
}

func (e *WorkflowEngine) dispatchHostedRun(ctx context.Context, run storage.WorkflowRunRecord) error {
	if !e.HasHostedDispatcher() {
		now := time.Now().UTC()
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, run.ID, run.ExecutionEpoch, "infra_error", "hosted_unavailable", nil)
		_ = now
		if updated, err := e.stores.Workflows.GetRun(ctx, run.ID); err == nil {
			e.OnRunFinalized(ctx, updated)
		}
		return workflows.ErrHostedUnavailable
	}
	body, err := json.Marshal(map[string]any{
		"run_id":  run.ID,
		"attempt": run.Attempt,
		"action":  run.Action,
		"account": run.AccountID,
		"ts":      time.Now().Unix(),
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.opts.DispatchURL+"/run", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gitslice-Dispatch-Signature", signDispatchHMAC(e.opts.DispatchSecret, body))
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("hosted dispatch returned %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// DispatchCallback forwards an incoming verified async HTTP callback to the hosted dispatcher.
func (e *WorkflowEngine) DispatchCallback(ctx context.Context, run storage.WorkflowRunRecord, callbackToken string, rawBody []byte, headers map[string]string) error {
	if !e.HasHostedDispatcher() {
		return workflows.ErrHostedUnavailable
	}
	payload := map[string]any{
		"run_id":         run.ID,
		"callback_token": callbackToken,
		"body":           string(rawBody),
		"headers":        headers,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.opts.DispatchURL+"/callback", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gitslice-Dispatch-Signature", signDispatchHMAC(e.opts.DispatchSecret, body))
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("hosted callback dispatch returned %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func signDispatchHMAC(secret string, body []byte) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte("dispatch"))
	h.Write([]byte{0})
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

func (e *WorkflowEngine) dispatchRunnerRun(ctx context.Context, run storage.WorkflowRunRecord) error {
	e.mu.RLock()
	rsvc := e.runnerSvc
	e.mu.RUnlock()
	if rsvc == nil {
		return nil
	}
	rsvc.NotifyWorkflowRunReady(ctx, run)
	return nil
}

func (e *WorkflowEngine) dispatchServerRun(ctx context.Context, run storage.WorkflowRunRecord) error {
	inv, err := e.stores.Workflows.GetInvocation(ctx, run.InvocationID)
	if err != nil {
		return err
	}
	rev, err := e.stores.Workflows.GetRevision(ctx, inv.RevisionDigest)
	if err != nil {
		return err
	}
	var wf workflowspec.CompiledWorkflow
	if err := json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf); err != nil {
		return err
	}
	switch wf.ExecutorKind {
	case workflowspec.ExecutorSteps:
		return e.startPipelineSteps(ctx, run, inv, wf)
	case workflowspec.ExecutorHTTP:
		return e.executeHTTPWorkflow(ctx, run, inv, wf)
	default:
		return nil
	}
}

func (e *WorkflowEngine) startPipelineSteps(ctx context.Context, parent storage.WorkflowRunRecord, inv storage.WorkflowInvocationRecord, wf workflowspec.CompiledWorkflow) error {
	leaseID, _ := objectid.RandomID("wls")
	execTimeout := workflowRunExecutionTimeout(wf, "")
	leaseTTL := execTimeout + time.Minute
	if leaseTTL < defaultHostedLeaseTTL {
		leaseTTL = defaultHostedLeaseTTL
	}
	wakeAt := time.Now().UTC().Add(leaseTTL)
	pendingSeq, _ := e.preArmAlarm(ctx, wakeAt)
	started, _, err := e.stores.Workflows.StartHostedRun(ctx, parent.ID, leaseID, pendingSeq, leaseTTL)
	e.resolveAlarm(ctx, pendingSeq, err == nil, wakeAt)
	if err != nil {
		return err
	}
	startedAt := time.Now().UTC()
	if started.StartedAt != nil && !started.StartedAt.IsZero() {
		startedAt = started.StartedAt.UTC()
	}
	execDeadline := startedAt.Add(execTimeout)
	started.Deadline = &execDeadline
	if len(wf.Steps) == 0 {
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, started.ID, started.ExecutionEpoch, "success", "", nil)
		if done, gerr := e.stores.Workflows.GetRun(ctx, started.ID); gerr == nil {
			e.OnRunFinalized(ctx, done)
		}
		return nil
	}
	_ = e.stores.Workflows.SetRunWaitingForSteps(ctx, started.ID, started.ExecutionEpoch, started.Deadline)
	return e.launchPipelineStep(ctx, started, inv, wf, 0)
}

func (e *WorkflowEngine) launchPipelineStep(ctx context.Context, parent storage.WorkflowRunRecord, inv storage.WorkflowInvocationRecord, wf workflowspec.CompiledWorkflow, idx int) error {
	if idx < 0 || idx >= len(wf.Steps) {
		return nil
	}
	step := wf.Steps[idx]
	execTarget, trustClass, placeErr := workflows.ResolveExecutionTarget(step.ExecutorKind, step.RunsOn, e.HasHostedDispatcher())
	childID, _ := objectid.RandomID("wrun")
	now := time.Now().UTC()
	timeoutDur := workflowRunExecutionTimeout(wf, step.ID)
	deadline := queuedRunDeadline(now, timeoutDur)
	child := storage.WorkflowRunRecord{
		ID:                   childID,
		AccountID:            parent.AccountID,
		WorkflowID:           parent.WorkflowID,
		InvocationID:         parent.InvocationID,
		ParentRunID:          parent.ID,
		ParentScopeID:        parent.ID,
		RootRunID:            firstNonEmptyString(parent.RootRunID, parent.ID),
		ScopeKey:             "step:" + step.ID,
		StepKey:              step.ID,
		StepIndex:            idx,
		IsRoot:               false,
		Attempt:              1,
		ExecutionEpoch:       1,
		Folder:               parent.Folder,
		Action:               string(step.ExecutorKind),
		EventID:              parent.EventID,
		EventKind:            parent.EventKind,
		ChangesetID:          parent.ChangesetID,
		PatchsetID:           parent.PatchsetID,
		SubjectID:            parent.SubjectID,
		CommitID:             parent.CommitID,
		TargetRef:            parent.TargetRef,
		DefinitionCommitID:   parent.DefinitionCommitID,
		ConfigFile:           parent.ConfigFile,
		TriggeredBy:          parent.TriggeredBy,
		TriggeredByKind:      parent.TriggeredByKind,
		InputsJSON:           parent.InputsJSON,
		Phase:                "queued",
		Conclusion:           "none",
		ExecutionTarget:      execTarget,
		TrustClass:           string(trustClass),
		TargetSliceID:        parent.TargetSliceID,
		TargetSliceHandle:    parent.TargetSliceHandle,
		TargetSliceVersion:   parent.TargetSliceVersion,
		CheckoutPrefixesJSON: parent.CheckoutPrefixesJSON,
		CheckoutScopeHash:    parent.CheckoutScopeHash,
		AuthorityDigest:      parent.AuthorityDigest,
		PinnedCommitID:       parent.PinnedCommitID,
		Deadline:             &deadline,
		CreatedAt:            now,
	}
	if placeErr != nil {
		child.Phase = "completed"
		child.Conclusion = "infra_error"
		child.Reason = "hosted_unavailable"
		child.ErrorMessage = placeErr.Error()
		child.FinishedAt = &now
	}
	if err := e.stores.Workflows.CreateChildRun(ctx, parent.ID, child); err != nil {
		return err
	}
	e.notifyRunUpdated(ctx, child)
	if child.Phase == "completed" {
		e.OnRunFinalized(ctx, child)
		return nil
	}
	return e.DispatchRun(ctx, child)
}

func (e *WorkflowEngine) executeHTTPWorkflow(ctx context.Context, run storage.WorkflowRunRecord, _ storage.WorkflowInvocationRecord, wf workflowspec.CompiledWorkflow) error {
	if wf.HTTP == nil {
		return nil
	}
	leaseID, _ := objectid.RandomID("wls")
	wakeAt := time.Now().UTC().Add(5 * time.Minute)
	pendingSeq, _ := e.preArmAlarm(ctx, wakeAt)
	started, _, err := e.stores.Workflows.StartHostedRun(ctx, run.ID, leaseID, pendingSeq, 5*time.Minute)
	e.resolveAlarm(ctx, pendingSeq, err == nil, wakeAt)
	if err != nil {
		return err
	}
	startedAt := time.Now().UTC()
	if started.StartedAt != nil && !started.StartedAt.IsZero() {
		startedAt = started.StartedAt.UTC()
	}
	execDeadline := startedAt.Add(workflowRunExecutionTimeout(wf, started.StepKey))
	if derr := e.stores.Workflows.SetRunDeadline(ctx, started.ID, started.ExecutionEpoch, &execDeadline); derr == nil {
		started.Deadline = &execDeadline
	}

	ev, _ := e.stores.Workflows.GetWorkflowEvent(ctx, started.EventID)
	payload := []byte(ev.PayloadJSON)
	if len(payload) == 0 {
		payload = []byte("{}")
	}

	client := e.httpClient
	if !e.opts.AllowPrivateTargets {
		client = e.opts.OutboundPolicy.NewClient()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, wf.HTTP.URL, bytes.NewReader(payload))
	if err != nil {
		_ = e.stores.Workflows.SetRunFailureDetails(ctx, started.ID, started.ExecutionEpoch, err.Error(), 0, "")
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, started.ID, started.ExecutionEpoch, "failure", "invalid_url", nil)
		if done, gerr := e.stores.Workflows.GetRun(ctx, started.ID); gerr == nil {
			e.OnRunFinalized(ctx, done)
		}
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gitslice-Workflow-Run-ID", started.ID)
	for k, v := range wf.HTTP.Headers {
		req.Header.Set(k, v)
	}

	if wf.HTTP.WaitForCallback {
		nonce, _ := objectid.RandomID("cbn")
		rawToken, tokenHash := workflows.MintCallbackTokenHash(e.TokenKey(), started.ID, started.ExecutionEpoch, nonce)
		_ = e.stores.Workflows.SetRunCallbackTokenHash(ctx, started.ID, started.ExecutionEpoch, tokenHash)
		if base := e.CallbackBaseURL(); base != "" {
			req.Header.Set("X-Gitslice-Callback-URL", fmt.Sprintf("%s/v1/runs/callback/%s/%s", base, started.ID, rawToken))
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		_ = e.stores.Workflows.SetRunFailureDetails(ctx, started.ID, started.ExecutionEpoch, err.Error(), 0, "")
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, started.ID, started.ExecutionEpoch, "infra_error", "http_error", nil)
		if done, gerr := e.stores.Workflows.GetRun(ctx, started.ID); gerr == nil {
			e.OnRunFinalized(ctx, done)
		}
		return nil
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if wf.HTTP.WaitForCallback {
			cbDeadline := time.Now().UTC().Add(defaultCallbackTimeout)
			_ = e.stores.Workflows.ReleaseLeaseForCallback(ctx, started.ID, started.ExecutionEpoch, cbDeadline)
			if updated, gerr := e.stores.Workflows.GetRun(ctx, started.ID); gerr == nil {
				e.notifyRunUpdated(ctx, updated)
			}
			return nil
		}
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, started.ID, started.ExecutionEpoch, "success", "", nil)
	} else {
		_ = e.stores.Workflows.SetRunFailureDetails(ctx, started.ID, started.ExecutionEpoch, fmt.Sprintf("HTTP %d", resp.StatusCode), resp.StatusCode, "")
		_, _ = e.stores.Workflows.FinishRunAndPromoteStaged(ctx, started.ID, started.ExecutionEpoch, "failure", "http_status", nil)
	}
	if done, gerr := e.stores.Workflows.GetRun(ctx, started.ID); gerr == nil {
		e.OnRunFinalized(ctx, done)
	}
	return nil
}
