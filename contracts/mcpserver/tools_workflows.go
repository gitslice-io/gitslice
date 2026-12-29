package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	mcpMaxRunLogBytes = 64 << 10
	mcpMaxRunLogLines = 500
	mcpMaxInputLen    = 4096
)

var mcpSecretRedactionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`gs-secret:v1:[A-Za-z0-9_-]+`),
	regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bsk-(?:proj-|ant-|live-|test-)?[A-Za-z0-9_-]{20,}\b`),
	regexp.MustCompile(`\bgswr_[A-Za-z0-9_.-]{8,}\b`),
	regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{8,}`),
}

func redactMCPLogChunk(s string) string {
	out := s
	for _, pat := range mcpSecretRedactionPatterns {
		out = pat.ReplaceAllString(out, "[REDACTED]")
	}
	return out
}

func (b *Backend) requireWorkflows() (WorkflowClient, error) {
	wf := b.workflows()
	if wf == nil {
		return nil, newUserError("workflows_unavailable", "workflow tools are not configured on this MCP server", "")
	}
	return wf, nil
}

func (b *Backend) listWorkflows(ctx context.Context, raw json.RawMessage) (any, error) {
	wf, err := b.requireWorkflows()
	if err != nil {
		return nil, err
	}
	var args struct {
		Account         string `json:"account"`
		Slice           string `json:"slice"`
		Path            string `json:"path"`
		Scope           string `json:"scope"`
		Trigger         string `json:"trigger"`
		Query           string `json:"query"`
		IncludeDisabled bool   `json:"include_disabled"`
		Limit           int32  `json:"limit"`
		Cursor          string `json:"cursor"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	acct := strings.TrimSpace(args.Account)
	sliceArg := strings.TrimSpace(args.Slice)
	if acct == "" && sliceArg == "" && strings.TrimSpace(args.Path) == "" && b.deps.DefaultSlice != "" {
		sliceArg = b.deps.DefaultSlice
	}
	if acct == "" && sliceArg != "" {
		if a, _, ok := strings.Cut(sliceArg, "/"); ok {
			acct = a
		}
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	resp, err := wf.ListWorkflows(b.ctx(ctx), &corev1.ListWorkflowsRequest{
		Account:         acct,
		Slice:           sliceArg,
		Path:            strings.TrimSpace(args.Path),
		Scope:           strings.TrimSpace(args.Scope),
		Trigger:         strings.TrimSpace(args.Trigger),
		Query:           strings.TrimSpace(args.Query),
		IncludeDisabled: args.IncludeDisabled,
		PageSize:        limit,
		Cursor:          strings.TrimSpace(args.Cursor),
	})
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(resp.GetWorkflows()))
	for _, def := range resp.GetWorkflows() {
		if def == nil {
			continue
		}
		item := map[string]any{
			"id":               def.GetId(),
			"name":             def.GetName(),
			"folder":           def.GetFolder(),
			"description":      def.GetDescription(),
			"action":           def.GetAction(),
			"on":               def.GetOn(),
			"enabled":          def.GetEnabled(),
			"required":         def.GetRequired(),
			"execution_target": def.GetExecutionTarget(),
			"has_inputs":       def.GetHasInputs(),
			"authz_tier":       def.GetAuthzTier(),
		}
		if def.GetManual() != nil {
			item["require_human"] = def.GetManual().GetRequireHuman()
			if def.GetManual().GetConfirm() != "" {
				item["confirm"] = def.GetManual().GetConfirm()
			}
		}
		if aa := def.GetAllowedActions(); aa != nil {
			item["allowed_actions"] = map[string]any{
				"trigger": aa.GetTrigger(),
				"rerun":   aa.GetRerun(),
				"cancel":  aa.GetCancel(),
			}
		}
		items = append(items, item)
	}
	out := map[string]any{
		"workflows": items,
		"commit_id": resp.GetCommitId(),
	}
	if resp.GetNextCursor() != "" {
		out["next_cursor"] = resp.GetNextCursor()
	}
	return out, nil
}

func (b *Backend) listRuns(ctx context.Context, raw json.RawMessage) (any, error) {
	wf, err := b.requireWorkflows()
	if err != nil {
		return nil, err
	}
	var args struct {
		Account     string `json:"account"`
		WorkflowID  string `json:"workflow_id"`
		ChangesetID string `json:"changeset"`
		PatchsetID  string `json:"patchset_id"`
		ParentRunID string `json:"parent_run_id"`
		Phase       string `json:"phase"`
		Conclusion  string `json:"conclusion"`
		Limit       int32  `json:"limit"`
		Cursor      string `json:"cursor"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 30
	}
	if limit > 100 {
		limit = 100
	}
	resp, err := wf.ListRuns(b.ctx(ctx), &corev1.ListRunsRequest{
		Account:     strings.TrimSpace(args.Account),
		WorkflowId:  strings.TrimSpace(args.WorkflowID),
		ChangesetId: strings.TrimSpace(args.ChangesetID),
		PatchsetId:  strings.TrimSpace(args.PatchsetID),
		ParentRunId: strings.TrimSpace(args.ParentRunID),
		Phase:       strings.TrimSpace(args.Phase),
		Conclusion:  strings.TrimSpace(args.Conclusion),
		Limit:       limit,
		Cursor:      strings.TrimSpace(args.Cursor),
	})
	if err != nil {
		return nil, err
	}
	runs := make([]map[string]any, 0, len(resp.GetRuns()))
	for _, r := range resp.GetRuns() {
		runs = append(runs, formatWorkflowRun(r))
	}
	out := map[string]any{"runs": runs}
	if resp.GetNextCursor() != "" {
		out["next_cursor"] = resp.GetNextCursor()
	}
	return out, nil
}

