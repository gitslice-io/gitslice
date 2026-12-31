package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

func TestLandQueueRPCsAuthzAndLifecycle(t *testing.T) {
	mem, h := newMemoryHandlers()
	defer func() { _ = h.LandQueue.Close(context.Background()) }()

	alice := asUser(t, h, "user_alice", "alice")
	bob := asUser(t, h, "user_bob", "bobby")
	outsider := asUser(t, h, "user_outsider", "outsider")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "lqorg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{
		Account: "lqorg", Username: "bobby", Role: "reader",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{
		Account: "lqorg", Accept: true,
	}); err != nil {
		t.Fatal(err)
	}

	sliceRef := &corev1.SliceRef{Account: "lqorg", Slice: "app"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref: sliceRef, IncludedPaths: []string{"/lqorg/app"}, Visibility: "private",
	}); err != nil {
		t.Fatal(err)
	}
	baseCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/lqorg/app/README.md", "# app\n")

	// Create a draft changeset by alice.
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, baseCommit, "add main", "/lqorg/app/main.go", "package app\n")

	// Reader (bob) and outsider cannot EnqueueLand or CancelLand.
	if _, err := h.Changeset.EnqueueLand(bob, &corev1.EnqueueLandRequest{ChangesetId: cs.Id}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("reader EnqueueLand err = %v, want PermissionDenied", err)
	}
	if _, err := h.Changeset.EnqueueLand(outsider, &corev1.EnqueueLandRequest{ChangesetId: cs.Id}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider EnqueueLand err = %v, want PermissionDenied", err)
	}
	if _, err := h.Changeset.CancelLand(bob, &corev1.CancelLandRequest{ChangesetId: cs.Id}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("reader CancelLand err = %v, want PermissionDenied", err)
	}

	// Owner alice enqueues and lands via EnqueueLand.
	enqueued, err := h.Changeset.EnqueueLand(alice, &corev1.EnqueueLandRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
		AutoMerge:                 true,
		WaitForChecks:             true,
	})
	if err != nil {
		t.Fatalf("EnqueueLand: %v", err)
	}
	if enqueued.GetId() == "" || enqueued.GetChangesetId() != cs.Id || !enqueued.GetAutoMerge() || !enqueued.GetWaitForChecks() {
		t.Fatalf("unexpected EnqueueLand response: %+v", enqueued)
	}

	// Wait for background lane worker to land.
	deadline := time.Now().Add(5 * time.Second)
	var latest *corev1.LandQueueEntry
	for time.Now().Before(deadline) {
		got, err := h.Changeset.GetLandStatus(bob, &corev1.GetLandStatusRequest{ChangesetId: cs.Id})
		if err != nil {
			t.Fatalf("reader GetLandStatus(changeset_id): %v", err)
		}
		latest = got
		if got.GetState() == "landed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if latest == nil || latest.GetState() != "landed" {
		t.Fatalf("expected landed entry, got %+v", latest)
	}

	// GetLandStatus by entry_id succeeds for reader and fails for outsider.
	byID, err := h.Changeset.GetLandStatus(bob, &corev1.GetLandStatusRequest{EntryId: enqueued.GetId()})
	if err != nil || byID.GetId() != enqueued.GetId() {
		t.Fatalf("reader GetLandStatus(entry_id) = %+v, %v", byID, err)
	}
	if _, err := h.Changeset.GetLandStatus(outsider, &corev1.GetLandStatusRequest{EntryId: enqueued.GetId()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider GetLandStatus(entry_id) err = %v, want PermissionDenied", err)
	}

	// ListLandQueue succeeds for reader (with include_terminal=true) and fails for outsider.
	listed, err := h.Changeset.ListLandQueue(bob, &corev1.ListLandQueueRequest{
		Slice:           sliceRef,
		IncludeTerminal: true,
	})
	if err != nil || len(listed.GetEntries()) != 1 || listed.GetEntries()[0].GetId() != enqueued.GetId() {
		t.Fatalf("reader ListLandQueue = %+v, %v", listed, err)
	}
	if _, err := h.Changeset.ListLandQueue(outsider, &corev1.ListLandQueueRequest{Slice: sliceRef}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider ListLandQueue err = %v, want PermissionDenied", err)
	}
}

