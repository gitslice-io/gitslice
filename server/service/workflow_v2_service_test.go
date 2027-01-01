package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func setupWorkflowV2TestEnv(t *testing.T, dispatchURL, dispatchSecret string) (*memory.Stores, *Handlers, *WorkflowEngine, context.Context) {
	t.Helper()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	mem.AddAccount("user_bob", "bob")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")
	engine := NewWorkflowEngine(WorkflowEngineStores{
		Auth:          mem.Auth,
		Workflows:     mem.Workflows,
		Changesets:    mem.Changesets,
		Slices:        mem.Slices,
		Repository:    mem.Repository,
		Issues:        mem.Issues,
		Runners:       mem.Runners,
		Projectors:    mem.Projectors,
		Notifications: mem.Notifications,
		Objects:       mem.Objects,
	}, WorkflowEngineOptions{
		DispatchURL:         dispatchURL,
		DispatchSecret:      dispatchSecret,
		AllowPrivateTargets: true,
	})
	handlers := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:       mem.Runners,
		Workflows:     mem.Workflows,
		Issues:        mem.Issues,
		Caches:        mem.Caches,
		Releases:      mem.Releases,
		CodeIntel:     mem.CodeIntel,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
		Projectors:    mem.Projectors,
	}, mem.Objects, nil, Options{
		WorkflowEngine: engine,
	})
	aliceCtx := authctx.WithSubjectID(context.Background(), "user_alice")
	return mem, handlers, engine, aliceCtx
}

func commitFilesToMain(t *testing.T, ctx context.Context, handlers *Handlers, files map[string]string) string {
	t.Helper()
	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	baseCommit := ref.GetCommitId()
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommit,
		Title:          "seed workflow v2 files",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	var edits []*corev1.FileEdit
	for p, content := range files {
		up, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
			Data:  []byte(content),
			Slice: sliceRef,
		})
		if err != nil {
			t.Fatalf("UploadBlob(%s): %v", p, err)
		}
		edits = append(edits, &corev1.FileEdit{
			Op:          "upsert",
			Path:        p,
			BlobId:      up.GetBlobId(),
			ContentHash: up.GetContentHash(),
			Mode:        0o100644,
		})
	}
	if _, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: baseCommit,
		FileEdits:    edits,
	}); err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	sub, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId: cs.GetId(),
	})
	if err != nil {
		t.Fatalf("SubmitChangeset: %v", err)
	}
	if sub.GetNewRefCommitId() != "" {
		return sub.GetNewRefCommitId()
	}
	if _, err := handlers.Changeset.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	after, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatalf("GetRef after publish: %v", err)
	}
	return after.GetCommitId()
}

func projectWorkflowsAtHead(t *testing.T, ctx context.Context, mem *memory.Stores, engine *WorkflowEngine, headCommitID string) {
	t.Helper()
	commit, err := mem.Repository.GetCommit(ctx, headCommitID)
	if err != nil {
		t.Fatalf("GetCommit(%s): %v", headCommitID, err)
	}
	proj := engine.NewWorkflowProjector()
	if err := proj.Project(ctx, projector.ProjectRequest{
		Ref:        storage.DefaultTargetRef,
		Account:    "acme",
		CommitID:   headCommitID,
		RootTreeID: commit.GetRootTreeId(),
		Full:       true,
	}); err != nil {
		t.Fatalf("WorkflowProjector.Project: %v", err)
	}
}

