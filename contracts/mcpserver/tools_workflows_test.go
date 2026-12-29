package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeWorkflowMCPClient struct {
	def            *corev1.WorkflowDefinition
	triggerResp    *corev1.TriggerWorkflowResponse
	triggerErr     error
	rerunResp      *corev1.RerunRunResponse
	cancelResp     *corev1.CancelRunResponse
	logsResp       *corev1.ListRunLogsResponse
	lastTriggerReq *corev1.TriggerWorkflowRequest
	lastRerunReq   *corev1.RerunRunRequest
	lastCancelReq  *corev1.CancelRunRequest
}

func (f *fakeWorkflowMCPClient) ListWorkflows(_ context.Context, _ *corev1.ListWorkflowsRequest) (*corev1.ListWorkflowsResponse, error) {
	return &corev1.ListWorkflowsResponse{Workflows: []*corev1.WorkflowDefinition{f.def}, CommitId: "sha256:abc"}, nil
}
func (f *fakeWorkflowMCPClient) GetWorkflow(_ context.Context, _ *corev1.GetWorkflowRequest) (*corev1.WorkflowDefinition, error) {
	return f.def, nil
}
func (f *fakeWorkflowMCPClient) ListRuns(_ context.Context, _ *corev1.ListRunsRequest) (*corev1.ListRunsResponse, error) {
	return &corev1.ListRunsResponse{Runs: []*corev1.WorkflowRun{{Id: "run_1", Account: "acme", WorkflowId: "ops/deploy", Phase: "completed", Conclusion: "success"}}}, nil
}
func (f *fakeWorkflowMCPClient) GetRun(_ context.Context, req *corev1.GetRunRequest) (*corev1.WorkflowRun, error) {
	return &corev1.WorkflowRun{Id: req.GetRunId(), Account: "acme", WorkflowId: "ops/deploy", Phase: "running", ExecutionEpoch: 2}, nil
}
func (f *fakeWorkflowMCPClient) ListRunLogs(_ context.Context, _ *corev1.ListRunLogsRequest) (*corev1.ListRunLogsResponse, error) {
	return f.logsResp, nil
}
func (f *fakeWorkflowMCPClient) TriggerWorkflow(_ context.Context, req *corev1.TriggerWorkflowRequest) (*corev1.TriggerWorkflowResponse, error) {
	f.lastTriggerReq = req
	if f.triggerErr != nil {
		return nil, f.triggerErr
	}
	return f.triggerResp, nil
}
func (f *fakeWorkflowMCPClient) RerunRun(_ context.Context, req *corev1.RerunRunRequest) (*corev1.RerunRunResponse, error) {
	f.lastRerunReq = req
	return f.rerunResp, nil
}
func (f *fakeWorkflowMCPClient) CancelRun(_ context.Context, req *corev1.CancelRunRequest) (*corev1.CancelRunResponse, error) {
	f.lastCancelReq = req
	return f.cancelResp, nil
}