func TestLandQueueWaitForChecksAndCancelLand(t *testing.T) {
	mem, h := newMemoryHandlers()
	defer func() { _ = h.LandQueue.Close(context.Background()) }()

	alice := asUser(t, h, "user_alice", "alice")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "waitorg"}); err != nil {
		t.Fatal(err)
	}
	sliceRef := &corev1.SliceRef{Account: "waitorg", Slice: "svc"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref: sliceRef, IncludedPaths: []string{"/waitorg/svc"}, Visibility: "private",
	}); err != nil {
		t.Fatal(err)
	}
	// Configure a required check via unified v2 .gitslice/config.yaml!
	baseCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/waitorg/svc/.gitslice/config.yaml", `version: 2
checks:
  ci:
    required: true
    runs_on: pool
    container:
      image: alpine
    run: echo ok
`)

	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, baseCommit, "wait test", "/waitorg/svc/a.go", "package svc\n")
	// Claim the auto-queued check run so it is actively running while wait_for_checks holds the entry queued.
	runs, _, err := mem.Workflows.ListRuns(alice, storage.WorkflowRunFilter{
		AccountID:   "waitorg",
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		Limit:       10,
	})
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns = (%d, %v), want 1 queued check run", len(runs), err)
	}
	claimed, _, err := mem.Workflows.ClaimRunnerRun(alice, runs[0].ID, "rnr_wait", "rnr_wait/inst1", "wls_wait", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("ClaimRunnerRun: %v", err)
	}

	if _, err := h.Changeset.EnqueueLand(alice, &corev1.EnqueueLandRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
		WaitForChecks:             true,
	}); err != nil {
		t.Fatalf("EnqueueLand(wait_for_checks): %v", err)
	}

	// Give the lane worker a moment to run validation; it MUST NOT evict while check is running.
	time.Sleep(150 * time.Millisecond)
	mid, err := h.Changeset.GetLandStatus(alice, &corev1.GetLandStatusRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatalf("GetLandStatus: %v", err)
	}
	if mid.GetState() == "evicted" || mid.GetState() == "errored" {
		t.Fatalf("expected entry to stay queued while check is running, got %+v", mid)
	}

	// CancelLand cancels the waiting entry cleanly.
	canceled, err := h.Changeset.CancelLand(alice, &corev1.CancelLandRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatalf("CancelLand: %v", err)
	}
	if canceled.GetState() != "canceled" {
		t.Fatalf("CancelLand state = %q, want canceled", canceled.GetState())
	}

	// Now pass the check, re-enqueue, and verify it lands!
	exitZero := 0
	if _, err := mem.Workflows.FinishRunAndPromoteStaged(alice, claimed.ID, claimed.ExecutionEpoch, "success", "", &exitZero); err != nil {
		t.Fatalf("FinishRunAndPromoteStaged: %v", err)
	}
	finished, err := mem.Workflows.GetRun(alice, claimed.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	h.Workflow.Engine.OnRunFinalized(alice, finished)

	if _, err := h.Changeset.EnqueueLand(alice, &corev1.EnqueueLandRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
		WaitForChecks:             true,
	}); err != nil {
		t.Fatalf("re-EnqueueLand: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := h.Changeset.GetLandStatus(alice, &corev1.GetLandStatusRequest{ChangesetId: cs.Id})
		if err == nil && got.GetState() == "landed" {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	got, _ := h.Changeset.GetLandStatus(alice, &corev1.GetLandStatusRequest{ChangesetId: cs.Id})
	t.Fatalf("expected re-enqueued entry to land after check passed, got %+v", got)
}

func TestEnrollAgentAndSameAccountRunnerRouting(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "user_alice", "alice")
	bob := asUser(t, h, "user_bob", "bobby")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "enrollorg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{
		Account: "enrollorg", Username: "bobby", Role: "writer",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{
		Account: "enrollorg", Accept: true,
	}); err != nil {
		t.Fatal(err)
	}

	sliceRef := &corev1.SliceRef{Account: "enrollorg", Slice: "api"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref: sliceRef, IncludedPaths: []string{"/enrollorg/api"}, Visibility: "private",
	}); err != nil {
		t.Fatal(err)
	}
	otherRef := &corev1.SliceRef{Account: "enrollorg", Slice: "billing"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref: otherRef, IncludedPaths: []string{"/enrollorg/billing"}, Visibility: "private",
	}); err != nil {
		t.Fatal(err)
	}

	// Non-admin writer (bob) cannot enroll an agent.
	if _, err := h.Auth.EnrollAgent(bob, &corev1.EnrollAgentRequest{
		Account: "enrollorg", Name: "bot-a",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("writer EnrollAgent err = %v, want PermissionDenied", err)
	}

	// Owner alice enrolls an account-owned agent directly in enrollorg with scoped key!
	enrolled, err := h.Auth.EnrollAgent(alice, &corev1.EnrollAgentRequest{
		Account:          "enrollorg",
		Name:             "ci-bot",
		DisplayName:      "CI Bot",
		Role:             "contributor",
		Slices:           []string{"enrollorg:api"},
		WritePaths:       []string{"/enrollorg/api/src/**"},
		MaxChangesets:    2,
		ExpiresInSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("EnrollAgent: %v", err)
	}
	if enrolled.GetAgentSubjectId() == "" || enrolled.GetUsername() != "ci-bot" || enrolled.GetAccount() != "enrollorg" || enrolled.GetRole() != "contributor" {
		t.Fatalf("unexpected EnrollAgent response: %+v", enrolled)
	}
	if !strings.HasPrefix(enrolled.GetApiKey(), storage.APIKeyPrefix) || enrolled.GetKeyId() == "" || enrolled.GetExpiresAt() == "" {
		t.Fatalf("expected api_key, key_id, expires_at; got %+v", enrolled)
	}

	// Verify NO separate personal <agent>:home account was created!
	if _, err := mem.Auth.AccountKind(alice, "ci-bot"); err == nil {
		t.Fatalf("EnrollAgent unexpectedly created a personal account for ci-bot")
	}

	// Duplicate enrollment in same account is rejected with FailedPrecondition (ErrConflict).
	if _, err := h.Auth.EnrollAgent(alice, &corev1.EnrollAgentRequest{
		Account: "enrollorg", Name: "ci-bot",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("duplicate EnrollAgent err = %v, want FailedPrecondition", err)
	}

	// Resolve enrolled agent's API key -> verify principal & GetAuthStatus.
	principal, err := mem.Auth.AuthenticateToken(context.Background(), enrolled.GetApiKey())
	if err != nil {
		t.Fatalf("AuthenticateToken: %v", err)
	}
	agentCtx := authctx.WithPrincipal(context.Background(), *principal)
	authStatus, err := h.Auth.GetAuthStatus(agentCtx, &corev1.GetAuthStatusRequest{})
	if err != nil {
		t.Fatalf("GetAuthStatus(enrolled agent): %v", err)
	}
	if authStatus.GetNeedsUsername() {
		t.Fatalf("enrolled agent should have NeedsUsername=false")
	}
	// Agent cannot enroll another agent.
	if _, err := h.Auth.EnrollAgent(agentCtx, &corev1.EnrollAgentRequest{
		Account: "enrollorg", Name: "sub-bot",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("agent EnrollAgent err = %v, want PermissionDenied", err)
	}

	// Scoped key allows reading enrollorg:api but denies enrollorg:billing.
	if _, err := h.Slice.ResolveSlice(agentCtx, &corev1.ResolveSliceRequest{Ref: sliceRef}); err != nil {
		t.Fatalf("enrolled agent ResolveSlice(in-scope): %v", err)
	}
	if _, err := h.Slice.ResolveSlice(agentCtx, &corev1.ResolveSliceRequest{Ref: otherRef}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("enrolled agent ResolveSlice(out-of-scope) err = %v, want PermissionDenied", err)
	}

	// Pillar 4B: Same-account runner matching WITHOUT SetAccountRunnerPool or ExposeRunner!
	vmRunner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: "user_alice", Account: "enrollorg", Name: "vm-runner", Runtime: workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatal(err)
	}
	vmRunner, err = mem.Runners.SetRunnerLabels(alice, vmRunner.Id, []string{"prod-vm"})
	if err != nil {
		t.Fatal(err)
	}
	vmConn := h.Runner.hub.RegisterDaemon(vmRunner.Id, storage.InstanceKey(vmRunner.Id, ""), 4)
	defer h.Runner.hub.UnregisterDaemon(vmConn)

	// 1. Targeted runs_on labels route to vmRunner in the same account without ExposeRunner.
	runnerEnrolled, _ := runnerAuthorizedForAccount(alice, vmRunner, "enrollorg", mem.Runners, mem.Slices)
	if !runnerEnrolled {
		t.Fatalf("expected same-account runner %s to be authorized for enrollorg", vmRunner.Id)
	}
	prodRun := storage.WorkflowRunRecord{
		AccountID:       "enrollorg",
		ExecutionTarget: "runner",
		TrustClass:      string(workflowspec.TrustClassPool),
	}
	prodWF := workflowspec.CompiledWorkflow{
		ExecutorKind: workflowspec.ExecutorBash,
		RunsOn:       &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool, Labels: []string{"prod-vm"}},
	}
	if !runnerMatchesWorkflowRun(vmRunner, "user_alice", prodRun, prodWF) {
		t.Fatalf("expected vmRunner with label prod-vm to match prodWF")
	}
	missWF := workflowspec.CompiledWorkflow{
		ExecutorKind: workflowspec.ExecutorBash,
		RunsOn:       &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool, Labels: []string{"nonexistent-label"}},
	}
	if runnerMatchesWorkflowRun(vmRunner, "user_alice", prodRun, missWF) {
		t.Fatalf("vmRunner must not match nonexistent-label")
	}

	// 2. Unlabeled pool check in unified v2 .gitslice/config.yaml dispatches to same-account runner without ExposeRunner.
	baseCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/enrollorg/api/.gitslice/config.yaml", `version: 2
