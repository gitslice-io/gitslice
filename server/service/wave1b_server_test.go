package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
	cs, ps := createDispatchTestPatchset(t, alice, h, sliceRef, baseCommit, "/lqorg/app/main.go", "package app\n", "add main")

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
	// Configure a required check via unified .gitslice/config.yaml!
	baseCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/waitorg/svc/.gitslice/config.yaml", `version: 1
checks:
  ci:
    run: echo ok
    image: alpine
`)

	cs, ps := createDispatchTestPatchset(t, alice, h, sliceRef, baseCommit, "/waitorg/svc/a.go", "package svc\n", "wait test")
	// Seed a running check run so wait_for_checks keeps it queued instead of evicting!
	run, err := mem.Checks.CreateCheckRun(alice, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "svc/ci",
		Provenance:  "ci",
		Status:      "running",
	})
	if err != nil {
		t.Fatal(err)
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
	if _, err := mem.Checks.UpdateCheckRunStatus(alice, run.Id, "passed", 0, "ok"); err != nil {
		t.Fatal(err)
	}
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

	// Pillar 4B: Same-account runner matching WITHOUT SetAccountCIDaemon or ExposeRunner!
	vmDaemon, err := mem.Agents.RegisterDaemon(alice, storage.AgentDaemonInput{
		SubjectID: "user_alice", Account: "enrollorg", Name: "vm-runner", Runtime: "ci",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Agents.SetDaemonLabels(alice, vmDaemon.Id, []string{"prod-vm"}); err != nil {
		t.Fatal(err)
	}
	vmConn := h.Agent.hub.RegisterDaemon(vmDaemon.Id, storage.InstanceKey(vmDaemon.Id, ""), 4)
	defer h.Agent.hub.UnregisterDaemon(vmConn)

	// 1. Targeted runs_on: [prod-vm] routes to vmDaemon in the same account without ExposeRunner.
	apiSliceObj, err := mem.Slices.Resolve(alice, sliceRef)
	if err != nil {
		t.Fatal(err)
	}
	if picked, refusal := h.Agent.dispatcher.pickDaemonForTargets(alice, apiSliceObj, []string{"prod-vm"}); picked != vmDaemon.Id || refusal != "" {
		t.Fatalf("pickDaemonForTargets([prod-vm]) = (%q, %q), want (%q, \"\")", picked, refusal, vmDaemon.Id)
	}
	if picked, _ := h.Agent.dispatcher.pickDaemonForTargets(alice, apiSliceObj, []string{"nonexistent-label"}); picked != "" {
		t.Fatalf("pickDaemonForTargets([nonexistent-label]) = %q, want empty", picked)
	}

	// 2. Unlabeled default check in unified .gitslice/config.yaml dispatches to same-account runner without ExposeRunner.
	baseCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/enrollorg/api/.gitslice/config.yaml", `version: 1
checks:
  unit-test:
    image: alpine
    run: echo unit
`)
	_, _ = createDispatchTestPatchset(t, alice, h, sliceRef, baseCommit, "/enrollorg/api/app.go", "package api\n", "unit check")
	msg := waitForRunChecksMessage(t, vmConn)
	if len(msg.Checks) != 1 || msg.Checks[0].Name != "api/unit-test" {
		t.Fatalf("expected api/unit-test dispatched to same-account runner without ExposeRunner, got %+v", msg.Checks)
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

	// Commit a JSON schema and unified .gitslice/config.yaml containing owners, schemas, and checks!
	_ = commitSliceFile(t, alice, h, mem, sliceRef, "/cfgorg/svc/item.schema.json", `{"type":"object","required":["name"],"properties":{"name":{"type":"string"}}}`)
	baseCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/cfgorg/svc/.gitslice/config.yaml", `version: 1
owners:
  rules:
    - paths: ["**"]
      owners: [alice]
      require: 1
schemas:
  rules:
    - paths: ["data/*.json"]
      schema: item.schema.json
checks:
  unit:
    image: alpine
    run: echo ok
`)

	// 1. GetFolderPolicy reads owners and checks directly from .gitslice/config.yaml!
	pol, err := h.Automation.GetFolderPolicy(alice, &corev1.GetFolderPolicyRequest{Path: "/cfgorg/svc"})
	if err != nil {
		t.Fatalf("GetFolderPolicy: %v", err)
	}
	if pol.GetOwnerConfigPath() != "/cfgorg/svc/.gitslice/config.yaml" || len(pol.GetOwnerRules()) != 1 {
		t.Fatalf("unexpected owners policy: path=%q rules=%+v", pol.GetOwnerConfigPath(), pol.GetOwnerRules())
	}
	if len(pol.GetChecks()) != 1 || pol.GetChecks()[0].GetConfigPath() != "/cfgorg/svc/.gitslice/config.yaml" {
		t.Fatalf("unexpected checks policy: %+v", pol.GetChecks())
	}

	// 2. validateChangesetFileSchemas enforces schemas defined in .gitslice/config.yaml on submit!
	badCS, badPS := createDispatchTestPatchset(t, alice, h, sliceRef, baseCommit, "/cfgorg/svc/data/item.json", `{"wrong": 1}`, "bad schema json")
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId:               badCS.Id,
		ExpectedCurrentPatchsetId: badPS.Id,
	}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("expected schema validation failure from config.yaml, got err=%v", err)
	}

	// 3. ServeValidateHTTP validates unified .gitslice/config.yaml body!
	valReq := httptest.NewRequest(http.MethodPost, "/automations/validate?path=.gitslice/config.yaml", strings.NewReader("version: 1\nchecks:\n  unit:\n    image: alpine\n    run: echo ok\n")).WithContext(alice)
	valRec := httptest.NewRecorder()
	h.Automation.ServeValidateHTTP(valRec, valReq)
	if valRec.Code != http.StatusOK {
		t.Fatalf("ServeValidateHTTP status = %d body=%s", valRec.Code, valRec.Body.String())
	}
	var valResp automationValidateResponse
	if err := json.Unmarshal(valRec.Body.Bytes(), &valResp); err != nil || !valResp.Valid || valResp.AutomationCount != 1 {
		t.Fatalf("ServeValidateHTTP resp = %+v, err=%v", valResp, err)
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
