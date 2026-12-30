package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestWorkflowSecretBindingsInjectsAliasedSecretAndMasks verifies that map-form
// `secrets: { GITHUB_TOKEN: GITSLICE_MIRROR }` injects the folder secret value
// under the bound slot alias (`GITHUB_TOKEN`) for both hosted StartRun and
// runner assignments, while preserving secret redaction (`SecretEnv` and
// `ConfidentialCache`).
func TestWorkflowSecretBindingsInjectsAliasedSecretAndMasks(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	mem, handlers, engine, aliceCtx := setupWorkflowV2TestEnv(t, dispatchSrv.URL, "secret-bind-key")
	mem.AddAccountRole("user_alice", "acme", "owner")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	sliceObj, err := handlers.Slice.ResolveSlice(aliceCtx, &corev1.ResolveSliceRequest{Ref: sliceRef})
	if err != nil {
		t.Fatalf("ResolveSlice: %v", err)
	}
	if _, err := handlers.Secret.CreateSecret(aliceCtx, &corev1.CreateSecretRequest{
		Account: "acme",
		Name:    "GITSLICE_MIRROR",
		Value:   "ghp_live_mirror_token_xyz",
		Scope:   &corev1.SecretScope{Paths: []string{"/acme/payment"}},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	baseCommit := commitFilesToMain(t, aliceCtx, handlers, map[string]string{
		"/acme/payment/templates/github-actions-ci.yaml": `version: 2
kind: template
secrets: [GITHUB_TOKEN]
runs_on: hosted
worker:
  entry: index.js
`,
		"/acme/payment/templates/index.js": "export default { async onEvent() {} };\n",
		"/acme/payment/.gitslice/workflows/github-ci.yaml": `version: 2
on:
  changeset.mirrored:
    mirror_required: true
checks:
  github-ci:
    required: true
secrets:
  GITHUB_TOKEN: GITSLICE_MIRROR
uses: //acme/payment/templates/github-actions-ci
`,
		"/acme/payment/app.go": "package payment\nconst V = 1\n",
	})
	projectWorkflowsAtHead(t, aliceCtx, mem, engine, baseCommit)

	cs, err := handlers.Changeset.CreateChangeset(aliceCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommit,
		Title:          "secret bindings test",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	blobResp, err := handlers.Blob.UploadBlob(aliceCtx, &corev1.UploadBlobRequest{
		Data:  []byte("package payment\nconst V = 2\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob: %v", err)
	}
	ps, err := handlers.Changeset.UpdateChangeset(aliceCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/app.go",
			BlobId:      blobResp.GetBlobId(),
			ContentHash: blobResp.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	cs, _ = handlers.Changeset.GetChangeset(aliceCtx, &corev1.GetChangesetRequest{ChangesetId: cs.GetId()})

	entities := storage.EventEntities{Changeset: cs, Slice: sliceObj}
	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_secbind_0",
		Kind:           storage.EventChangesetUpdated,
		AccountID:      "acme",
		ActorSubjectID: "user_alice",
		SliceID:        sliceObj.GetId(),
		ChangesetID:    cs.GetId(),
		PatchsetID:     ps.GetId(),
		CommitID:       baseCommit,
		TargetRef:      storage.DefaultTargetRef,
	}, entities, nil); err != nil {
		t.Fatalf("FanOut(changeset.updated): %v", err)
	}
	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_secbind_1",
		Kind:           storage.EventChangesetMirrored,
		AccountID:      "acme",
		ActorSubjectID: "user_alice",
		SliceID:        sliceObj.GetId(),
		ChangesetID:    cs.GetId(),
		PatchsetID:     ps.GetId(),
		CommitID:       baseCommit,
		TargetRef:      storage.DefaultTargetRef,
	}, entities, nil); err != nil {
		t.Fatalf("FanOut(changeset.mirrored): %v", err)
	}

	runs, _, err := mem.Workflows.ListRuns(aliceCtx, storage.WorkflowRunFilter{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		Limit:       10,
	})
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns = (%+v, %v), want 1 run", runs, err)
	}

	// 1. Hosted StartRun MUST inject GITHUB_TOKEN (and NOT leak the raw folder secret name).
	started, err := handlers.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId:         runs[0].ID,
		DispatcherKey: "secret-bind-key",
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if got := started.GetSecrets()["GITHUB_TOKEN"]; got != "ghp_live_mirror_token_xyz" {
		t.Fatalf("StartRun secrets[GITHUB_TOKEN] = %q, want ghp_live_mirror_token_xyz (all=%v)", got, started.GetSecrets())
	}
	if _, leaked := started.GetSecrets()["GITSLICE_MIRROR"]; leaked {
		t.Fatalf("StartRun secrets should bind only slot GITHUB_TOKEN, got %v", started.GetSecrets())
	}

	// 2. Runner assignment MUST inject GITHUB_TOKEN into Env, list GITHUB_TOKEN in SecretEnv,
	//    and mark ConfidentialCache=true.
	inv, err := mem.Workflows.GetInvocation(aliceCtx, runs[0].InvocationID)
	if err != nil {
		t.Fatalf("GetInvocation: %v", err)
	}
	runnerWF := workflowspec.CompiledWorkflow{
		Account:        "acme",
		Folder:         "/acme/payment",
		ID:             "payment/runner-bind",
		Secrets:        []string{"GITSLICE_MIRROR"},
		SecretBindings: map[string]string{"GITHUB_TOKEN": "GITSLICE_MIRROR"},
		Egress:         workflowspec.EgressHTTPGate,
	}
	assign, err := handlers.Runner.buildRunnerAssignment(aliceCtx, nil, runs[0], inv, runnerWF, storage.WorkflowLeaseRecord{LeaseID: "wls_bind"}, "tok_bind")
	if err != nil {
		t.Fatalf("buildRunnerAssignment: %v", err)
	}
	if got := assign.GetEnv()["GITHUB_TOKEN"]; got != "ghp_live_mirror_token_xyz" {
		t.Fatalf("runner Env[GITHUB_TOKEN] = %q, want ghp_live_mirror_token_xyz", got)
	}
	if !slices.Contains(assign.GetSecretEnv(), "GITHUB_TOKEN") {
		t.Fatalf("runner SecretEnv = %v, want GITHUB_TOKEN for log masking", assign.GetSecretEnv())
	}
	if !assign.GetConfidentialCache() {
		t.Fatalf("expected ConfidentialCache=true when aliased secret is injected")
	}

	// 3. FinishRun on workflow-mode (default, no `from: explicit`) uses: template check
	//    MUST mark payment/github-ci as passed automatically!
	if _, err := handlers.WorkflowRun.FinishRun(context.Background(), &corev1.FinishWorkflowRunRequest{
		RunToken:   started.GetRunToken(),
		Conclusion: "success",
	}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	checksResp, err := handlers.Check.ListChecks(aliceCtx, &corev1.ListChecksRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
	})
	if err != nil || len(checksResp.GetChecks()) != 1 || checksResp.GetChecks()[0].GetStatus() != "passed" {
		t.Fatalf("ListChecks after FinishRun(success) = (%+v, %v), want payment/github-ci=passed", checksResp.GetChecks(), err)
	}
}

