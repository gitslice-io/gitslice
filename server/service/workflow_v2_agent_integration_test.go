package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestWorkflowV2_ScheduledBYOAAgentLifecycleAndRevocation verifies the full
// server -> runner push assignment -> real API key auth -> write-path enforcement
// -> post-completion revocation lifecycle for scheduled BYOA agent workflows.
func TestWorkflowV2_ScheduledBYOAAgentLifecycleAndRevocation(t *testing.T) {
	mem, handlers, engine, alice := setupWorkflowV2TestEnv(t, "", "")
	ctx := context.Background()

	// Resolve acme/payment (/acme/payment), which covers both /acme/payment/app and
	// /acme/payment/other so write_paths enforcement is exercised distinctly from slice scope.
	paymentSlice, err := mem.Slices.Resolve(alice, &corev1.SliceRef{Account: "acme", Slice: "payment"})
	if err != nil {
		t.Fatalf("Resolve acme/payment: %v", err)
	}

	// Commit a scheduled BYOA agent workflow with relative write_paths, prompt_file, and agent.env.
	wfYAML := `version: 2
description: Scheduled issue resolver
slice: acme/payment
on:
  schedule:
    cron: "30 11 * * *"
    timezone: "UTC"
timeout: 30m
runs_on:
  self_hosted: [agent-box]
  host_exec: true
agent:
  harness: agy
  model: gemini-4-neon-high
  role: writer
  write_paths:
    - "payment/app/**"
  max_changesets: 1
  max_turns: 40
  env:
    GITSLICE_LOCAL_CI: "0"
    CUSTOM_AGENT_FLAG: "enabled"
  prompt_file: prompts/resolver.md
`
	headCommit := commitFilesToMain(t, alice, handlers, map[string]string{
		"/acme/payment/.gitslice/workflows/daily-resolver.yaml": wfYAML,
		"/acme/payment/prompts/resolver.md":                     "Resolve open issues cleanly.\n",
		"/acme/payment/app/README.md":                           "app\n",
		"/acme/payment/other/README.md":                         "other\n",
	})
	projectWorkflowsAtHead(t, alice, mem, engine, headCommit)

	// Register runner owned by user_alice advertising agy + host_exec, and connect it
	// using a real API key principal in connCtx (mirroring RunnerService.Connect).
	runner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "agent-box",
		Runtime:   workflowRunnerRuntime,
		Version:   "v0.5.0",
		Metadata: &corev1.RunnerMetadata{
			AllowHostExec:  true,
			AgentHarnesses: []string{"agy"},
			Labels:         []string{"agent-box"},
		},
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	_, runnerSecret, _, _, err := mem.Auth.CreateAPIKey(alice, storage.CreateAPIKeyInput{
		ActorID: "user_alice",
		Name:    "runner-connect-key",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey(runner): %v", err)
	}
	runnerPrincipal, err := mem.Auth.AuthenticateToken(ctx, runnerSecret)
	if err != nil {
		t.Fatalf("AuthenticateToken(runner): %v", err)
	}
	connCtx := authctx.WithPrincipal(ctx, *runnerPrincipal)

	// Launch a scheduled run (TriggeredBy="system:schedule") just like runDueSchedules().
	def, err := mem.Workflows.GetWorkflowDefinition(ctx, "acme", "payment/daily-resolver")
	if err != nil {
		t.Fatalf("GetWorkflowDefinition: %v", err)
	}
	rev, err := mem.Workflows.GetRevision(ctx, def.CurrentRevisionDigest)
	if err != nil {
		t.Fatalf("GetRevision: %v", err)
	}
	var wf workflowspec.CompiledWorkflow
	if err := json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf); err != nil {
		t.Fatalf("unmarshal compiled workflow: %v", err)
	}
	schedEv := storage.WorkflowEventRecord{
		ID:             "wev_sched_agent_e2e",
		AccountID:      "acme",
		Kind:           "schedule",
		RootEventID:    "wev_sched_agent_e2e",
		TrustLevel:     "trusted",
		ActorSubjectID: "system:schedule",
		CommitID:       headCommit,
		TargetRef:      storage.DefaultTargetRef,
		PayloadJSON:    "{}",
		CreatedAt:      time.Now().UTC(),
	}
	if _, _, err := mem.Workflows.IngestDeduplicatedEvent(ctx, schedEv, def.WorkflowID, "schedule", "cron:1", time.Hour); err != nil {
		t.Fatalf("IngestDeduplicatedEvent: %v", err)
	}
	run, err := engine.LaunchWorkflowForEvent(ctx, wf, def, rev, schedEv, "", "", headCommit, storage.DefaultTargetRef, nil, false, "", "")
	if err != nil {
		t.Fatalf("LaunchWorkflowForEvent: %v", err)
	}

	// Register live runner connection and dispatch queued runs under the runner API key ctx.
	conn := handlers.Runner.hub.RegisterDaemon(runner.GetId(), "inst-agent-box", 2)
	defer handlers.Runner.hub.UnregisterDaemon(conn)
	handlers.Runner.dispatchQueuedForRunner(connCtx, runner.GetId(), conn)

	var assign *corev1.WorkflowRunAssignment
	select {
	case msg := <-conn.Send:
		if ar := msg.GetAssignRuns(); ar != nil && len(ar.GetRuns()) > 0 {
			assign = ar.GetRuns()[0]
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for AssignRuns delivery to agent-box")
	}
	if assign == nil || assign.GetRunId() != run.ID {
		t.Fatalf("unexpected assignment: %+v", assign)
	}
	agent := assign.GetAgent()
	if agent == nil || strings.TrimSpace(agent.GetEphemeralToken()) == "" {
		t.Fatalf("expected non-empty ephemeral_token in AssignRuns, got %+v", agent)
	}
	if !strings.Contains(agent.GetPrompt(), "Resolve open issues cleanly.") {
		t.Fatalf("expected prompt_file loaded into assignment, got %q", agent.GetPrompt())
	}
	if assign.GetEnv()["GITSLICE_LOCAL_CI"] != "0" || assign.GetEnv()["CUSTOM_AGENT_FLAG"] != "enabled" {
		t.Fatalf("expected agent.env propagated, got %+v", assign.GetEnv())
	}

	// Authenticate with the actual minted ephemeral token and verify its scope & enforcement.
	ephemeralPrincipal, err := mem.Auth.AuthenticateToken(ctx, agent.GetEphemeralToken())
	if err != nil {
		t.Fatalf("AuthenticateToken(ephemeral_token): %v", err)
	}
	if ephemeralPrincipal.SubjectID != "user_alice" {
		t.Fatalf("ephemeral SubjectID = %q, want user_alice", ephemeralPrincipal.SubjectID)
	}
	if !ephemeralPrincipal.HasSliceScope || !ephemeralPrincipal.AllowsSlice(paymentSlice.GetId()) {
		t.Fatalf("expected ephemeral token scoped to slice %s, got %+v", paymentSlice.GetId(), ephemeralPrincipal)
	}
	if ephemeralPrincipal.MaxRole != "writer" || ephemeralPrincipal.MaxChangesets != 1 || ephemeralPrincipal.DaemonID != runner.GetId() {
		t.Fatalf("unexpected ephemeral token claims: %+v", ephemeralPrincipal)
	}
	if len(ephemeralPrincipal.WritePathGlobs) != 1 || ephemeralPrincipal.WritePathGlobs[0] != "/acme/payment/app/**" {
		t.Fatalf("WritePathGlobs = %v, want [/acme/payment/app/**]", ephemeralPrincipal.WritePathGlobs)
	}

	agentCtx := authctx.WithPrincipal(ctx, *ephemeralPrincipal)
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	cs, err := handlers.Changeset.CreateChangeset(agentCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   headCommit,
		Title:          "valid fix",
	})
	if err != nil {
		t.Fatalf("expected CreateChangeset with ephemeral token to succeed, got %v", err)
	}
	up, err := handlers.Blob.UploadBlob(agentCtx, &corev1.UploadBlobRequest{
		Data:  []byte("fixed\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob with ephemeral token: %v", err)
	}
	// Write OUTSIDE agent.write_paths (/acme/payment/other/...) must be rejected by authz!
	if _, err := handlers.Changeset.UpdateChangeset(agentCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: headCommit,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/payment/other/escape.txt", BlobId: up.GetBlobId(), ContentHash: up.GetContentHash(), Mode: 0o100644},
		},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for write outside agent.write_paths, got %v", err)
	}
	// Write INSIDE agent.write_paths (/acme/payment/app/...) must succeed!
	if _, err := handlers.Changeset.UpdateChangeset(agentCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: headCommit,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/payment/app/fix.txt", BlobId: up.GetBlobId(), ContentHash: up.GetContentHash(), Mode: 0o100644},
		},
	}); err != nil {
		t.Fatalf("expected UpdateChangeset inside agent.write_paths to succeed, got %v", err)
	}

	// Finish the run and verify the ephemeral token is immediately revoked!
	finished := handlers.Runner.handleWorkflowRunUpdate(connCtx, runner.GetId(), conn, &corev1.WorkflowRunUpdate{
		RunId:          run.ID,
		ExecutionEpoch: assign.GetExecutionEpoch(),
		LeaseId:        assign.GetLeaseId(),
		Final:          true,
		Phase:          "completed",
		Conclusion:     "success",
		Summary:        "exit 0",
	})
	if !finished {
		t.Fatalf("expected handleWorkflowRunUpdate(completed) to report finished=true")
	}
	if _, err := mem.Auth.AuthenticateToken(ctx, agent.GetEphemeralToken()); err == nil {
		t.Fatalf("expected ephemeral_token to be revoked immediately after run completion")
	}

	// Fail-closed test: invalid agent.write_paths fails the run with assignment_error
	// and NEVER sends an AssignRuns message with an empty ephemeral_token.
	badRun := storage.WorkflowRunRecord{
		ID:                "wrun_bad_agent_paths",
		AccountID:         "acme",
		WorkflowID:        "payment/daily-resolver",
		InvocationID:      run.InvocationID,
		ParentScopeID:     run.InvocationID,
		RootRunID:         "wrun_bad_agent_paths",
		ScopeKey:          "root",
		IsRoot:            true,
		Attempt:           2,
		ExecutionEpoch:    1,
		Folder:            "/acme/payment",
		Action:            "agent",
		EventID:           schedEv.ID,
		EventKind:         "schedule",
		TriggeredBy:       "system:schedule",
		Phase:             "queued",
		ExecutionTarget:   "runner",
		TrustClass:        string(workflowspec.TrustClassSelfHosted),
		TargetSliceID:     paymentSlice.GetId(),
		TargetSliceHandle: "acme/payment",
	}
	if err := mem.Workflows.CreateRootRun(ctx, badRun); err != nil {
		t.Fatalf("CreateRootRun(badRun): %v", err)
	}
	badWF := wf
	badAgent := *wf.Agent
	badAgent.WritePaths = []string{"../escape/**"}
	badWF.Agent = &badAgent
	if ok := handlers.Runner.claimAndPushRun(connCtx, runner, conn, badRun, badWF); ok {
		t.Fatalf("expected claimAndPushRun to fail closed on invalid agent.write_paths")
	}
	select {
	case msg := <-conn.Send:
		t.Fatalf("runner must not receive AssignRuns when ephemeral key minting fails; got %+v", msg)
	default:
	}
	failedRec, err := mem.Workflows.GetRun(ctx, badRun.ID)
	if err != nil {
		t.Fatalf("GetRun(badRun): %v", err)
	}
	if failedRec.Phase != "completed" || failedRec.Conclusion != "infra_error" || failedRec.Reason != "assignment_error" {
		t.Fatalf("badRun state = (phase=%q conclusion=%q reason=%q), want (completed, infra_error, assignment_error)",
			failedRec.Phase, failedRec.Conclusion, failedRec.Reason)
	}
}