func TestMCPWorkflowToolsSafetyContract(t *testing.T) {
	fake := &fakeWorkflowMCPClient{
		def: &corev1.WorkflowDefinition{
			Id:      "ops/deploy",
			Name:    "deploy",
			Folder:  "/acme/ops",
			Enabled: true,
			Inputs: []*corev1.WorkflowInputSpec{
				{Name: "env", Type: "choice", Required: true, Options: []string{"staging", "prod"}},
				{Name: "tag", Type: "string", Pattern: `^v[0-9]+\.[0-9]+\.[0-9]+$`},
			},
			Manual: &corev1.WorkflowManualPolicy{Confirm: "Deploy to target?"},
		},
		triggerResp: &corev1.TriggerWorkflowResponse{
			ConfirmationRequired: true,
			ConfirmToken:         "ctok_123",
			ConfirmMessage:       "Deploy to target?",
		},
		rerunResp: &corev1.RerunRunResponse{
			ConfirmationRequired: true,
			ConfirmToken:         "rtok_456",
			ConfirmMessage:       "Privileged rerun requires confirmation",
		},
		cancelResp: &corev1.CancelRunResponse{
			Run: &corev1.WorkflowRun{Id: "run_1", Phase: "completed", Conclusion: "canceled"},
		},
		logsResp: &corev1.ListRunLogsResponse{
			Logs: []*corev1.WorkflowRunLog{
				{Seq: 1, ExecutionEpoch: 1, Stream: "stdout", Chunk: "Authorization: Bearer supersecretvalue12345"},
				{Seq: 2, ExecutionEpoch: 1, Stream: "stdout", Chunk: "token=gswr_abcdef1234567890"},
			},
			MinRetainedSeq: 1,
		},
	}
	b := NewBackend(BackendDeps{Workflows: fake})

	// 1. Missing idempotency_key rejected on non-dry-run trigger.
	_, err := b.triggerWorkflow(context.Background(), json.RawMessage(`{"account":"acme","workflow_id":"ops/deploy","inputs":{"env":"staging"}}`))
	requireUserErrCode(t, err, "idempotency_key_required")

	// 2. Invalid InputSpec choice & pattern rejected before RPC.
	_, err = b.triggerWorkflow(context.Background(), json.RawMessage(`{"account":"acme","workflow_id":"ops/deploy","idempotency_key":"k1","inputs":{"env":"invalid"}}`))
	requireUserErrCode(t, err, "invalid_input")
	_, err = b.triggerWorkflow(context.Background(), json.RawMessage(`{"account":"acme","workflow_id":"ops/deploy","idempotency_key":"k2","inputs":{"env":"prod","tag":"bad"}}`))
	requireUserErrCode(t, err, "invalid_input")

	// 3. Valid trigger returns two-step confirm_token challenge when server requires confirmation.
	res, err := b.triggerWorkflow(context.Background(), json.RawMessage(`{"account":"acme","workflow_id":"ops/deploy","idempotency_key":"k3","inputs":{"env":"staging","tag":"v1.2.3"}}`))
	if err != nil {
		t.Fatalf("triggerWorkflow: %v", err)
	}
	m := res.(map[string]any)
	if m["confirmation_required"] != true || m["confirm_token"] != "ctok_123" {
		t.Fatalf("expected confirmation challenge, got %+v", m)
	}

	// 4. Server-enforced require_human surfaces clear guidance error for agents.
	fake.triggerErr = grpcstatus.Error(codes.PermissionDenied, "workflow requires human principal (require_human)")
	_, err = b.triggerWorkflow(context.Background(), json.RawMessage(`{"account":"acme","workflow_id":"ops/deploy","idempotency_key":"k4","inputs":{"env":"prod"}}`))
	requireUserErrCode(t, err, "human_approval_required")

	// 5. Privileged rerun enforces idempotency_key and supports two-step confirmation.
	_, err = b.rerunWorkflow(context.Background(), json.RawMessage(`{"run_id":"run_1"}`))
	requireUserErrCode(t, err, "idempotency_key_required")
	rRes, err := b.rerunWorkflow(context.Background(), json.RawMessage(`{"run_id":"run_1","idempotency_key":"rk1"}`))
	if err != nil {
		t.Fatalf("rerunWorkflow: %v", err)
	}
	if rRes.(map[string]any)["confirm_token"] != "rtok_456" {
		t.Fatalf("expected rerun confirm_token, got %+v", rRes)
	}

	// 6. get_run_logs redacts secrets and bounds output.
	lRes, err := b.getRunLogs(context.Background(), json.RawMessage(`{"run_id":"run_1"}`))
	if err != nil {
		t.Fatalf("getRunLogs: %v", err)
	}
	logs := lRes.(map[string]any)["logs"].([]map[string]any)
	if strings.Contains(logs[0]["chunk"].(string), "supersecretvalue") || strings.Contains(logs[1]["chunk"].(string), "gswr_abcdef") {
		t.Fatalf("expected secrets redacted in MCP logs, got %+v", logs)
	}
}