type failingSecretSliceStore struct {
	storage.SliceStore
	err error
}

func (s *failingSecretSliceStore) SecretValuesAt(context.Context, string) (map[string]string, error) {
	return nil, s.err
}

func TestWorkflowMissingDeclaredSecretsFailClosedPreLaunch(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	mem, handlers, engine, aliceCtx := setupWorkflowV2TestEnv(t, dispatchSrv.URL, "secret-fail-closed-key")
	mem.AddAccountRole("user_alice", "acme", "owner")

	baseCommit := commitFilesToMain(t, aliceCtx, handlers, map[string]string{
		"/acme/payment/.gitslice/workflows/runner-seo.yaml": `version: 2
on: [manual]
secrets: [GSC_SERVICE_ACCOUNT_JSON]
runs_on:
  labels: [ci]
bash:
  container:
    image: alpine
  checkout: none
  run: "echo should-not-run"
`,
		"/acme/payment/.gitslice/workflows/hosted-seo.yaml": `version: 2
on: [manual]
secrets: [GSC_SERVICE_ACCOUNT_JSON]
runs_on: hosted
worker:
  entry: index.js
`,
		"/acme/payment/.gitslice/index.js": "export default { async onEvent() {} };\n",
	})
	projectWorkflowsAtHead(t, aliceCtx, mem, engine, baseCommit)

	// 1. Runner dispatch: missing declared secret fails closed pre-launch (infra_error/config_error)
	//    without sending an assignment to the runner.
	runner, err := mem.Runners.RegisterRunner(aliceCtx, storage.RunnerInput{
		SubjectID: optionalSubject(aliceCtx), Account: "acme", Name: "seo-runner", Runtime: workflowRunnerRuntime, Version: "0.5.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	if _, err := handlers.Runner.SetRunnerLabels(aliceCtx, &corev1.SetRunnerLabelsRequest{
		RunnerId: runner.GetId(), Labels: []string{"ci"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels: %v", err)
	}
	trigRunner, err := handlers.Workflow.TriggerWorkflow(aliceCtx, &corev1.TriggerWorkflowRequest{
		Account: "acme", WorkflowId: "payment/runner-seo",
	})
	if err != nil || trigRunner.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(runner-seo): (%+v, %v)", trigRunner, err)
	}
	runnerRunID := trigRunner.GetRun().GetId()

	conn := handlers.Runner.hub.RegisterDaemon(runner.GetId(), "inst-seo", 2)
	defer handlers.Runner.hub.UnregisterDaemon(conn)
	handlers.Runner.dispatchQueuedForRunner(aliceCtx, runner.GetId(), conn)

	select {
	case msg := <-conn.Send:
		t.Fatalf("runner unexpectedly received assignment despite missing declared secret: %+v", msg)
	case <-time.After(50 * time.Millisecond):
	}

	gotRunnerRun, err := mem.Workflows.GetRun(aliceCtx, runnerRunID)
	if err != nil {
		t.Fatalf("GetRun(runner-seo): %v", err)
	}
	if gotRunnerRun.Phase != "completed" || gotRunnerRun.Conclusion != "infra_error" || gotRunnerRun.Reason != "config_error" {
		t.Fatalf("runner run = (phase=%q conclusion=%q reason=%q err=%q), want completed/infra_error/config_error",
			gotRunnerRun.Phase, gotRunnerRun.Conclusion, gotRunnerRun.Reason, gotRunnerRun.ErrorMessage)
	}
	if !strings.Contains(gotRunnerRun.ErrorMessage, "GSC_SERVICE_ACCOUNT_JSON") || !strings.Contains(gotRunnerRun.ErrorMessage, "/acme/payment") {
		t.Fatalf("runner run error = %q, want secret name and folder", gotRunnerRun.ErrorMessage)
	}

	// 2. Hosted StartRun: missing declared secret fails closed pre-launch (infra_error/config_error)
	//    and returns FailedPrecondition naming the missing secret and folder.
	trigHosted, err := handlers.Workflow.TriggerWorkflow(aliceCtx, &corev1.TriggerWorkflowRequest{
		Account: "acme", WorkflowId: "payment/hosted-seo",
	})
	if err != nil || trigHosted.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(hosted-seo): (%+v, %v)", trigHosted, err)
	}
	hostedRunID := trigHosted.GetRun().GetId()

	if _, err := handlers.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId:         hostedRunID,
		DispatcherKey: "secret-fail-closed-key",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("StartRun with missing secret err = %v, want FailedPrecondition", err)
	} else if !strings.Contains(err.Error(), "GSC_SERVICE_ACCOUNT_JSON") || !strings.Contains(err.Error(), "/acme/payment") {
		t.Fatalf("StartRun error = %q, want secret name and folder", err.Error())
	}

	gotHostedRun, err := mem.Workflows.GetRun(aliceCtx, hostedRunID)
	if err != nil {
		t.Fatalf("GetRun(hosted-seo): %v", err)
	}
	if gotHostedRun.Phase != "completed" || gotHostedRun.Conclusion != "infra_error" || gotHostedRun.Reason != "config_error" {
		t.Fatalf("hosted run = (phase=%q conclusion=%q reason=%q err=%q), want completed/infra_error/config_error",
			gotHostedRun.Phase, gotHostedRun.Conclusion, gotHostedRun.Reason, gotHostedRun.ErrorMessage)
	}
	if !strings.Contains(gotHostedRun.ErrorMessage, "GSC_SERVICE_ACCOUNT_JSON") || !strings.Contains(gotHostedRun.ErrorMessage, "/acme/payment") {
		t.Fatalf("hosted run error = %q, want secret name and folder", gotHostedRun.ErrorMessage)
	}

	// 3. SecretValuesAt errors when canInjectRunSecrets is true must also fail closed on both paths.
	origRunnerSlices := handlers.Runner.Slices
	origWorkflowRunSlices := handlers.WorkflowRun.Slices
	failingSlices := &failingSecretSliceStore{SliceStore: mem.Slices, err: errors.New("kms decrypt unavailable")}
	handlers.Runner.Slices = failingSlices
	handlers.WorkflowRun.Slices = failingSlices
	defer func() {
		handlers.Runner.Slices = origRunnerSlices
		handlers.WorkflowRun.Slices = origWorkflowRunSlices
	}()

	invRunner, err := mem.Workflows.GetInvocation(aliceCtx, gotRunnerRun.InvocationID)
	if err != nil {
		t.Fatalf("GetInvocation(runner-seo): %v", err)
	}
	seoWF := workflowspec.CompiledWorkflow{
		Account: "acme",
		Folder:  "/acme/payment",
		ID:      "payment/runner-seo",
		Secrets: []string{"GSC_SERVICE_ACCOUNT_JSON"},
		Egress:  workflowspec.EgressHTTPGate,
	}
	if _, err := handlers.Runner.buildRunnerAssignment(aliceCtx, nil, gotRunnerRun, invRunner, seoWF, storage.WorkflowLeaseRecord{LeaseID: "wls_err"}, "tok_err"); err == nil {
		t.Fatalf("buildRunnerAssignment succeeded despite SecretValuesAt error")
	} else if !strings.Contains(err.Error(), "kms decrypt unavailable") || !strings.Contains(err.Error(), "/acme/payment") {
		t.Fatalf("buildRunnerAssignment error = %q, want store error and folder", err.Error())
	}

	trigHostedErr, err := handlers.Workflow.TriggerWorkflow(aliceCtx, &corev1.TriggerWorkflowRequest{
		Account: "acme", WorkflowId: "payment/hosted-seo",
	})
	if err != nil || trigHostedErr.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(hosted-seo #2): (%+v, %v)", trigHostedErr, err)
	}
	if _, err := handlers.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId:         trigHostedErr.GetRun().GetId(),
		DispatcherKey: "secret-fail-closed-key",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("StartRun with SecretValuesAt error = %v, want FailedPrecondition", err)
	} else if !strings.Contains(err.Error(), "kms decrypt unavailable") || !strings.Contains(err.Error(), "/acme/payment") {
		t.Fatalf("StartRun store error = %q, want store error and folder", err.Error())
	}

	// 4. Secretless runs (canInjectRunSecrets == false, e.g. untrusted or preview) must still launch
	//    with empty secrets even when declared secrets are missing or SecretValuesAt would error.
	untrustedInv := invRunner
	untrustedInv.TrustLevel = "untrusted"
	assignSecretless, err := handlers.Runner.buildRunnerAssignment(aliceCtx, nil, gotRunnerRun, untrustedInv, seoWF, storage.WorkflowLeaseRecord{LeaseID: "wls_untrusted"}, "tok_untrusted")
	if err != nil {
		t.Fatalf("untrusted buildRunnerAssignment should preserve secretless run, got err: %v", err)
	}
	if _, ok := assignSecretless.GetEnv()["GSC_SERVICE_ACCOUNT_JSON"]; ok || len(assignSecretless.GetSecretEnv()) != 0 {
		t.Fatalf("untrusted assignment unexpectedly injected secrets: env=%v secretEnv=%v", assignSecretless.GetEnv(), assignSecretless.GetSecretEnv())
	}
}