func TestWorkflowV2_EndToEndValidationSubjectCheckVerdictAndSubmitGate(t *testing.T) {
	dispatched := make(chan string, 4)
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RunID string `json:"run_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		dispatched <- body.RunID
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	const dispatchSecret = "wf-v2-dispatch-secret"
	mem, handlers, engine, alice := setupWorkflowV2TestEnv(t, dispatchSrv.URL, dispatchSecret)

	// Commit a v2 config with a required hosted check.
	cfgYAML := `version: 2
checks:
  unit:
    required: true
    runs_on: hosted
    run: go test ./...
`
	headCommit := commitFilesToMain(t, alice, handlers, map[string]string{
		"/acme/payment/.gitslice/config.yaml": cfgYAML,
	})
	projectWorkflowsAtHead(t, alice, mem, engine, headCommit)

	// Verify catalog RPCs expose the projected check workflow.
	listResp, err := handlers.Workflow.ListWorkflows(alice, &corev1.ListWorkflowsRequest{
		Account: "acme",
		Scope:   "account_catalog",
	})
	if err != nil {
		t.Fatalf("ListWorkflows: %v", err)
	}
	if len(listResp.GetWorkflows()) != 1 || listResp.GetWorkflows()[0].GetId() != "payment/unit" {
		t.Fatalf("unexpected catalog workflows: %+v", listResp.GetWorkflows())
	}

	// Open a changeset touching /acme/payment/app.go.
	cs, ps := createStandaloneChangesetWithPatchset(t, alice, handlers, headCommit, "add feature", "/acme/payment/app.go", "package payment\n")
	sl, err := mem.Slices.Resolve(alice, &corev1.SliceRef{Account: "acme", Slice: "payment"})
	if err != nil {
		t.Fatalf("get slice: %v", err)
	}

	// Evaluate immutable ValidationSubject + CheckRequirementSet + dispatch workflow run.
	ev := storage.WorkflowEventRecord{
		ID:             "wev_e2e_1",
		AccountID:      "acme",
		Kind:           storage.EventChangesetCreated,
		RootEventID:    "wev_e2e_1",
		TrustLevel:     "trusted",
		ActorSubjectID: "user_alice",
		ChangesetID:    cs.GetId(),
		PatchsetID:     ps.GetId(),
		SliceID:        sl.GetId(),
		PayloadJSON:    "{}",
		CreatedAt:      time.Now().UTC(),
	}
	if _, _, err := mem.Workflows.IngestDeduplicatedEvent(alice, ev, "", "platform_event", "evt:wev_e2e_1", time.Hour); err != nil {
		t.Fatalf("IngestDeduplicatedEvent: %v", err)
	}
	if err := engine.EvaluateValidationSubject(alice, cs, sl, ps, ev); err != nil {
		t.Fatalf("EvaluateValidationSubject: %v", err)
	}

	// Verify required check verdict starts pending and blocks submit.
	checksResp, err := handlers.Check.ListChecks(alice, &corev1.ListChecksRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
	})
	if err != nil {
		t.Fatalf("ListChecks: %v", err)
	}
	if len(checksResp.GetChecks()) != 1 || checksResp.GetChecks()[0].GetCheckKey() != "payment/unit" || checksResp.GetChecks()[0].GetStatus() != "pending" {
		t.Fatalf("unexpected initial checks: %+v", checksResp.GetChecks())
	}
	if _, err := handlers.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: cs.GetId()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition while required check pending, got %v", err)
	}

	// Verify run was queued and execute full StartRun -> AppendRunLog -> SetRunState -> SetRunOutput -> FinishRun lifecycle.
	runsResp, err := handlers.Workflow.ListRuns(alice, &corev1.ListRunsRequest{
		Account:     "acme",
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
	})
	if err != nil || len(runsResp.GetRuns()) != 1 {
		t.Fatalf("ListRuns = (%+v, %v), want 1 run", runsResp, err)
	}
	runID := runsResp.GetRuns()[0].GetId()

	startResp, err := handlers.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId:         runID,
		DispatcherKey: dispatchSecret,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	runToken := startResp.GetRunToken()
	if runToken == "" || startResp.GetExecutionEpoch() <= 0 {
		t.Fatalf("invalid StartRun response: epoch=%d token=%q", startResp.GetExecutionEpoch(), runToken)
	}

	if _, err := handlers.WorkflowRun.AppendRunLog(context.Background(), &corev1.AppendWorkflowRunLogRequest{
		RunToken: runToken,
		Lines: []*corev1.WorkflowRunLogLine{
			{Stream: "stdout", Text: "PASS ok payment\n"},
		},
	}); err != nil {
		t.Fatalf("AppendRunLog: %v", err)
	}
	if _, err := handlers.WorkflowRun.SetRunState(context.Background(), &corev1.SetWorkflowRunStateRequest{
		RunToken:  runToken,
		StateJson: `{"step":"done"}`,
	}); err != nil {
		t.Fatalf("SetRunState: %v", err)
	}
	stResp, err := handlers.WorkflowRun.GetRunState(context.Background(), &corev1.WorkflowRunTokenRequest{RunToken: runToken})
	if err != nil || stResp.GetStateJson() != `{"step":"done"}` {
		t.Fatalf("GetRunState = (%+v, %v)", stResp, err)
	}
	if _, err := handlers.WorkflowRun.SetRunOutput(context.Background(), &corev1.SetWorkflowRunOutputRequest{
		RunToken: runToken,
		Key:      "coverage",
		Value:    "98%",
	}); err != nil {
		t.Fatalf("SetRunOutput: %v", err)
	}

	finResp, err := handlers.WorkflowRun.FinishRun(context.Background(), &corev1.FinishWorkflowRunRequest{
		RunToken:   runToken,
		Conclusion: "success",
		ExitCode:   0,
	})
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if finResp.GetPhase() != "completed" || finResp.GetConclusion() != "success" {
		t.Fatalf("unexpected finished run: %+v", finResp)
	}

	// Verify logs persisted.
	logsResp, err := handlers.Workflow.ListRunLogs(alice, &corev1.ListRunLogsRequest{RunId: runID})
	if err != nil || len(logsResp.GetLogs()) != 1 || !strings.Contains(logsResp.GetLogs()[0].GetChunk(), "PASS ok payment") {
		t.Fatalf("ListRunLogs = (%+v, %v)", logsResp, err)
	}

	// Verify verdict flipped to passed and SubmitChangeset now succeeds!
	checksResp, err = handlers.Check.ListChecks(alice, &corev1.ListChecksRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
	})
	if err != nil || len(checksResp.GetChecks()) != 1 || checksResp.GetChecks()[0].GetStatus() != "passed" {
		t.Fatalf("post-finish ListChecks = (%+v, %v), want passed", checksResp, err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatalf("SubmitChangeset after passing check failed: %v", err)
	}
}

func TestWorkflowV2_StrictHostedPlacementFailClosed(t *testing.T) {
	// No hosted dispatcher configured -> hosted workflow must fail closed with hosted_unavailable,
	// NEVER fall back to an online self-hosted runner.
	mem, handlers, engine, alice := setupWorkflowV2TestEnv(t, "", "")

	// Register an online self-hosted runner in the account to prove hosted never falls back to it.
	_, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: "user_alice",
		Name:      "self-hosted-box",
		Account:   "acme",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}

	cfgYAML := `version: 2
checks:
  hosted_only:
    required: true
    runs_on: hosted
    run: echo hello
`
	headCommit := commitFilesToMain(t, alice, handlers, map[string]string{
		"/acme/payment/.gitslice/config.yaml": cfgYAML,
	})
	projectWorkflowsAtHead(t, alice, mem, engine, headCommit)

	cs, ps := createStandaloneChangesetWithPatchset(t, alice, handlers, headCommit, "hosted check test", "/acme/payment/x.go", "package payment\n")
	sl, _ := mem.Slices.Resolve(alice, &corev1.SliceRef{Account: "acme", Slice: "payment"})
	ev := storage.WorkflowEventRecord{
		ID:             "wev_hosted_1",
		AccountID:      "acme",
		Kind:           storage.EventChangesetCreated,
		RootEventID:    "wev_hosted_1",
		TrustLevel:     "trusted",
		ActorSubjectID: "user_alice",
		ChangesetID:    cs.GetId(),
		PatchsetID:     ps.GetId(),
		SliceID:        sl.GetId(),
		PayloadJSON:    "{}",
		CreatedAt:      time.Now().UTC(),
	}
	_, _, _ = mem.Workflows.IngestDeduplicatedEvent(alice, ev, "", "platform_event", "evt:wev_hosted_1", time.Hour)
	if err := engine.EvaluateValidationSubject(alice, cs, sl, ps, ev); err != nil {
		t.Fatalf("EvaluateValidationSubject: %v", err)
	}

	runsResp, err := handlers.Workflow.ListRuns(alice, &corev1.ListRunsRequest{
		Account:     "acme",
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
	})
	if err != nil || len(runsResp.GetRuns()) != 1 {
		t.Fatalf("expected 1 run, got (%+v, %v)", runsResp, err)
	}
	run := runsResp.GetRuns()[0]
	if run.GetPhase() != "completed" || run.GetConclusion() != "infra_error" || run.GetReason() != "hosted_unavailable" {
		t.Fatalf("expected fail-closed hosted_unavailable infra_error, got phase=%q conclusion=%q reason=%q", run.GetPhase(), run.GetConclusion(), run.GetReason())
	}
	if run.GetAssignedRunnerId() != "" {
		t.Fatalf("hosted run must never be assigned to self-hosted runner %q", run.GetAssignedRunnerId())
	}
}

func TestWorkflowV2_SingleProducerOwnershipAndExternalCheckReporting(t *testing.T) {
	mem, handlers, engine, alice := setupWorkflowV2TestEnv(t, "", "")

	cfgYAML := `version: 2
checks:
  wf_owned:
    required: true
    runs_on: pool
    container:
      image: golang:1.24
    run: go test ./...
`
	headCommit := commitFilesToMain(t, alice, handlers, map[string]string{
		"/acme/payment/.gitslice/config.yaml": cfgYAML,
	})
	projectWorkflowsAtHead(t, alice, mem, engine, headCommit)

	cs, ps := createStandaloneChangesetWithPatchset(t, alice, handlers, headCommit, "producer test", "/acme/payment/p.go", "package payment\n")
	sl, _ := mem.Slices.Resolve(alice, &corev1.SliceRef{Account: "acme", Slice: "payment"})
	ev := storage.WorkflowEventRecord{
		ID:             "wev_prod_1",
		AccountID:      "acme",
		Kind:           storage.EventChangesetCreated,
		RootEventID:    "wev_prod_1",
		TrustLevel:     "trusted",
		ActorSubjectID: "user_alice",
		ChangesetID:    cs.GetId(),
		PatchsetID:     ps.GetId(),
		SliceID:        sl.GetId(),
		PayloadJSON:    "{}",
		CreatedAt:      time.Now().UTC(),
	}
	_, _, _ = mem.Workflows.IngestDeduplicatedEvent(alice, ev, "", "platform_event", "evt:wev_prod_1", time.Hour)
	if err := engine.EvaluateValidationSubject(alice, cs, sl, ps, ev); err != nil {
		t.Fatalf("EvaluateValidationSubject: %v", err)
	}

	// Non-admin external report against a workflow-owned check must be rejected (H1).
	if _, err := handlers.Check.ReportCheck(alice, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		CheckKey:    "payment/wf_owned",
		Status:      "passed",
		Summary:     "spoofed external pass",
	}); status.Code(err) != codes.PermissionDenied && status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected external report on workflow-owned check to be rejected, got %v", err)
	}

	// Explicit administrative override by account owner preserves audit trail and records overridden verdict.
	verdict, err := handlers.Check.ReportCheck(alice, &corev1.ReportExternalCheckRequest{
		ChangesetId:    cs.GetId(),
		PatchsetId:     ps.GetId(),
		CheckKey:       "payment/wf_owned",
		Status:         "passed",
		AdminOverride:  true,
		OverrideReason: "emergency hotfix",
	})
	if err != nil {
		t.Fatalf("ReportCheck admin override: %v", err)
	}
	if verdict.GetStatus() != "overridden" || verdict.GetOverrideEvidence().GetEvidenceKind() != "administrative_override" {
		t.Fatalf("unexpected override verdict: %+v", verdict)
	}

	// Ad-hoc external check (not owned by any workflow) succeeds via ReportCheck and stores log text.
	extVerdict, err := handlers.Check.ReportCheck(alice, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		CheckKey:    "external/security-scan",
		Status:      "passed",
		Summary:     "0 vulnerabilities",
		Log:         "scan ok\n",
	})
	if err != nil {
		t.Fatalf("ReportCheck external: %v", err)
	}
	if extVerdict.GetStatus() != "passed" || extVerdict.GetActiveEvidence().GetEvidenceKind() != "external_attestation" {
		t.Fatalf("unexpected external verdict: %+v", extVerdict)
	}
	if evID := extVerdict.GetActiveEvidence().GetId(); evID != "" {
		logResp, err := handlers.Check.GetCheckEvidenceLog(alice, &corev1.GetCheckEvidenceLogRequest{EvidenceId: evID})
		if err != nil || !strings.Contains(logResp.GetContent(), "scan ok") {
			t.Fatalf("GetCheckEvidenceLog = (%+v, %v)", logResp, err)
		}
	}
}

func TestWorkflowV2_HTTPArchiveArtifactsCacheWebhookAndSchedulerTick(t *testing.T) {
	const dispatchSecret = "wf-v2-http-secret"
	mem, handlers, engine, alice := setupWorkflowV2TestEnv(t, "http://127.0.0.1:9999", dispatchSecret)
	bell, err := doorbell.New("http://127.0.0.1:9998", "doorbell-tick-secret")
	if err != nil {
		t.Fatalf("doorbell.New: %v", err)
	}
	engine.SetDoorbell(bell)

	// Commit a workflow with inbound webhook + bash script + artifact/cache support.
	wfYAML := `version: 2
on:
  manual: {}
  webhook:
    secret: HOOK_SECRET
    signature_header: X-Hub-Signature-256
    delivery_id_header: X-Delivery-Id
    require_delivery_id: true
runs_on: hosted
bash:
  runtime: go
  checkout: folder
  caches:
    - key: go-mod-v1
      paths: [.cache]
  run: echo ok
`
	headCommit := commitFilesToMain(t, alice, handlers, map[string]string{
		"/acme/payment/.gitslice/workflows/deploy.yaml": wfYAML,
		"/acme/payment/hello.txt":                       "hello world\n",
	})
	projectWorkflowsAtHead(t, alice, mem, engine, headCommit)

	// Configure folder secret for inbound webhook HMAC verification.
	if _, err := handlers.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "acme",
		Name:    "HOOK_SECRET",
		Value:   "super-webhook-secret",
		Scope:   &corev1.SecretScope{Paths: []string{"/acme/payment"}},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	// 1. Trigger manual run with idempotency key and verify deduplication.
	trig1, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:        "acme",
		WorkflowId:     "payment/deploy",
		IdempotencyKey: "idem-deploy-1",
	})
	if err != nil || trig1.GetRun() == nil {
		t.Fatalf("TriggerWorkflow #1 = (%+v, %v)", trig1, err)
	}
	trig2, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:        "acme",
		WorkflowId:     "payment/deploy",
		IdempotencyKey: "idem-deploy-1",
	})
	if err != nil || !trig2.GetDeduplicated() || trig2.GetRun().GetId() != trig1.GetRun().GetId() {
		t.Fatalf("TriggerWorkflow #2 idempotency failed: (%+v, %v)", trig2, err)
	}

	// Start the run to obtain a centrally minted capability token.
	runID := trig1.GetRun().GetId()
	started, err := handlers.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId:         runID,
		DispatcherKey: dispatchSecret,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	runToken := started.GetRunToken()

	// 2. Archive manifest + blobs fetch via /v1/runs/archive/manifest & /v1/runs/archive/blobs.
	manReq := httptest.NewRequest(http.MethodGet, "/v1/runs/archive/manifest", nil)
	manReq.Header.Set("Authorization", "Bearer "+runToken)
	manRec := httptest.NewRecorder()
	handlers.WorkflowRun.ServeRunsHTTP(manRec, manReq)
	if manRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/runs/archive/manifest status=%d body=%s", manRec.Code, manRec.Body.String())
	}
	var manifest archiveManifestResponse
	if err := json.Unmarshal(manRec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	var helloHash string
	for _, e := range manifest.Entries {
		if strings.HasSuffix(e.Path, "hello.txt") {
			helloHash = e.ContentHash
		}
	}
	if helloHash == "" {
		t.Fatalf("hello.txt missing from manifest: %+v", manifest.Entries)
	}

	// 3. Stage artifact via PUT /v1/runs/artifacts/report.txt; confirm not publicly promoted until FinishRun(success).
	putArtReq := httptest.NewRequest(http.MethodPut, "/v1/runs/artifacts/report.txt", strings.NewReader("build report ok"))
	putArtReq.Header.Set("Authorization", "Bearer "+runToken)
	putArtReq.Header.Set("Content-Type", "text/plain")
	putArtRec := httptest.NewRecorder()
	handlers.WorkflowRun.ServeRunsHTTP(putArtRec, putArtReq)
	if putArtRec.Code != http.StatusCreated && putArtRec.Code != http.StatusOK {
		t.Fatalf("PUT /v1/runs/artifacts/report.txt status=%d body=%s", putArtRec.Code, putArtRec.Body.String())
	}

	// 4. Cache plan + PUT/GET /v1/runs/cache.
	planReq := httptest.NewRequest(http.MethodGet, "/v1/runs/cache/plan", nil)
	planReq.Header.Set("Authorization", "Bearer "+runToken)
	planRec := httptest.NewRecorder()
	handlers.WorkflowRun.ServeRunsHTTP(planRec, planReq)
	if planRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/runs/cache/plan status=%d body=%s", planRec.Code, planRec.Body.String())
	}
	putCacheReq := httptest.NewRequest(http.MethodPut, "/v1/runs/cache?key=go-mod-v1", strings.NewReader("cached-tar-bytes"))
	putCacheReq.Header.Set("Authorization", "Bearer "+runToken)
	putCacheRec := httptest.NewRecorder()
	handlers.WorkflowRun.ServeRunsHTTP(putCacheRec, putCacheReq)
	if putCacheRec.Code != http.StatusCreated && putCacheRec.Code != http.StatusOK {
		t.Fatalf("PUT /v1/runs/cache status=%d body=%s", putCacheRec.Code, putCacheRec.Body.String())
	}
	getCacheReq := httptest.NewRequest(http.MethodGet, "/v1/runs/cache?key=go-mod-v1", nil)
	getCacheReq.Header.Set("Authorization", "Bearer "+runToken)
	getCacheRec := httptest.NewRecorder()
	handlers.WorkflowRun.ServeRunsHTTP(getCacheRec, getCacheReq)
	if getCacheRec.Code != http.StatusOK || getCacheRec.Body.String() != "cached-tar-bytes" {
		t.Fatalf("GET /v1/runs/cache status=%d body=%q", getCacheRec.Code, getCacheRec.Body.String())
	}

	// Finish run with success -> promotes staged artifact so user-facing /v1/artifacts/{run_id}/report.txt serves it.
	if _, err := handlers.WorkflowRun.FinishRun(context.Background(), &corev1.FinishWorkflowRunRequest{
		RunToken:   runToken,
		Conclusion: "success",
	}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	artsResp, err := handlers.Workflow.ListRunArtifacts(alice, &corev1.ListRunArtifactsRequest{RunId: runID})
	if err != nil || len(artsResp.GetArtifacts()) != 1 || artsResp.GetArtifacts()[0].GetName() != "report.txt" {
		t.Fatalf("ListRunArtifacts = (%+v, %v)", artsResp, err)
	}
	dlReq := httptest.NewRequest(http.MethodGet, "/v1/artifacts/"+runID+"/report.txt", nil).WithContext(alice)
	dlRec := httptest.NewRecorder()
	handlers.Workflow.ServeUserArtifactHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK || dlRec.Body.String() != "build report ok" {
		t.Fatalf("GET /v1/artifacts status=%d body=%q", dlRec.Code, dlRec.Body.String())
	}

	// 5. Inbound webhook POST /v1/webhooks/acme/payment/deploy with HMAC-SHA256 & delivery-ID dedupe.
	hookBody := []byte(`{"ref":"main","deploy":"canary"}`)
	mac := hmac.New(sha256.New, []byte("super-webhook-secret"))
	mac.Write(hookBody)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	hookReq1 := httptest.NewRequest(http.MethodPost, "/v1/webhooks/acme/payment/deploy", bytes.NewReader(hookBody))
	hookReq1.Header.Set("X-Hub-Signature-256", sig)
	hookReq1.Header.Set("X-Delivery-Id", "deliv-1001")
	hookRec1 := httptest.NewRecorder()
	handlers.WorkflowRun.ServeInboundWebhookHTTP(hookRec1, hookReq1)
	if hookRec1.Code != http.StatusAccepted {
		t.Fatalf("inbound webhook #1 status=%d body=%s", hookRec1.Code, hookRec1.Body.String())
	}
	// Replay with same delivery ID -> 200 deduplicated.
	hookReq2 := httptest.NewRequest(http.MethodPost, "/v1/webhooks/acme/payment/deploy", bytes.NewReader(hookBody))
	hookReq2.Header.Set("X-Hub-Signature-256", sig)
	hookReq2.Header.Set("X-Delivery-Id", "deliv-1001")
	hookRec2 := httptest.NewRecorder()
	handlers.WorkflowRun.ServeInboundWebhookHTTP(hookRec2, hookReq2)
	if hookRec2.Code != http.StatusOK || !strings.Contains(hookRec2.Body.String(), `"deduplicated":true`) {
		t.Fatalf("inbound webhook replay status=%d body=%s", hookRec2.Code, hookRec2.Body.String())
	}

	// 6. POST /internal/scheduler-tick rejects unsigned request and accepts HMAC-signed tick.
	tickPayload, _ := json.Marshal(workflows.TickRequest{ExpiredSeqs: []int64{1}, MinActiveSeq: 2})
	badTickReq := httptest.NewRequest(http.MethodPost, "/internal/scheduler-tick", bytes.NewReader(tickPayload))
	badTickRec := httptest.NewRecorder()
	handlers.WorkflowRun.ServeSchedulerTickHTTP(badTickRec, badTickReq)
	if badTickRec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned scheduler tick status=%d, want 401", badTickRec.Code)
	}
	tickMac := hmac.New(sha256.New, []byte("doorbell-tick-secret"))
	tickMac.Write([]byte("scheduler-tick"))
	tickMac.Write([]byte{0})
	tickMac.Write(tickPayload)
	okTickReq := httptest.NewRequest(http.MethodPost, "/internal/scheduler-tick", bytes.NewReader(tickPayload))
	okTickReq.Header.Set("X-Gitslice-Scheduler-Signature", hex.EncodeToString(tickMac.Sum(nil)))
	okTickRec := httptest.NewRecorder()
	handlers.WorkflowRun.ServeSchedulerTickHTTP(okTickRec, okTickReq)
	if okTickRec.Code != http.StatusOK {
		t.Fatalf("signed scheduler tick status=%d body=%s", okTickRec.Code, okTickRec.Body.String())
	}
}

func TestWorkflowV2_RerunAndCancelLifecycle(t *testing.T) {
	mem, handlers, engine, alice := setupWorkflowV2TestEnv(t, "http://127.0.0.1:9999", "secret-rerun")
	wfYAML := `version: 2
on: [manual]
runs_on: pool
bash:
  container:
    image: golang:1.24
  run: echo hi
`
	headCommit := commitFilesToMain(t, alice, handlers, map[string]string{
		"/acme/payment/.gitslice/workflows/build.yaml": wfYAML,
	})
	projectWorkflowsAtHead(t, alice, mem, engine, headCommit)

	trig, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: "payment/build",
	})
	if err != nil || trig.GetRun() == nil {
		t.Fatalf("TriggerWorkflow: (%+v, %v)", trig, err)
	}
	run1 := trig.GetRun()

	// Cancel run 1.
	canc, err := handlers.Workflow.CancelRun(alice, &corev1.CancelRunRequest{
		RunId:  run1.GetId(),
		Reason: "user_canceled",
	})
	if err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	if canc.GetRun().GetPhase() != "completed" || canc.GetRun().GetConclusion() != "canceled" {
		t.Fatalf("unexpected canceled run: %+v", canc.GetRun())
	}

	// Rerun creates attempt 2 under the same invocation.
	rerun, err := handlers.Workflow.RerunRun(alice, &corev1.RerunRunRequest{
		RunId: run1.GetId(),
	})
	if err != nil || rerun.GetRun() == nil {
		t.Fatalf("RerunRun: (%+v, %v)", rerun, err)
	}
	run2 := rerun.GetRun()
	if run2.GetId() == run1.GetId() || run2.GetInvocationId() != run1.GetInvocationId() || run2.GetAttempt() != 2 {
		t.Fatalf("expected attempt 2 on same invocation, got run1=(id=%s inv=%s att=%d) run2=(id=%s inv=%s att=%d)",
			run1.GetId(), run1.GetInvocationId(), run1.GetAttempt(),
			run2.GetId(), run2.GetInvocationId(), run2.GetAttempt())
	}

	// Ensure objectstore import stays referenced if needed by future assertions.
	_ = objectstore.BlobKey("0")
}

func TestWorkflowV2_BuildContextScriptAndTemplateExpansion(t *testing.T) {
	// 1. Folder-relative build context resolves to account-relative logical path.
	runSrc := storage.WorkflowRunRecord{AccountID: "gitslice", Folder: "/gitslice/src"}
	if got := resolveAssignmentBuildContext(runSrc, "", "."); got != "/src" {
		t.Fatalf("resolveAssignmentBuildContext(src, '.') = %q, want /src", got)
	}
	if got := resolveAssignmentBuildContext(runSrc, "", ".gitslice"); got != "/src/.gitslice" {
		t.Fatalf("resolveAssignmentBuildContext(src, '.gitslice') = %q, want /src/.gitslice", got)
	}
	if got := resolveAssignmentBuildContext(storage.WorkflowRunRecord{AccountID: "gitslice", Folder: "/gitslice"}, "", "."); got != "/" {
		t.Fatalf("resolveAssignmentBuildContext(root, '.') = %q, want /", got)
	}
	if got := resolveAssignmentBuildContext(runSrc, "account_relative", "."); got != "/" {
		t.Fatalf("resolveAssignmentBuildContext(account_relative, '.') = %q, want /", got)
	}

	// 2. Runner assignment loads bash.script from repo tree + expands uses: template.
	mem, handlers, engine, alice := setupWorkflowV2TestEnv(t, "", "")
	commitID := commitFilesToMain(t, alice, handlers, map[string]string{
		"/acme/payment/.gitslice/ops/deploy.sh": "#!/usr/bin/env bash\necho deploying-web\n",
		"/acme/payment/.gitslice/workflows/deploy.yaml": `version: 2
on: [manual]
runs_on: pool
bash:
  container:
    image: alpine
  script: ops/deploy.sh
`,
		"/acme/payment/templates/echo-tpl.yaml": `version: 2
kind: template
inputs:
  msg:
    type: string
    default: hello-default
runs_on: pool
bash:
  container:
    image: alpine
  script: scripts/run.sh
`,
		"/acme/payment/templates/scripts/run.sh": "#!/usr/bin/env bash\necho $INPUT_MSG\n",
		"/acme/payment/.gitslice/workflows/use-tpl.yaml": `version: 2
on: [manual]
uses: //acme/payment/templates/echo-tpl
with:
  msg: from-caller
`,
	})
	rootTreeID, err := mem.Repository.RootTreeForCommit(alice, commitID)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.NewWorkflowProjector().Project(alice, projector.ProjectRequest{
		Ref:        storage.DefaultTargetRef,
		Account:    "acme",
		CommitID:   commitID,
		RootTreeID: rootTreeID,
		Full:       true,
	}); err != nil {
		t.Fatalf("Project: %v", err)
	}

	// Trigger script-backed workflow and verify RunnerService resolves script body into Command.
	trigScript, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: "payment/deploy",
	})
	if err != nil || trigScript.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(payment/deploy): (%+v, %v)", trigScript, err)
	}
	runRec, err := mem.Workflows.GetRun(alice, trigScript.GetRun().GetId())
	if err != nil {
		t.Fatal(err)
	}
	invRec, err := mem.Workflows.GetInvocation(alice, runRec.InvocationID)
	if err != nil {
		t.Fatal(err)
	}
	revRec, err := mem.Workflows.GetRevision(alice, invRec.RevisionDigest)
	if err != nil {
		t.Fatal(err)
	}
	var wfScript workflowspec.CompiledWorkflow
	if err := json.Unmarshal([]byte(revRec.CompiledSpecJSON), &wfScript); err != nil {
		t.Fatal(err)
	}
	assignScript, err := handlers.Runner.buildRunnerAssignment(alice, nil, runRec, invRec, wfScript, storage.WorkflowLeaseRecord{LeaseID: "ls_1"}, "tok_1")
	if err != nil {
		t.Fatalf("buildRunnerAssignment(script): %v", err)
	}
	if !strings.Contains(assignScript.GetCommand(), "echo deploying-web") {
		t.Fatalf("expected runner assignment to load bash.script body, got %q", assignScript.GetCommand())
	}

	// Trigger template-backed workflow and verify uses: expands to pool bash + template script + INPUT_MSG.
	trigTpl, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: "payment/use-tpl",
	})
	if err != nil || trigTpl.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(app/use-tpl): (%+v, %v)", trigTpl, err)
	}
	if trigTpl.GetRun().GetPhase() != "queued" || trigTpl.GetRun().GetExecutionTarget() != "runner" {
		t.Fatalf("expected expanded template run queued on runner, got phase=%q target=%q err=%q",
			trigTpl.GetRun().GetPhase(), trigTpl.GetRun().GetExecutionTarget(), trigTpl.GetRun().GetError())
	}
	tplRunRec, err := mem.Workflows.GetRun(alice, trigTpl.GetRun().GetId())
	if err != nil {
		t.Fatal(err)
	}
	tplInvRec, err := mem.Workflows.GetInvocation(alice, tplRunRec.InvocationID)
	if err != nil {
		t.Fatal(err)
	}
	tplRevRec, err := mem.Workflows.GetRevision(alice, tplInvRec.RevisionDigest)
	if err != nil {
		t.Fatal(err)
	}
	var wfTpl workflowspec.CompiledWorkflow
	if err := json.Unmarshal([]byte(tplRevRec.CompiledSpecJSON), &wfTpl); err != nil {
		t.Fatal(err)
	}
	assignTpl, err := handlers.Runner.buildRunnerAssignment(alice, nil, tplRunRec, tplInvRec, wfTpl, storage.WorkflowLeaseRecord{LeaseID: "ls_2"}, "tok_2")
	if err != nil {
		t.Fatalf("buildRunnerAssignment(tpl): %v", err)
	}
	if !strings.Contains(assignTpl.GetCommand(), "echo $INPUT_MSG") {
		t.Fatalf("expected template bash.script body loaded, got %q", assignTpl.GetCommand())
	}
	if assignTpl.GetEnv()["INPUT_MSG"] != "from-caller" {
		t.Fatalf("expected INPUT_MSG=from-caller, got env=%+v", assignTpl.GetEnv())
	}

	// 3. Host-exec bash shebang scripts are wrapped to invoke bash rather than /bin/sh (dash).
	wrapped := wrapBashShebangCommand("#!/usr/bin/env bash\nset -euo pipefail\necho hi\n")
	if !strings.HasPrefix(wrapped, "exec bash -s <<'__GITSLICE_BASH_SCRIPT_EOF__'\n") || !strings.Contains(wrapped, "set -euo pipefail") {
		t.Fatalf("unexpected wrapped bash shebang command:\n%s", wrapped)
	}
	plain := "echo plain"
	if got := wrapBashShebangCommand(plain); got != plain {
		t.Fatalf("plain command should remain unchanged, got %q", got)
	}

	// 4. FanOut must NEVER broadcast manual/schedule/webhook events to all workflows in an account.
	for _, targetedKind := range []string{"manual", "schedule", "webhook"} {
		if err := engine.FanOut(alice, storage.Event{
			ID:        "evt_targeted_" + targetedKind,
			AccountID: "acme",
			Kind:      targetedKind,
		}, storage.EventEntities{}, []byte(`{}`)); err != nil {
			t.Fatalf("FanOut(%s): %v", targetedKind, err)
		}
	}
	runsAfter, _, err := mem.Workflows.ListRuns(alice, storage.WorkflowRunFilter{AccountID: "acme", Limit: 50})
	if err != nil {
		t.Fatalf("ListRuns after targeted FanOut: %v", err)
	}
	for _, r := range runsAfter {
		if strings.HasPrefix(r.EventID, "evt_targeted_") {
			t.Fatalf("FanOut unexpectedly launched workflow %s for targeted event %s", r.WorkflowID, r.EventID)
		}
	}

	// 5. Scheduled BYOA agent run (TriggeredBy="system:schedule") with relative write_paths and agent.env
	// mints a valid scoped ephemeral API key via the runner's owner subject and propagates agent.env.
	agentRunner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "agent-box",
		Runtime:   "workflow",
		Version:   "v0.5.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner(agent-box): %v", err)
	}
	schedAgentWF := workflowspec.CompiledWorkflow{
		ID:           "daily-issue-resolver",
		Account:      "acme",
		Folder:       "/acme",
		Slice:        "acme/app",
		ExecutorKind: workflowspec.ExecutorAgent,
		TimeoutMS:    int64((30 * time.Minute) / time.Millisecond),
		Agent: &workflowspec.AgentSpec{
			Harness:       "agy",
			Model:         "gemini-4-neon-high",
			Role:          "writer",
			WritePaths:    []string{"app/**", "loops/**"},
			MaxChangesets: 2,
			MaxTurns:      50,
			Prompt:        "Resolve issues",
			Env: map[string]string{
				"GITSLICE_LOCAL_CI": "0",
			},
		},
	}
	schedAgentRun := storage.WorkflowRunRecord{
		ID:                "wrun_sched_agent_1",
		AccountID:         "acme",
		WorkflowID:        "daily-issue-resolver",
		InvocationID:      "winv_sched_agent_1",
		RootRunID:         "wrun_sched_agent_1",
		Folder:            "/acme",
		Action:            "agent",
		EventKind:         "schedule",
		TriggeredBy:       "system:schedule",
		ExecutionEpoch:    1,
		TargetSliceHandle: "acme/app",
	}
	agentAssign, err := handlers.Runner.buildRunnerAssignment(
		context.Background(),
		agentRunner,
		schedAgentRun,
		storage.WorkflowInvocationRecord{ID: "winv_sched_agent_1"},
		schedAgentWF,
		storage.WorkflowLeaseRecord{LeaseID: "ls_agent_1"},
		"tok_agent_1",
	)
	if err != nil {
		t.Fatalf("buildRunnerAssignment(scheduled agent): %v", err)
	}
	if agentAssign.GetAgent() == nil || strings.TrimSpace(agentAssign.GetAgent().GetEphemeralToken()) == "" {
		t.Fatalf("expected non-empty ephemeral_token for scheduled BYOA agent run, got %+v", agentAssign.GetAgent())
	}
	if agentAssign.GetEnv()["GITSLICE_LOCAL_CI"] != "0" {
		t.Fatalf("expected agent.env GITSLICE_LOCAL_CI=0 propagated, got env=%+v", agentAssign.GetEnv())
	}
}

func TestRunnerHandleWorkflowRunUpdateRejectsForeignRunnerSpoofing(t *testing.T) {
	const dispatchSecret = "wf-v2-spoof-secret"
	mem, handlers, engine, alice := setupWorkflowV2TestEnv(t, "http://127.0.0.1:9999", dispatchSecret)
	ctx := context.Background()

	// Seed a victim account workflow (runner-targeted) and a hosted workflow.
	wfRunnerYAML := `version: 2
on:
  manual: {}
runs_on:
  pool: default
bash:
  container:
    image: golang:1.24
  run: echo ok
`
	wfHostedYAML := `version: 2
on:
  manual: {}
runs_on: hosted
bash:
  runtime: go
  run: echo hosted
`
	headCommit := commitFilesToMain(t, alice, handlers, map[string]string{
		"/acme/payment/.gitslice/workflows/pool-job.yaml":   wfRunnerYAML,
		"/acme/payment/.gitslice/workflows/hosted-job.yaml": wfHostedYAML,
	})
	projectWorkflowsAtHead(t, alice, mem, engine, headCommit)

	victimRunner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "victim-runner",
		Runtime:   "workflow",
		Version:   "v0.5.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner(victim): %v", err)
	}
	mem.AddAccount("user_mallory", "mallory")
	attackerCtx := authctx.WithSubjectID(ctx, "user_mallory")
	attackerRunner, err := mem.Runners.RegisterRunner(attackerCtx, storage.RunnerInput{
		SubjectID: "user_mallory",
		Account:   "mallory",
		Name:      "attacker-runner",
		Runtime:   "workflow",
		Version:   "v0.5.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner(attacker): %v", err)
	}

	// Trigger and claim the runner-targeted run on victimRunner.
	trigRunner, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: "payment/pool-job",
	})
	if err != nil || trigRunner.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(pool-job) = (%+v, %v)", trigRunner, err)
	}
	victimRunID := trigRunner.GetRun().GetId()
	claimed, _, err := mem.Workflows.ClaimRunnerRun(ctx, victimRunID, victimRunner.GetId(), victimRunner.GetId()+"/inst", "wls_victim", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("ClaimRunnerRun: %v", err)
	}

	// Trigger and start a hosted run as well.
	trigHosted, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: "payment/hosted-job",
	})
	if err != nil || trigHosted.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(hosted-job) = (%+v, %v)", trigHosted, err)
	}
	hostedRunID := trigHosted.GetRun().GetId()
	hostedStart, err := handlers.WorkflowRun.StartRun(ctx, &corev1.StartWorkflowRunRequest{
		RunId:         hostedRunID,
		DispatcherKey: dispatchSecret,
	})
	if err != nil {
		t.Fatalf("StartRun(hosted): %v", err)
	}

	attackerConn := &runnerhub.DaemonConn{
		DaemonID: attackerRunner.GetId(),
		Instance: attackerRunner.GetId() + "/inst",
		Send:     make(chan *corev1.ServerMessage, 8),
		Done:     make(chan struct{}),
	}

	// Attacker tries to forge logs, outputs, and FinishRun(success) on victimRunner's run.
	if finished := handlers.Runner.handleWorkflowRunUpdate(ctx, attackerRunner.GetId(), attackerConn, &corev1.WorkflowRunUpdate{
		RunId:          victimRunID,
		ExecutionEpoch: int32(claimed.ExecutionEpoch),
		ClientSeq:      1,
		LogChunk:       "spoofed log\n",
		Outputs:        map[string]string{"spoof": "yes"},
		Final:          true,
		Conclusion:     "success",
		ExitCode:       0,
	}); finished {
		t.Fatalf("expected foreign runner update on victim runner run to be rejected")
	}
	gotVictim, err := mem.Workflows.GetRun(ctx, victimRunID)
	if err != nil {
		t.Fatalf("GetRun(victim): %v", err)
	}
	if gotVictim.Phase == "completed" || gotVictim.Conclusion == "success" {
		t.Fatalf("foreign runner finalized victim run: phase=%q conclusion=%q", gotVictim.Phase, gotVictim.Conclusion)
	}
	if logs, _, _, _, err := mem.Workflows.ListRunLogs(ctx, victimRunID, 0, 10); err != nil || len(logs) != 0 {
		t.Fatalf("foreign runner injected logs: %+v (err=%v)", logs, err)
	}
	if outputs, err := mem.Workflows.ListRunOutputs(ctx, victimRunID); err != nil || len(outputs) != 0 {
		t.Fatalf("foreign runner injected outputs: %+v (err=%v)", outputs, err)
	}

	// Attacker also tries to forge FinishRun(success) on the hosted run.
	if finished := handlers.Runner.handleWorkflowRunUpdate(ctx, attackerRunner.GetId(), attackerConn, &corev1.WorkflowRunUpdate{
		RunId:          hostedRunID,
		ExecutionEpoch: hostedStart.GetExecutionEpoch(),
		ClientSeq:      1,
		Final:          true,
		Conclusion:     "success",
		ExitCode:       0,
	}); finished {
		t.Fatalf("expected foreign runner update on hosted run to be rejected")
	}
	gotHosted, err := mem.Workflows.GetRun(ctx, hostedRunID)
	if err != nil {
		t.Fatalf("GetRun(hosted): %v", err)
	}
	if gotHosted.Phase == "completed" || gotHosted.Conclusion == "success" {
		t.Fatalf("foreign runner finalized hosted run: phase=%q conclusion=%q", gotHosted.Phase, gotHosted.Conclusion)
	}

	// Legitimate owning runner can still stream logs and complete its assigned run.
	victimConn := &runnerhub.DaemonConn{
		DaemonID: victimRunner.GetId(),
		Instance: victimRunner.GetId() + "/inst",
		Send:     make(chan *corev1.ServerMessage, 8),
		Done:     make(chan struct{}),
	}
	if finished := handlers.Runner.handleWorkflowRunUpdate(ctx, victimRunner.GetId(), victimConn, &corev1.WorkflowRunUpdate{
		RunId:          victimRunID,
		ExecutionEpoch: int32(claimed.ExecutionEpoch),
		ClientSeq:      1,
		LogChunk:       "real log\n",
		Final:          true,
		Conclusion:     "success",
		ExitCode:       0,
	}); !finished {
		t.Fatalf("expected owning runner update to finish assigned run")
	}
	gotVictim, err = mem.Workflows.GetRun(ctx, victimRunID)
	if err != nil || gotVictim.Phase != "completed" || gotVictim.Conclusion != "success" {
		t.Fatalf("owning runner final state = (%+v, %v), want completed/success", gotVictim, err)
	}
}

func TestWorkflowRunReadFileAndListDirectoryEnforceFolderAndSliceCheckoutScope(t *testing.T) {
	const dispatchSecret = "wf-v2-scope-secret"
	mem, handlers, engine, alice := setupWorkflowV2TestEnv(t, "http://127.0.0.1:9999", dispatchSecret)
	ctx := context.Background()

	// Seed a folder-scoped workflow in /acme/payment/public-lib and a private sibling folder /acme/payment/private-ops.
	wfYAML := `version: 2
on:
  manual: {}
runs_on: hosted
bash:
  runtime: go
  checkout: folder
  run: echo ok
`
	headCommit := commitFilesToMain(t, alice, handlers, map[string]string{
		"/acme/payment/public-lib/.gitslice/workflows/check.yaml": wfYAML,
		"/acme/payment/public-lib/pub.txt":                        "public data\n",
		"/acme/payment/private-ops/secret.txt":                    "top secret\n",
	})
	projectWorkflowsAtHead(t, alice, mem, engine, headCommit)

	trig, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: "payment/public-lib/check",
	})
	if err != nil || trig.GetRun() == nil {
		t.Fatalf("TriggerWorkflow = (%+v, %v)", trig, err)
	}
	started, err := handlers.WorkflowRun.StartRun(ctx, &corev1.StartWorkflowRunRequest{
		RunId:         trig.GetRun().GetId(),
		DispatcherKey: dispatchSecret,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	tok := started.GetRunToken()

	// Reading within /acme/payment/public-lib succeeds.
	okRead, err := handlers.WorkflowRun.ReadFile(ctx, &corev1.WorkflowReadFileRequest{
		RunToken: tok,
		Path:     "pub.txt",
	})
	if err != nil || !okRead.GetFound() || string(okRead.GetContent()) != "public data\n" {
		t.Fatalf("ReadFile(in-folder) = (%+v, %v)", okRead, err)
	}
	okList, err := handlers.WorkflowRun.ListDirectory(ctx, &corev1.WorkflowListDirectoryRequest{
		RunToken: tok,
		Path:     "/acme/payment/public-lib",
	})
	if err != nil || !okList.GetFound() {
		t.Fatalf("ListDirectory(in-folder) = (%+v, %v)", okList, err)
	}

	// Reading or listing sibling /acme/payment/private-ops (absolute or via ..) or ancestor is denied.
	for _, badPath := range []string{"/acme/payment/private-ops/secret.txt", "../private-ops/secret.txt", "/acme/payment", "/acme"} {
		if _, err := handlers.WorkflowRun.ReadFile(ctx, &corev1.WorkflowReadFileRequest{
			RunToken: tok,
			Path:     badPath,
		}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("ReadFile(%q) code = %v, want PermissionDenied", badPath, status.Code(err))
		}
		if _, err := handlers.WorkflowRun.ListDirectory(ctx, &corev1.WorkflowListDirectoryRequest{
			RunToken: tok,
			Path:     badPath,
		}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("ListDirectory(%q) code = %v, want PermissionDenied", badPath, status.Code(err))
		}
	}

	// Slice-bound run restricts ReadFile/ListDirectory strictly to CheckoutPrefixesJSON
	// even when run.Folder is an ancestor (/acme) and wf.Bash.Checkout == "account".
	boundRun, err := mem.Workflows.GetRun(ctx, trig.GetRun().GetId())
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	baseInv, err := mem.Workflows.GetInvocation(ctx, boundRun.InvocationID)
	if err != nil {
		t.Fatalf("GetInvocation: %v", err)
	}
	boundInv := baseInv
	boundInv.ID = "winv_slice_bound_scope_1"
	boundInv.InvocationKey = "slice-bound-scope-1"
	boundInv, _, err = mem.Workflows.CreateOrGetInvocation(ctx, boundInv)
	if err != nil {
		t.Fatalf("CreateOrGetInvocation(slice-bound): %v", err)
	}
	boundRun.ID = "wrun_slice_bound_scope_1"
	boundRun.RootRunID = boundRun.ID
	boundRun.InvocationID = boundInv.ID
	boundRun.Folder = "/acme"
	boundRun.CheckoutPrefixesJSON = `["/acme/payment/public-lib"]`
	boundRun.ExecutionTarget = "hosted"
	boundRun.Phase = "queued"
	boundRun.Conclusion = "none"
	boundRun.ExecutionEpoch = 0
	if err := mem.Workflows.CreateRootRun(ctx, boundRun); err != nil {
		t.Fatalf("CreateRootRun(slice-bound): %v", err)
	}
	startedBound, _, err := mem.Workflows.StartHostedRun(ctx, boundRun.ID, "wls_slice_bound_scope_1", 0, time.Hour)
	if err != nil {
		t.Fatalf("StartHostedRun(slice-bound): %v", err)
	}
	boundTok, _, err := handlers.WorkflowRun.mintRunTokenFor(startedBound, boundInv, workflowspec.CompiledWorkflow{
		Account: "acme",
		Folder:  "/acme",
		Bash:    &workflowspec.BashSpec{Checkout: "account"},
	})
	if err != nil {
		t.Fatalf("mintRunTokenFor: %v", err)
	}
	if res, err := handlers.WorkflowRun.ReadFile(ctx, &corev1.WorkflowReadFileRequest{
		RunToken: boundTok,
		Path:     "/acme/payment/public-lib/pub.txt",
	}); err != nil || !res.GetFound() {
		t.Fatalf("slice-bound ReadFile(allowed) = (%+v, %v)", res, err)
	}
	if _, err := handlers.WorkflowRun.ReadFile(ctx, &corev1.WorkflowReadFileRequest{
		RunToken: boundTok,
		Path:     "/acme/payment/private-ops/secret.txt",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("slice-bound ReadFile(outside prefix) code = %v, want PermissionDenied", status.Code(err))
	}
}

func TestTriggerWorkflowEnforcesAuthBeforeIdempotencyAndValidatesChangeset(t *testing.T) {
	mem, handlers, engine, alice := setupWorkflowV2TestEnv(t, "http://127.0.0.1:9999", "test-dispatch-secret")
	mallory := asUser(t, handlers, "user_mallory", "mallory")

	wfYAML := `version: 2
on:
  manual: {}
runs_on: hosted
bash:
  runtime: go
  checkout: none
  run: echo ok
`
	headCommit := commitFilesToMain(t, alice, handlers, map[string]string{
		"/acme/payment/.gitslice/workflows/deploy.yaml": wfYAML,
	})
	projectWorkflowsAtHead(t, alice, mem, engine, headCommit)

	// 1. Alice triggers a manual workflow in private account acme with an idempotency key.
	trig, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:        "acme",
		WorkflowId:     "payment/deploy",
		IdempotencyKey: "idem-secret-run-1",
	})
	if err != nil || trig.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(alice): (%+v, %v)", trig, err)
	}

	// 2. Unauthorized caller (mallory) MUST NOT obtain the deduplicated run via idempotency_key.
	if resp, err := handlers.Workflow.TriggerWorkflow(mallory, &corev1.TriggerWorkflowRequest{
		Account:        "acme",
		WorkflowId:     "payment/deploy",
		IdempotencyKey: "idem-secret-run-1",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("TriggerWorkflow(mallory, matching idempotency_key) = (%+v, %v), want PermissionDenied", resp, err)
	}

	// 3. Create a private changeset owned by mallory in account mallory, and a valid changeset by alice in acme.
	malloryHead, err := handlers.Repository.GetRef(mallory, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatalf("GetRef(mallory): %v", err)
	}
	malloryCS, err := handlers.Changeset.CreateChangeset(mallory, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "mallory", Slice: "home"},
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   malloryHead.GetCommitId(),
		Title:          "mallory private draft",
		Description:    "private",
	})
	if err != nil {
		t.Fatalf("CreateChangeset(mallory): %v", err)
	}
	// Alice cannot attach mallory's private changeset (unauthorized) to an acme manual run.
	if resp, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:     "acme",
		WorkflowId:  "payment/deploy",
		ChangesetId: malloryCS.GetId(),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("TriggerWorkflow(alice, mallory private changeset) = (%+v, %v), want PermissionDenied", resp, err)
	}

	// Even when alice has read access to a cross-account public slice changeset, cross-account changeset_id MUST be rejected.
	mem.PutSlice(&corev1.SliceRef{Account: "mallory", Slice: "pub"}, []string{"/mallory/pub"}, "public")
	malloryPubCS, err := handlers.Changeset.CreateChangeset(mallory, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "mallory", Slice: "pub"},
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   malloryHead.GetCommitId(),
		Title:          "mallory public draft",
	})
	if err != nil {
		t.Fatalf("CreateChangeset(mallory/pub): %v", err)
	}
	if resp, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:     "acme",
		WorkflowId:  "payment/deploy",
		ChangesetId: malloryPubCS.GetId(),
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("TriggerWorkflow(alice, cross-account readable changeset) = (%+v, %v), want InvalidArgument", resp, err)
	}

	// 4. Same-account authorized changeset_id succeeds and deduplicates cleanly for alice.
	acmeCS, err := handlers.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   headCommit,
		Title:          "acme draft",
	})
	if err != nil {
		t.Fatalf("CreateChangeset(acme): %v", err)
	}
	trigCS, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:        "acme",
		WorkflowId:     "payment/deploy",
		ChangesetId:    acmeCS.GetId(),
		IdempotencyKey: "idem-cs-run-2",
	})
	if err != nil || trigCS.GetRun() == nil || trigCS.GetRun().GetChangesetId() != acmeCS.GetId() {
		t.Fatalf("TriggerWorkflow(alice, same-account changeset) = (%+v, %v)", trigCS, err)
	}
	trigCSDedupe, err := handlers.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:        "acme",
		WorkflowId:     "payment/deploy",
		ChangesetId:    acmeCS.GetId(),
		IdempotencyKey: "idem-cs-run-2",
	})
	if err != nil || !trigCSDedupe.GetDeduplicated() || trigCSDedupe.GetRun().GetId() != trigCS.GetRun().GetId() {
		t.Fatalf("TriggerWorkflow(alice, same-account dedupe) = (%+v, %v)", trigCSDedupe, err)
	}
}