checks:
  unit-test:
    runs_on: pool
    container:
      image: alpine
    run: echo unit
`)
	_, _ = createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, baseCommit, "unit check", "/enrollorg/api/app.go", "package api\n")
	select {
	case msg := <-vmConn.Send:
		assign := msg.GetAssignRuns()
		if assign == nil || len(assign.GetRuns()) != 1 || assign.GetRuns()[0].GetWorkflowId() != "api/unit-test" {
			t.Fatalf("expected api/unit-test dispatched to same-account runner without ExposeRunner, got %+v", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for AssignRuns on same-account runner")
	}
}

func TestUnifiedConfigFolderPolicySchemasAndResolveSliceSize(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "user_alice", "alice")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "cfgorg"}); err != nil {
		t.Fatal(err)
	}
	sliceRef := &corev1.SliceRef{Account: "cfgorg", Slice: "svc"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref: sliceRef, IncludedPaths: []string{"/cfgorg/svc"}, Visibility: "private",
	}); err != nil {
		t.Fatal(err)
	}

	// Commit a JSON schema and unified v2 .gitslice/config.yaml containing owners, merge, schemas, and checks!
	_ = commitSliceFile(t, alice, h, mem, sliceRef, "/cfgorg/svc/item.schema.json", `{"type":"object","required":["name"],"properties":{"name":{"type":"string"}}}`)
	baseCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/cfgorg/svc/.gitslice/config.yaml", `version: 2