func (b *Backend) getRun(ctx context.Context, raw json.RawMessage) (any, error) {
	wf, err := b.requireWorkflows()
	if err != nil {
		return nil, err
	}
	var args struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	runID := strings.TrimSpace(args.RunID)
	if runID == "" {
		return nil, newUserError("run_id_required", "get_run requires run_id", "")
	}
	run, err := wf.GetRun(b.ctx(ctx), &corev1.GetRunRequest{RunId: runID})
	if err != nil {
		return nil, err
	}
	return formatWorkflowRun(run), nil
}

func (b *Backend) getRunLogs(ctx context.Context, raw json.RawMessage) (any, error) {
	wf, err := b.requireWorkflows()
	if err != nil {
		return nil, err
	}
	var args struct {
		RunID    string `json:"run_id"`
		AfterSeq int64  `json:"after_seq"`
		Limit    int32  `json:"limit"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	runID := strings.TrimSpace(args.RunID)
	if runID == "" {
		return nil, newUserError("run_id_required", "get_run_logs requires run_id", "")
	}
	limit := args.Limit
	if limit <= 0 || limit > mcpMaxRunLogLines {
		limit = mcpMaxRunLogLines
	}
	resp, err := wf.ListRunLogs(b.ctx(ctx), &corev1.ListRunLogsRequest{
		RunId:    runID,
		AfterSeq: args.AfterSeq,
		Limit:    limit,
	})
	if err != nil {
		return nil, err
	}
	var totalBytes int
	truncated := false
	lines := make([]map[string]any, 0, len(resp.GetLogs()))
	for _, entry := range resp.GetLogs() {
		if entry == nil {
			continue
		}
		chunk := redactMCPLogChunk(entry.GetChunk())
		if totalBytes+len(chunk) > mcpMaxRunLogBytes {
			truncated = true
			break
		}
		totalBytes += len(chunk)
		lines = append(lines, map[string]any{
			"seq":        entry.GetSeq(),
			"epoch":      entry.GetExecutionEpoch(),
			"stream":     entry.GetStream(),
			"chunk":      chunk,
			"created_at": entry.GetCreatedAt(),
		})
	}
	return map[string]any{
		"run_id":           runID,
		"logs":             lines,
		"min_retained_seq": resp.GetMinRetainedSeq(),
		"log_archived_seq": resp.GetLogArchivedSeq(),
		"has_more":         resp.GetHasMore() || truncated,
		"truncated":        truncated,
		"next_after_seq":   resp.GetNextAfterSeq(),
	}, nil
}

func validateMCPWorkflowInputs(specs []*corev1.WorkflowInputSpec, provided map[string]string) error {
	specByName := make(map[string]*corev1.WorkflowInputSpec, len(specs))
	for _, spec := range specs {
		if spec != nil {
			specByName[spec.GetName()] = spec
		}
	}
	for k, v := range provided {
		if _, ok := specByName[k]; !ok && len(specs) > 0 {
			return newUserError("unknown_input", fmt.Sprintf("unknown workflow input %q", k), "")
		}
		if len(v) > mcpMaxInputLen {
			return newUserError("input_too_long", fmt.Sprintf("input %q exceeds maximum length (%d bytes)", k, mcpMaxInputLen), "")
		}
	}
	for _, spec := range specs {
		if spec == nil {
			continue
		}
		val, ok := provided[spec.GetName()]
		if !ok || strings.TrimSpace(val) == "" {
			if spec.GetRequired() && strings.TrimSpace(spec.GetDefaultValue()) == "" {
				return newUserError("missing_required_input", fmt.Sprintf("workflow input %q is required", spec.GetName()), spec.GetDescription())
			}
			continue
		}
		switch strings.ToLower(strings.TrimSpace(spec.GetType())) {
		case "boolean":
			if val != "true" && val != "false" {
				return newUserError("invalid_input", fmt.Sprintf("input %q must be \"true\" or \"false\"", spec.GetName()), "")
			}
		case "number":
			if _, err := strconv.ParseFloat(val, 64); err != nil {
				return newUserError("invalid_input", fmt.Sprintf("input %q must be a valid number", spec.GetName()), "")
			}
		case "choice":
			if len(spec.GetOptions()) > 0 {
				allowed := false
				for _, opt := range spec.GetOptions() {
					if opt == val {
						allowed = true
						break
					}
				}
				if !allowed {
					return newUserError("invalid_input", fmt.Sprintf("input %q must be one of %v", spec.GetName(), spec.GetOptions()), "")
				}
			}
		}
		if pat := strings.TrimSpace(spec.GetPattern()); pat != "" {
			re, err := regexp.Compile(pat)
			if err != nil || !re.MatchString(val) {
				return newUserError("invalid_input", fmt.Sprintf("input %q does not match required pattern %q", spec.GetName(), pat), "")
			}
		}
	}
	return nil
}

func (b *Backend) triggerWorkflow(ctx context.Context, raw json.RawMessage) (any, error) {
	wf, err := b.requireWorkflows()
	if err != nil {
		return nil, err
	}
	var args struct {
		Account        string            `json:"account"`
		WorkflowID     string            `json:"workflow_id"`
		Ref            string            `json:"ref"`
		ChangesetID    string            `json:"changeset"`
		Inputs         map[string]string `json:"inputs"`
		IdempotencyKey string            `json:"idempotency_key"`
		ConfirmToken   string            `json:"confirm_token"`
		DryRun         bool              `json:"dry_run"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	acct := strings.TrimSpace(args.Account)
	wfID := strings.TrimSpace(args.WorkflowID)
	idemKey := strings.TrimSpace(args.IdempotencyKey)
	if acct == "" || wfID == "" {
		return nil, newUserError("workflow_required", "trigger_workflow requires account and workflow_id", "")
	}
	if !args.DryRun && idemKey == "" {
		return nil, newUserError("idempotency_key_required", "trigger_workflow requires a non-empty idempotency_key", "Provide a unique idempotency_key to prevent duplicate triggers on retries (deduplicated for 24h).")
	}
	if def, getErr := wf.GetWorkflow(b.ctx(ctx), &corev1.GetWorkflowRequest{
		Account:    acct,
		WorkflowId: wfID,
		Ref:        strings.TrimSpace(args.Ref),
	}); getErr == nil && def != nil {
		if err := validateMCPWorkflowInputs(def.GetInputs(), args.Inputs); err != nil {
			return nil, err
		}
	}
	resp, err := wf.TriggerWorkflow(b.ctx(ctx), &corev1.TriggerWorkflowRequest{
		Account:        acct,
		WorkflowId:     wfID,
		Ref:            strings.TrimSpace(args.Ref),
		ChangesetId:    strings.TrimSpace(args.ChangesetID),
		Inputs:         args.Inputs,
		IdempotencyKey: idemKey,
		ConfirmToken:   strings.TrimSpace(args.ConfirmToken),
		DryRun:         args.DryRun,
	})
	if err != nil {
		if grpcstatus.Code(err) == codes.PermissionDenied && strings.Contains(strings.ToLower(err.Error()), "require_human") {
			return nil, newUserError("human_approval_required", "this workflow requires a human principal (on.manual.require_human: true) and cannot be triggered directly by an agent", "Ask a human operator to trigger this workflow via the Gitslice Web UI or `gs workflow run`.")
		}
		return nil, err
	}
	return formatMutationResponse(resp.GetRun(), resp.GetConfirmationRequired(), resp.GetConfirmToken(), resp.GetConfirmMessage(), resp.GetDeduplicated()), nil
}

func (b *Backend) rerunWorkflow(ctx context.Context, raw json.RawMessage) (any, error) {
	wf, err := b.requireWorkflows()
	if err != nil {
		return nil, err
	}
	var args struct {
		RunID          string `json:"run_id"`
		StepKey        string `json:"step_key"`
		IdempotencyKey string `json:"idempotency_key"`
		ConfirmToken   string `json:"confirm_token"`
		DryRun         bool   `json:"dry_run"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	runID := strings.TrimSpace(args.RunID)
	idemKey := strings.TrimSpace(args.IdempotencyKey)
	if runID == "" {
		return nil, newUserError("run_id_required", "rerun requires run_id", "")
	}
	if !args.DryRun && idemKey == "" {
		return nil, newUserError("idempotency_key_required", "rerun requires a non-empty idempotency_key", "Provide a unique idempotency_key (deduplicated for 24h).")
	}
	resp, err := wf.RerunRun(b.ctx(ctx), &corev1.RerunRunRequest{
		RunId:          runID,
		StepKey:        strings.TrimSpace(args.StepKey),
		IdempotencyKey: idemKey,
		ConfirmToken:   strings.TrimSpace(args.ConfirmToken),
		DryRun:         args.DryRun,
	})
	if err != nil {
		return nil, err
	}
	return formatMutationResponse(resp.GetRun(), resp.GetConfirmationRequired(), resp.GetConfirmToken(), resp.GetConfirmMessage(), resp.GetDeduplicated()), nil
}

func (b *Backend) cancelWorkflowRun(ctx context.Context, raw json.RawMessage) (any, error) {
	wf, err := b.requireWorkflows()
	if err != nil {
		return nil, err
	}
	var args struct {
		RunID          string `json:"run_id"`
		Reason         string `json:"reason"`
		IdempotencyKey string `json:"idempotency_key"`
		ConfirmToken   string `json:"confirm_token"`
		DryRun         bool   `json:"dry_run"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	runID := strings.TrimSpace(args.RunID)
	idemKey := strings.TrimSpace(args.IdempotencyKey)
	if runID == "" {
		return nil, newUserError("run_id_required", "cancel_run requires run_id", "")
	}
	if !args.DryRun && idemKey == "" {
		return nil, newUserError("idempotency_key_required", "cancel_run requires a non-empty idempotency_key", "")
	}
	resp, err := wf.CancelRun(b.ctx(ctx), &corev1.CancelRunRequest{
		RunId:          runID,
		Reason:         strings.TrimSpace(args.Reason),
		IdempotencyKey: idemKey,
		ConfirmToken:   strings.TrimSpace(args.ConfirmToken),
		DryRun:         args.DryRun,
	})
	if err != nil {
		return nil, err
	}
	return formatMutationResponse(resp.GetRun(), resp.GetConfirmationRequired(), resp.GetConfirmToken(), resp.GetConfirmMessage(), false), nil
}

func formatMutationResponse(run *corev1.WorkflowRun, confirmReq bool, confirmTok, confirmMsg string, dedup bool) map[string]any {
	out := map[string]any{
		"confirmation_required": confirmReq,
	}
	if confirmReq {
		out["confirm_token"] = confirmTok
		out["confirm_message"] = confirmMsg
		out["hint"] = "Re-invoke with the returned confirm_token after verifying the action with the user."
		return out
	}
	if dedup {
		out["deduplicated"] = true
	}
	if run != nil {
		out["run"] = formatWorkflowRun(run)
	}
	return out
}

func formatWorkflowRun(r *corev1.WorkflowRun) map[string]any {
	if r == nil {
		return map[string]any{}
	}
	out := map[string]any{
		"id":              r.GetId(),
		"account":         r.GetAccount(),
		"workflow_id":     r.GetWorkflowId(),
		"invocation_id":   r.GetInvocationId(),
		"phase":           r.GetPhase(),
		"conclusion":      r.GetConclusion(),
		"attempt":         r.GetAttempt(),
		"execution_epoch": r.GetExecutionEpoch(),
		"is_root":         r.GetIsRoot(),
		"created_at":      r.GetCreatedAt(),
	}
	if r.GetWaitingReason() != "" {
		out["waiting_reason"] = r.GetWaitingReason()
	}
	if r.GetReason() != "" {
		out["reason"] = r.GetReason()
	}
	if r.GetChangesetId() != "" {
		out["changeset_id"] = r.GetChangesetId()
	}
	if r.GetPatchsetId() != "" {
		out["patchset_id"] = r.GetPatchsetId()
	}
	if r.GetParentRunId() != "" {
		out["parent_run_id"] = r.GetParentRunId()
	}
	if r.GetStepKey() != "" {
		out["step_key"] = r.GetStepKey()
	}
	if r.GetError() != "" {
		out["error"] = redactMCPLogChunk(r.GetError())
	}
	if r.GetDetailsUrl() != "" {
		out["details_url"] = r.GetDetailsUrl()
	}
	if len(r.GetOutputs()) > 0 {
		out["outputs"] = r.GetOutputs()
	}
	if r.GetStartedAt() != "" {
		out["started_at"] = r.GetStartedAt()
	}
	if r.GetFinishedAt() != "" {
		out["finished_at"] = r.GetFinishedAt()
	}
	return out
}
