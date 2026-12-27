package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestStage4SliceBindingGrantsClaimAndImmutableCheckoutParity(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	admin := asUser(t, h, "owner_s4admin", "s4admin")
	writer := asUser(t, h, "user_s4writer", "s4writer")

	if _, err := h.Auth.CreateOrganization(admin, &corev1.CreateOrganizationRequest{Slug: "s4org"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.InviteAccountMember(admin, &corev1.InviteAccountMemberRequest{Account: "s4org", Username: "s4writer", Role: "writer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.RespondToInvitation(writer, &corev1.RespondToInvitationRequest{Account: "s4org", Accept: true}); err != nil {
		t.Fatal(err)
	}

	homeRef := &corev1.SliceRef{Account: "s4org", Slice: "home"}
	checkoutSlice, err := h.Slice.CreateSlice(admin, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "s4org", Slice: "checkout"},
		IncludedPaths: []string{"/s4org/services/checkout", "/s4org/lib/payments"},
		Visibility:    "private",
	})
	if err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}
	// Seed files across:
	// - /s4org/services/checkout (in target slice)
	// - /s4org/lib/payments (in target slice)
	// - /s4org/ops (defining folder, OUTSIDE target slice)
	// - /s4org/secrets-other (unrelated sibling folder, OUTSIDE target slice)
	commitSliceFile(t, admin, h, mem, homeRef, "/s4org/services/checkout/go.sum", "checkout-sum-v1\n")
	commitSliceFile(t, admin, h, mem, homeRef, "/s4org/services/checkout/app.go", "package checkout\n")
	commitSliceFile(t, admin, h, mem, homeRef, "/s4org/lib/payments/pay.go", "package payments\n")
	commitSliceFile(t, admin, h, mem, homeRef, "/s4org/secrets-other/secret.txt", "TOP_SECRET_OUT_OF_SLICE\n")
	commitSliceFile(t, admin, h, mem, homeRef, "/s4org/ops/internal.txt", "OPS_INTERNAL\n")
	commitSliceFile(t, admin, h, mem, homeRef, "/s4org/ops/.gitslice/workflows/deploy-checkout.yaml", `version: 1
slice: s4org/checkout
on: [push, manual]
secrets: [DEPLOY_TOKEN]
action:
  bash:
    runs_on: [prod-vm]
    working_dir: services/checkout
    cache:
      - key: "deps-${{ hashFiles('services/checkout/go.sum') }}"
        paths: [.cache]
    run: "echo deploy"
`)
	commitSliceFile(t, admin, h, mem, homeRef, "/s4org/ops/.gitslice/workflows/agent-checkout.yaml", `version: 1
slice: s4org/checkout
on: [manual]
action:
  agent:
    runs_on: [agent-box]
    harness: codex
    role: writer
    write_paths: ["services/checkout/**"]
    prompt: "Update checkout"
`)

	// Create secret at defining folder /s4org/ops.
	if _, err := h.Secret.CreateSecret(admin, &corev1.CreateSecretRequest{
		Account: "s4org",
		Name:    "DEPLOY_TOKEN",
		Value:   "super-secret-value",
		Scope:   &corev1.SecretScope{Paths: []string{"/s4org/ops"}},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	dispatchSecret := "stage4-dispatch-secret"
	engine, autoSvc, runSvc := newAutomationTestServices(mem, dispatchSecret)
	runSvc.Auth = mem.Auth
	runSvc.Agents = mem.Agents
	runSvc.Blobs = mem.Blobs
	runSvc.ChangesetService = h.Changeset
	h.setAutomationEngine(engine)

	// 1. Writer cannot approve a cross-folder slice binding (admin only).
	if _, err := autoSvc.ApproveAutomationSliceBinding(writer, &corev1.ApproveAutomationSliceBindingRequest{
		Account:      "s4org",
		AutomationId: "ops/deploy-checkout",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("writer ApproveAutomationSliceBinding err = %v, want PermissionDenied", err)
	}

	// 2. Manual run of privileged cross-folder workflow fails without admin grant.
	if _, err := autoSvc.RunAutomation(admin, &corev1.RunAutomationRequest{
		Account:      "s4org",
		AutomationId: "ops/deploy-checkout",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("RunAutomation without grant err = %v, want PermissionDenied", err)
	}

	// 3. Admin approves ops/deploy-checkout binding -> ListAutomationSliceBindings shows active grant.
	grantPB, err := autoSvc.ApproveAutomationSliceBinding(admin, &corev1.ApproveAutomationSliceBindingRequest{
		Account:      "s4org",
		AutomationId: "ops/deploy-checkout",
	})
	if err != nil {
		t.Fatalf("ApproveAutomationSliceBinding: %v", err)
	}
	if !grantPB.GetActive() || grantPB.GetTargetSliceId() != checkoutSlice.GetId() || grantPB.GetTargetSliceHandle() != "s4org/checkout" || len(grantPB.GetCheckoutPrefixes()) != 2 {
		t.Fatalf("unexpected grant proto: %+v", grantPB)
	}
	listResp, err := autoSvc.ListAutomationSliceBindings(admin, &corev1.ListAutomationSliceBindingsRequest{
		Account:      "s4org",
		AutomationId: "ops/deploy-checkout",
	})
	if err != nil || len(listResp.GetGrants()) != 1 {
		t.Fatalf("ListAutomationSliceBindings: %+v err=%v", listResp, err)
	}

	// 4. Now manual run succeeds and records immutable binding provenance on AutomationRun!
	runPB, err := autoSvc.RunAutomation(admin, &corev1.RunAutomationRequest{
		Account:      "s4org",
		AutomationId: "ops/deploy-checkout",
	})
	if err != nil {
		t.Fatalf("RunAutomation(with grant): %v", err)
	}
	if runPB.GetTargetSliceId() != checkoutSlice.GetId() || runPB.GetTargetSliceHandle() != "s4org/checkout" || runPB.GetCheckoutScopeHash() != grantPB.GetCheckoutScopeHash() || runPB.GetPinnedCommitId() == "" {
		t.Fatalf("run provenance missing: %+v", runPB)
	}

	// 5. Runner claims job via POST /automation-runner/claim -> receives account_relative layout,
	// pinned_commit_id, checkout_prefixes, and hashFiles cache key scoped to checkout_prefixes!
	claimBody := `{"account":"s4org","label":"prod-vm"}`
	claimReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(claimBody)).WithContext(admin)
	claimRec := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(claimRec, claimReq)
	if claimRec.Code != http.StatusOK {
		t.Fatalf("claim status = %d, body = %s", claimRec.Code, claimRec.Body.String())
	}
	var job RunnerJob
	if err := json.Unmarshal(claimRec.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode RunnerJob: %v", err)
	}
	if job.CheckoutLayout != "account_relative" || job.PinnedCommitID == "" || job.TargetSliceID != checkoutSlice.GetId() || len(job.CheckoutPrefixes) != 2 {
		t.Fatalf("RunnerJob missing Stage 4 binding fields: %+v", job)
	}
	if len(job.Caches) != 1 || strings.Contains(job.Caches[0].Key, "hashFiles(") || job.Caches[0].Key == "deps-" {
		t.Fatalf("expected resolved slice-scoped hashFiles cache key, got %+v", job.Caches)
	}
	// Verify empty-hashFiles digest != actual digest (i.e. services/checkout/go.sum WAS hashed!).
	if job.Caches[0].Key == "deps-e3b0c44298fc1c14" {
		t.Fatalf("hashFiles did not match services/checkout/go.sum in slice checkout prefixes: %+v", job.Caches)
	}

	// 6. Archive tarball parity: contains ONLY services/checkout/* and lib/payments/* (account-relative);
	// NEVER /s4org/secrets-other/secret.txt or /s4org/ops/internal.txt!
	tarReq := httptest.NewRequest(http.MethodGet, "/automation-archive", nil)
	tarReq.Header.Set("Authorization", "Bearer "+job.RunToken)
	tarRec := httptest.NewRecorder()
	runSvc.ServeArchiveHTTP(tarRec, tarReq)
	if tarRec.Code != http.StatusOK {
		t.Fatalf("tarball status = %d, body = %s", tarRec.Code, tarRec.Body.String())
	}
	gzr, err := gzip.NewReader(bytes.NewReader(tarRec.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	tr := tar.NewReader(gzr)
	tarPaths := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		tarPaths[hdr.Name] = true
	}
	if !tarPaths["services/checkout/app.go"] || !tarPaths["lib/payments/pay.go"] {
		t.Fatalf("tarball missing expected slice files, got %v", tarPaths)
	}
	if tarPaths["secrets-other/secret.txt"] || tarPaths["ops/internal.txt"] {
		t.Fatalf("tarball leaked out-of-slice files: %v", tarPaths)
	}

	// 7. Archive manifest & blob retrieval parity: out-of-scope blob hash returns 403 Forbidden!
	manReq := httptest.NewRequest(http.MethodGet, "/automation-archive/manifest", nil)
	manReq.Header.Set("Authorization", "Bearer "+job.RunToken)
	manRec := httptest.NewRecorder()
	runSvc.ServeArchiveHTTP(manRec, manReq)
	if manRec.Code != http.StatusOK {
		t.Fatalf("manifest status = %d, body = %s", manRec.Code, manRec.Body.String())
	}
	var manifest archiveManifestResponse
	if err := json.Unmarshal(manRec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if manifest.CheckoutLayout != "account_relative" || len(manifest.CheckoutPrefixes) != 2 {
		t.Fatalf("manifest missing layout/prefixes: %+v", manifest)
	}
	// Look up the out-of-slice secret.txt content hash and try fetching it via POST /automation-archive/blobs.
	headRef, _ := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	headTree, _ := mem.Repository.RootTreeForCommit(ctx, headRef.GetCommitId())
	outEntry, err := mem.Repository.GetEntryAtTree(ctx, headTree, "/s4org/secrets-other/secret.txt")
	if err != nil {
		t.Fatalf("GetEntryAtTree out-of-slice: %v", err)
	}
	blobBody, _ := json.Marshal(archiveBlobsRequest{Hashes: []string{outEntry.ContentHash}})
	blobReq := httptest.NewRequest(http.MethodPost, "/automation-archive/blobs", bytes.NewReader(blobBody))
	blobReq.Header.Set("Authorization", "Bearer "+job.RunToken)
	blobRec := httptest.NewRecorder()
	runSvc.ServeArchiveHTTP(blobRec, blobReq)
	if blobRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for out-of-slice blob, got %d: %s", blobRec.Code, blobRec.Body.String())
	}

	// 8. Run-token ReadFile & ListDirectory enforce immutable checkout_prefixes!
	inFile, err := runSvc.ReadFile(ctx, &corev1.AutomationReadFileRequest{
		RunToken: job.RunToken,
		Path:     "services/checkout/app.go",
	})
	if err != nil || !inFile.GetFound() || !strings.Contains(string(inFile.GetContent()), "package checkout") {
		t.Fatalf("ReadFile(in-slice) = (%v, %q, %v)", inFile.GetFound(), string(inFile.GetContent()), err)
	}
	if _, err := runSvc.ReadFile(ctx, &corev1.AutomationReadFileRequest{
		RunToken: job.RunToken,
		Path:     "/s4org/secrets-other/secret.txt",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("ReadFile(out-of-slice) err = %v, want PermissionDenied", err)
	}
	if _, err := runSvc.ReadFile(ctx, &corev1.AutomationReadFileRequest{
		RunToken: job.RunToken,
		Path:     "/s4org/ops/internal.txt",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("ReadFile(defining-folder outside slice) err = %v, want PermissionDenied", err)
	}
	if _, err := runSvc.ListDirectory(ctx, &corev1.AutomationListDirectoryRequest{
		RunToken: job.RunToken,
		Path:     "/s4org/secrets-other",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("ListDirectory(out-of-slice) err = %v, want PermissionDenied", err)
	}

	// 9. Claim-time fail-closed on slice expansion AND grant revocation via POST /automation-runner/claim!
	run2, err := autoSvc.RunAutomation(admin, &corev1.RunAutomationRequest{
		Account:      "s4org",
		AutomationId: "ops/deploy-checkout",
	})
	if err != nil {
		t.Fatalf("RunAutomation(2): %v", err)
	}
	// Revoke grant before claim!
	revResp, err := autoSvc.RevokeAutomationSliceBinding(admin, &corev1.RevokeAutomationSliceBindingRequest{
		Account:      "s4org",
		AutomationId: "ops/deploy-checkout",
	})
	if err != nil || revResp.GetRevokedCount() != 1 {
		t.Fatalf("RevokeAutomationSliceBinding: %+v err=%v", revResp, err)
	}
	claimRec2 := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(claimRec2, httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(claimBody)).WithContext(admin))
	if claimRec2.Code != http.StatusNoContent {
		t.Fatalf("expected 204 NoContent (run failed closed on revoked grant), got %d: %s", claimRec2.Code, claimRec2.Body.String())
	}
	gotRun2, err := mem.Automations.GetAutomationRun(ctx, run2.GetId())
	if err != nil || gotRun2.Status != storage.AutomationRunErrored || !strings.Contains(gotRun2.Error, "revoked") {
		t.Fatalf("expected run2 errored due to revoked grant, got %+v (err=%v)", gotRun2, err)
	}

	// Re-approve, enqueue run3, then expand slice included_paths before claim -> must fail closed!
	if _, err := autoSvc.ApproveAutomationSliceBinding(admin, &corev1.ApproveAutomationSliceBindingRequest{
		Account:      "s4org",
		AutomationId: "ops/deploy-checkout",
	}); err != nil {
		t.Fatalf("re-approve: %v", err)
	}
	run3, err := autoSvc.RunAutomation(admin, &corev1.RunAutomationRequest{
		Account:      "s4org",
		AutomationId: "ops/deploy-checkout",
	})
	if err != nil {
		t.Fatalf("RunAutomation(3): %v", err)
	}
	if _, err := h.Slice.UpdateSliceDefinition(admin, &corev1.UpdateSliceDefinitionRequest{
		SliceId:                checkoutSlice.GetId(),
		ExpectedDefinitionHash: checkoutSlice.GetDefinitionHash(),
		Definition: &corev1.SliceDefinition{
			Visibility:    "private",
			IncludedPaths: []string{"/s4org/services/checkout", "/s4org/lib/payments", "/s4org/secrets-other"},
		},
	}); err != nil {
		t.Fatalf("UpdateSliceDefinition: %v", err)
	}
	claimRec3 := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(claimRec3, httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(claimBody)).WithContext(admin))
	if claimRec3.Code != http.StatusNoContent {
		t.Fatalf("expected 204 NoContent (run failed closed on expanded slice), got %d: %s", claimRec3.Code, claimRec3.Body.String())
	}
	gotRun3, err := mem.Automations.GetAutomationRun(ctx, run3.GetId())
	if err != nil || gotRun3.Status != storage.AutomationRunErrored || !strings.Contains(gotRun3.Error, "changed since approval") {
		t.Fatalf("expected run3 errored due to slice mutation, got %+v (err=%v)", gotRun3, err)
	}

	// 10. Cross-folder slice-bound agent job payload: requires admin grant, gets pinned_commit_id + account_relative layout!
	if _, err := autoSvc.RunAutomation(admin, &corev1.RunAutomationRequest{
		Account:      "s4org",
		AutomationId: "ops/agent-checkout",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("agent RunAutomation without grant err = %v, want PermissionDenied", err)
	}
	if _, err := autoSvc.ApproveAutomationSliceBinding(admin, &corev1.ApproveAutomationSliceBindingRequest{
		Account:      "s4org",
		AutomationId: "ops/agent-checkout",
	}); err != nil {
		t.Fatalf("ApproveAutomationSliceBinding(agent): %v", err)
	}
	if _, err := autoSvc.RunAutomation(admin, &corev1.RunAutomationRequest{
		Account:      "s4org",
		AutomationId: "ops/agent-checkout",
	}); err != nil {
		t.Fatalf("RunAutomation(agent with grant): %v", err)
	}
	agentClaimBody := `{"account":"s4org","label":"agent-box","agent_harnesses":["codex"]}`
	agentClaimRec := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(agentClaimRec, httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(agentClaimBody)).WithContext(admin))
	if agentClaimRec.Code != http.StatusOK {
		t.Fatalf("agent claim status = %d, body = %s", agentClaimRec.Code, agentClaimRec.Body.String())
	}
	var agentJob RunnerJob
	if err := json.Unmarshal(agentClaimRec.Body.Bytes(), &agentJob); err != nil {
		t.Fatalf("decode agent RunnerJob: %v", err)
	}
	if agentJob.Action != automations.ActionAgent || agentJob.Agent == nil ||
		agentJob.CheckoutLayout != "account_relative" || agentJob.PinnedCommitID == "" ||
		agentJob.Agent.PinnedCommitID != agentJob.PinnedCommitID ||
		agentJob.Agent.Slice != "s4org/checkout" {
		t.Fatalf("unexpected agent RunnerJob: %+v (agent=%+v)", agentJob, agentJob.Agent)
	}

	// 11. StartCallback must revalidate privileged slice binding grants and fail closed to errored!
	cbSpecBytes, _ := json.Marshal(automations.RunSpec{
		Automation: automations.Automation{
			Slice:   "s4org/checkout",
			Secrets: []string{"DEPLOY_TOKEN"},
			Action: automations.Action{
				Kind: automations.ActionBash,
				Bash: &automations.BashAction{Run: "echo cb"},
			},
		},
		SliceBinding: &automations.CompiledSliceBinding{
			TriggerSliceID:      checkoutSlice.GetId(),
			TriggerSliceHandle:  "s4org/checkout",
			TriggerSliceVersion: 1,
			CheckoutPrefixes:    []string{"/s4org/services/checkout"},
			CheckoutScopeHash:   grantPB.GetCheckoutScopeHash(),
			RequiresAdminGrant:  true,
		},
	})
	cbRuns, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:            "s4org",
		AutomationID:       "ops/deploy-checkout",
		Folder:             "/s4org/ops",
		Action:             automations.ActionBash,
		EventID:            "ev_cb_revoked",
		EventKind:          automations.EventManual,
		Status:             storage.AutomationRunQueued,
		TargetSliceID:      checkoutSlice.GetId(),
		TargetSliceHandle:  "s4org/checkout",
		TargetSliceVersion: 1,
		CheckoutPrefixes:   []string{"/s4org/services/checkout"},
		CheckoutScopeHash:  grantPB.GetCheckoutScopeHash(),
		Spec:               cbSpecBytes,
		Payload:            []byte(`{}`),
	}})
	if err != nil || len(cbRuns) != 1 {
		t.Fatalf("CreateAutomationRuns(cb): %v", err)
	}
	if _, err := mem.Automations.UpdateAutomationRun(ctx, cbRuns[0].ID, []string{storage.AutomationRunQueued}, storage.AutomationRunUpdate{
		Status: storage.AutomationRunWaiting,
	}); err != nil {
		t.Fatalf("transition cb run to waiting: %v", err)
	}
	if _, err := runSvc.StartCallback(ctx, &corev1.StartAutomationRunRequest{
		RunId:             cbRuns[0].ID,
		DispatcherKey:     dispatchSecret,
		CallbackSignature: engine.CallbackSignature(cbRuns[0].ID),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("StartCallback with stale/revoked slice binding err = %v, want PermissionDenied", err)
	}
	if gotCB, err := mem.Automations.GetAutomationRun(ctx, cbRuns[0].ID); err != nil || gotCB.Status != storage.AutomationRunErrored {
		t.Fatalf("expected StartCallback run errored on failed grant revalidation, got %+v (err=%v)", gotCB, err)
	}
}

func TestStage4CacheScopeFolderFitsMySQL191(t *testing.T) {
	spec := automations.RunSpec{
		SliceBinding: &automations.CompiledSliceBinding{
			TriggerSliceID:    "sl_" + strings.Repeat("a", 40),
			CheckoutPrefixes:  []string{"/org/a", "/org/b"},
			CheckoutScopeHash: strings.Repeat("f", 64),
		},
	}
	cases := []struct {
		name    string
		account string
		folder  string
	}{
		{"moderate_folder_overflows_191", "acme", "/" + strings.Repeat("nested/", 22) + "ops"},
		{"very_long_account_slug", strings.Repeat("x", 220), "/" + strings.Repeat("x", 220) + "/ops"},
	}
	for _, tc := range cases {
		run := &storage.AutomationRun{
			Account:           tc.account,
			Folder:            tc.folder,
			TargetSliceID:     spec.SliceBinding.TriggerSliceID,
			CheckoutPrefixes:  spec.SliceBinding.CheckoutPrefixes,
			CheckoutScopeHash: spec.SliceBinding.CheckoutScopeHash,
		}
		got := runCacheScopeFolder(run, spec)
		if len(got) > 191 {
			t.Fatalf("%s: runCacheScopeFolder len=%d (>191): %q", tc.name, len(got), got)
		}
		if got == "" {
			t.Fatalf("%s: expected non-empty scoped folder", tc.name)
		}
	}
	// Distinct scope hashes must map to distinct cache folders even when hashed.
	runA := &storage.AutomationRun{
		Account:           "acme",
		Folder:            "/" + strings.Repeat("nested/", 22) + "ops",
		TargetSliceID:     "sl_123",
		CheckoutPrefixes:  []string{"/acme/a"},
		CheckoutScopeHash: strings.Repeat("1", 64),
	}
	runB := *runA
	runB.CheckoutScopeHash = strings.Repeat("2", 64)
	if runCacheScopeFolder(runA, automations.RunSpec{}) == runCacheScopeFolder(&runB, automations.RunSpec{}) {
		t.Fatal("expected distinct cache scope folders for different checkout_scope_hash values")
	}
}