owners:
  rules:
    - paths: ["**"]
      owners: [alice]
      require: 1
merge:
  merge_on_submit: true
  rules:
    - paths: ["go.sum"]
      merge: union
schemas:
  rules:
    - paths: ["data/*.json"]
      schema: item.schema.json
checks:
  unit:
    required: false
    runs_on: pool
    container:
      image: alpine
    run: echo ok
`)

	// 1. GetFolderPolicy reads owners, merge, schemas, and checks directly from .gitslice/config.yaml
	// and omits deprecated workflows/runner lists.
	pol, err := h.Workflow.GetFolderPolicy(alice, &corev1.GetFolderPolicyRequest{Path: "/cfgorg/svc"})
	if err != nil {
		t.Fatalf("GetFolderPolicy: %v", err)
	}
	if pol.GetOwnerConfigPath() != "/cfgorg/svc/.gitslice/config.yaml" || len(pol.GetOwnerRules()) != 1 {
		t.Fatalf("unexpected owners policy: path=%q rules=%+v", pol.GetOwnerConfigPath(), pol.GetOwnerRules())
	}
	if pol.GetMergeConfigPath() != "/cfgorg/svc/.gitslice/config.yaml" || pol.MergeOnSubmit == nil || !pol.GetMergeOnSubmit() || len(pol.GetMergeRules()) != 1 || pol.GetMergeRules()[0].GetStrategy() != "union" {
		t.Fatalf("unexpected merge policy: path=%q on_submit=%v rules=%+v", pol.GetMergeConfigPath(), pol.MergeOnSubmit, pol.GetMergeRules())
	}
	if pol.GetSchemaConfigPath() != "/cfgorg/svc/.gitslice/config.yaml" || len(pol.GetSchemaRules()) != 1 || pol.GetSchemaRules()[0].GetSchema() != "item.schema.json" {
		t.Fatalf("unexpected schemas policy: path=%q rules=%+v", pol.GetSchemaConfigPath(), pol.GetSchemaRules())
	}
	if len(pol.GetChecks()) != 1 || pol.GetChecks()[0].GetConfigPath() != "/cfgorg/svc/.gitslice/config.yaml" {
		t.Fatalf("unexpected checks policy: %+v", pol.GetChecks())
	}
	if len(pol.GetWorkflows()) != 0 || len(pol.GetRunnerIds()) != 0 || len(pol.GetRunnerNames()) != 0 {
		t.Fatalf("expected GetFolderPolicy to omit deprecated workflows/runners, got workflows=%d runners=%v", len(pol.GetWorkflows()), pol.GetRunnerIds())
	}

	// 2. validateChangesetFileSchemas enforces schemas defined in .gitslice/config.yaml on submit!
	badCS, badPS := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, baseCommit, "bad schema json", "/cfgorg/svc/data/item.json", `{"wrong": 1}`)
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId:               badCS.Id,
		ExpectedCurrentPatchsetId: badPS.Id,
	}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("expected schema validation failure from config.yaml, got err=%v", err)
	}

	// 3. ServeConfigValidateHTTP validates unified v2 .gitslice/config.yaml body!
	valBody, _ := json.Marshal(map[string]string{
		"account": "cfgorg",
		"folder":  "/cfgorg/svc",
		"path":    "/cfgorg/svc/.gitslice/config.yaml",
		"content": "version: 2\nchecks:\n  unit:\n    runs_on: pool\n    container:\n      image: alpine\n    run: echo ok\n",
	})
	valReq := httptest.NewRequest(http.MethodPost, "/v1/config/validate", strings.NewReader(string(valBody))).WithContext(alice)
	valRec := httptest.NewRecorder()
	h.Workflow.ServeConfigValidateHTTP(valRec, valReq)
	if valRec.Code != http.StatusOK {
		t.Fatalf("ServeConfigValidateHTTP status = %d body=%s", valRec.Code, valRec.Body.String())
	}
	var valResp struct {
		Valid  bool                  `json:"valid"`
		Issues []configValidateIssue `json:"issues"`
	}
	if err := json.Unmarshal(valRec.Body.Bytes(), &valResp); err != nil || !valResp.Valid || len(valResp.Issues) != 0 {
		t.Fatalf("ServeConfigValidateHTTP resp = %+v, err=%v", valResp, err)
	}

	// 4. Pillar 5: ResolveSlice populates EstimatedFileCount and EstimatedTotalBytes!
	resolved, err := h.Slice.ResolveSlice(alice, &corev1.ResolveSliceRequest{Ref: sliceRef})
	if err != nil {
		t.Fatalf("ResolveSlice: %v", err)
	}
	if resolved.EstimatedFileCount == nil || resolved.GetEstimatedFileCount() < 2 {
		t.Fatalf("EstimatedFileCount = %v, want >= 2", resolved.EstimatedFileCount)
	}
	if resolved.EstimatedTotalBytes == nil || resolved.GetEstimatedTotalBytes() <= 0 {
		t.Fatalf("EstimatedTotalBytes = %v, want > 0", resolved.EstimatedTotalBytes)
	}
}
