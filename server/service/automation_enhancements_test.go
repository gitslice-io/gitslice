package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func setupEnhancementsTestEnv(t *testing.T, yamlContent string) (*memory.Stores, *automations.Engine, *AutomationService, *AutomationRunService, context.Context, context.Context, string) {
	t.Helper()
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	bob := asUser(t, h, "user_bobby", "bobby")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "deployorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{Account: "deployorg", Username: "bobby", Role: "writer"}); err != nil {
		t.Fatalf("InviteAccountMember: %v", err)
	}
	if _, err := h.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{Account: "deployorg", Accept: true}); err != nil {
		t.Fatalf("RespondToInvitation: %v", err)
	}

	homeRef := &corev1.SliceRef{Account: "deployorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/deployorg/app/go.sum", "example.com/mod v1.0.0 h1:abc=\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/deployorg/app/.gitslice/config.yaml", yamlContent)

	head, err := mem.Repository.GetRef(context.Background(), automations.DefaultRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}

	engine := automations.NewEngine(automations.Stores{
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree:                h.Automation.Tree,
		CallbackBaseURL:     "https://api.gitslice.io",
		DispatchSecret:      "enhancements-dispatch-secret",
		AllowPrivateTargets: true,
	})
	h.Automation.Automations = mem.Automations
	h.AutomationRun.Automations = mem.Automations
	h.setAutomationEngine(engine)
	return mem, engine, h.Automation, h.AutomationRun, alice, bob, head.GetCommitId()
}

func TestAutomationArtifactsCrossStepAndRollback(t *testing.T) {
	mem, engine, _, runSvc, _, _, _ := setupEnhancementsTestEnv(t, "version: 1\nautomations: {}\n")
	ctx := context.Background()

	// Pipeline parent + step 1 + step 2 in /deployorg/app, plus an unrelated run in /deployorg/other.
	runs, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{ID: "trun_parent", Account: "deployorg", AutomationID: "app/deploy", Folder: "/deployorg/app", Action: automations.ActionSteps, EventID: "e1", Status: storage.AutomationRunWaiting, Spec: []byte(`{}`)},
		{ID: "trun_step1", Account: "deployorg", AutomationID: "app/deploy", Folder: "/deployorg/app", Action: automations.ActionBash, EventID: "e1:s1", ParentRunID: "trun_parent", StepIndex: 1, StepID: "build", Status: storage.AutomationRunRunning, Spec: []byte(`{}`)},
		{ID: "trun_step2", Account: "deployorg", AutomationID: "app/deploy", Folder: "/deployorg/app", Action: automations.ActionBash, EventID: "e1:s2", ParentRunID: "trun_parent", StepIndex: 2, StepID: "deploy", Status: storage.AutomationRunRunning, Spec: []byte(`{}`)},
		{ID: "trun_rollback", Account: "deployorg", AutomationID: "app/rollback", Folder: "/deployorg/app", Action: automations.ActionBash, EventID: "e2", Status: storage.AutomationRunRunning, Spec: []byte(`{}`)},
		{ID: "trun_other", Account: "deployorg", AutomationID: "other/job", Folder: "/deployorg/other", Action: automations.ActionBash, EventID: "e3", Status: storage.AutomationRunRunning, Spec: []byte(`{}`)},
	})
	if err != nil || len(runs) != 5 {
		t.Fatalf("seed runs: %v", err)
	}

	step1Tok := engine.RunToken("trun_step1", time.Now().Add(time.Hour))
	step2Tok := engine.RunToken("trun_step2", time.Now().Add(time.Hour))
	rbTok := engine.RunToken("trun_rollback", time.Now().Add(time.Hour))
	otherTok := engine.RunToken("trun_other", time.Now().Add(time.Hour))

	payload := []byte("compiled-gitslice-server-binary-bytes")
	wantSum := sha256.Sum256(payload)
	wantHex := hex.EncodeToString(wantSum[:])

	// Step 1 uploads artifact.
	putReq := httptest.NewRequest(http.MethodPut, "/automation-artifacts/gitslice-server", bytes.NewReader(payload))
	putReq.Header.Set("Authorization", "Bearer "+step1Tok)
	putRec := httptest.NewRecorder()
	runSvc.ServeArtifactsHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT artifact = %d: %s", putRec.Code, putRec.Body.String())
	}

	// Step 2 downloads by name automatically (same root_run_id).
	getReq := httptest.NewRequest(http.MethodGet, "/automation-artifacts/gitslice-server", nil)
	getReq.Header.Set("Authorization", "Bearer "+step2Tok)
	getRec := httptest.NewRecorder()
	runSvc.ServeArtifactsHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK || !bytes.Equal(getRec.Body.Bytes(), payload) {
		t.Fatalf("GET artifact step2 = %d body=%q", getRec.Code, getRec.Body.String())
	}
	if gotSHA := getRec.Header().Get("X-Artifact-SHA256"); gotSHA != wantHex {
		t.Fatalf("X-Artifact-SHA256 = %q, want %q", gotSHA, wantHex)
	}

	// Rollback run in same account+folder downloads via ?run_id=trun_parent.
	rbReq := httptest.NewRequest(http.MethodGet, "/automation-artifacts/gitslice-server?run_id=trun_parent", nil)
	rbReq.Header.Set("Authorization", "Bearer "+rbTok)
	rbRec := httptest.NewRecorder()
	runSvc.ServeArtifactsHTTP(rbRec, rbReq)
	if rbRec.Code != http.StatusOK || !bytes.Equal(rbRec.Body.Bytes(), payload) {
		t.Fatalf("rollback GET artifact = %d: %s", rbRec.Code, rbRec.Body.String())
	}

	// Run in different folder (/acme/other) must be rejected with 403.
	denyReq := httptest.NewRequest(http.MethodGet, "/automation-artifacts/gitslice-server?run_id=trun_parent", nil)
	denyReq.Header.Set("Authorization", "Bearer "+otherTok)
	denyRec := httptest.NewRecorder()
	runSvc.ServeArtifactsHTTP(denyRec, denyReq)
	if denyRec.Code != http.StatusForbidden {
		t.Fatalf("cross-folder GET artifact = %d, want 403", denyRec.Code)
	}
}

func TestAutomationArtifactsRejectsCrossTrustAndCrossSliceRunID(t *testing.T) {
	mem, engine, _, runSvc, _, _, _ := setupEnhancementsTestEnv(t, "version: 1\nautomations: {}\n")
	ctx := context.Background()

	_, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{ID: "trun_main", Account: "deployorg", AutomationID: "release", Folder: "/deployorg", Action: automations.ActionBash, EventID: "e_main", Status: storage.AutomationRunRunning, Spec: []byte(`{}`)},
		{ID: "trun_preview", Account: "deployorg", AutomationID: "preview", Folder: "/deployorg", Action: automations.ActionBash, EventID: "e_prev", IsPreview: true, Status: storage.AutomationRunRunning, Spec: []byte(`{"is_preview":true}`)},
		{ID: "trun_cs_a", Account: "deployorg", AutomationID: "ci", Folder: "/deployorg", Action: automations.ActionBash, EventID: "e_csa", ChangesetID: "cs_a", Status: storage.AutomationRunRunning, Spec: []byte(`{}`)},
		{ID: "trun_cs_a2", Account: "deployorg", AutomationID: "ci-2", Folder: "/deployorg", Action: automations.ActionBash, EventID: "e_csa2", ChangesetID: "cs_a", Status: storage.AutomationRunRunning, Spec: []byte(`{}`)},
		{ID: "trun_cs_b", Account: "deployorg", AutomationID: "ci", Folder: "/deployorg", Action: automations.ActionBash, EventID: "e_csb", ChangesetID: "cs_b", Status: storage.AutomationRunRunning, Spec: []byte(`{}`)},
		{ID: "trun_sl_priv", Account: "deployorg", AutomationID: "priv-job", Folder: "/deployorg", Action: automations.ActionBash, EventID: "e_slp", TargetSliceID: "sl_private", CheckoutScopeHash: "hash_priv", Status: storage.AutomationRunRunning, Spec: []byte(`{}`)},
		{ID: "trun_sl_priv2", Account: "deployorg", AutomationID: "priv-job2", Folder: "/deployorg", Action: automations.ActionBash, EventID: "e_slp2", TargetSliceID: "sl_private", CheckoutScopeHash: "hash_priv", Status: storage.AutomationRunRunning, Spec: []byte(`{}`)},
		{ID: "trun_sl_pub", Account: "deployorg", AutomationID: "pub-job", Folder: "/deployorg", Action: automations.ActionBash, EventID: "e_slpub", TargetSliceID: "sl_public", CheckoutScopeHash: "hash_pub", Status: storage.AutomationRunRunning, Spec: []byte(`{}`)},
	})
	if err != nil {
		t.Fatalf("seed runs: %v", err)
	}

	tok := func(id string) string {
		return engine.RunToken(id, time.Now().Add(time.Hour))
	}
	putArtifact := func(runID, name, body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/automation-artifacts/"+name, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok(runID))
		rec := httptest.NewRecorder()
		runSvc.ServeArtifactsHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT %s by %s = %d: %s", name, runID, rec.Code, rec.Body.String())
		}
	}
	getArtifact := func(callerRunID, targetRunID, name string) *httptest.ResponseRecorder {
		url := "/automation-artifacts/" + name
		if targetRunID != "" {
			url += "?run_id=" + targetRunID
		}
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Authorization", "Bearer "+tok(callerRunID))
		rec := httptest.NewRecorder()
		runSvc.ServeArtifactsHTTP(rec, req)
		return rec
	}

	putArtifact("trun_main", "release.bin", "mainline-release-artifact")
	putArtifact("trun_preview", "preview.bin", "untrusted-preview-artifact")
	putArtifact("trun_cs_a", "csa.bin", "changeset-a-artifact")
	putArtifact("trun_cs_b", "csb.bin", "changeset-b-artifact")
	putArtifact("trun_sl_priv", "priv.bin", "private-slice-artifact")

	// Preview run cannot download mainline artifacts via ?run_id=.
	if rec := getArtifact("trun_preview", "trun_main", "release.bin"); rec.Code != http.StatusForbidden {
		t.Fatalf("preview -> mainline GET = %d, want 403", rec.Code)
	}
	// Mainline run cannot download preview artifacts via ?run_id=.
	if rec := getArtifact("trun_main", "trun_preview", "preview.bin"); rec.Code != http.StatusForbidden {
		t.Fatalf("mainline -> preview GET = %d, want 403", rec.Code)
	}
	// Draft changeset run cannot download mainline or sibling changeset artifacts.
	if rec := getArtifact("trun_cs_a", "trun_main", "release.bin"); rec.Code != http.StatusForbidden {
		t.Fatalf("changeset -> mainline GET = %d, want 403", rec.Code)
	}
	if rec := getArtifact("trun_cs_a", "trun_cs_b", "csb.bin"); rec.Code != http.StatusForbidden {
		t.Fatalf("changeset A -> changeset B GET = %d, want 403", rec.Code)
	}
	// Same-changeset run in same folder succeeds.
	if rec := getArtifact("trun_cs_a2", "trun_cs_a", "csa.bin"); rec.Code != http.StatusOK {
		t.Fatalf("same-changeset GET = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	// Slice-bound run on public slice cannot download unbound mainline or private slice artifacts.
	if rec := getArtifact("trun_sl_pub", "trun_main", "release.bin"); rec.Code != http.StatusForbidden {
		t.Fatalf("slice-bound -> mainline GET = %d, want 403", rec.Code)
	}
	if rec := getArtifact("trun_sl_pub", "trun_sl_priv", "priv.bin"); rec.Code != http.StatusForbidden {
		t.Fatalf("public slice -> private slice GET = %d, want 403", rec.Code)
	}
	// Matching slice-bound run (same TargetSliceID + CheckoutScopeHash) succeeds.
	if rec := getArtifact("trun_sl_priv2", "trun_sl_priv", "priv.bin"); rec.Code != http.StatusOK {
		t.Fatalf("matching slice-bound GET = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

func TestAutomationCachePlanPutAndLookup(t *testing.T) {
	mem, engine, _, runSvc, _, _, headCommit := setupEnhancementsTestEnv(t, "version: 1\nautomations: {}\n")
	ctx := context.Background()

	specBytes, _ := json.Marshal(automations.RunSpec{
		Name: "build",
		Automation: automations.Automation{
			Action: automations.Action{
				Kind: automations.ActionBash,
				Bash: &automations.BashAction{
					Run: "go build",
					Cache: []automations.BashCacheSpec{{
						Key:         "go-${{ hashFiles('go.sum') }}",
						RestoreKeys: []string{"go-"},
						Paths:       []string{"/go/pkg/mod"},
					}},
				},
			},
		},
	})
	_, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		ID:                 "trun_cache_1",
		Account:            "deployorg",
		AutomationID:       "app/build",
		Folder:             "/deployorg/app",
		Action:             automations.ActionBash,
		EventID:            "e_cache",
		DefinitionCommitID: headCommit,
		Status:             storage.AutomationRunRunning,
		Spec:               specBytes,
	}})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	tok := engine.RunToken("trun_cache_1", time.Now().Add(time.Hour))

	// Plan resolves ${{ hashFiles('go.sum') }} deterministically.
	planReq := httptest.NewRequest(http.MethodGet, "/automation-cache/plan", nil)
	planReq.Header.Set("Authorization", "Bearer "+tok)
	planRec := httptest.NewRecorder()
	runSvc.ServeCacheHTTP(planRec, planReq)
	if planRec.Code != http.StatusOK {
		t.Fatalf("plan = %d: %s", planRec.Code, planRec.Body.String())
	}
	var plan struct {
		Caches []ResolvedBashCache `json:"caches"`
	}
	if err := json.Unmarshal(planRec.Body.Bytes(), &plan); err != nil || len(plan.Caches) != 1 {
		t.Fatalf("decode plan: %v (%+v)", err, plan)
	}
	resolvedKey := plan.Caches[0].Key
	if !strings.HasPrefix(resolvedKey, "go-") || strings.Contains(resolvedKey, "hashFiles") {
		t.Fatalf("unexpected resolved cache key %q", resolvedKey)
	}

	// Put cache archive and verify exact hit + prefix fallback hit.
	archiveBytes := []byte("fake-gzip-cache-archive")
	putReq := httptest.NewRequest(http.MethodPut, "/automation-cache?key="+resolvedKey, bytes.NewReader(archiveBytes))
	putReq.Header.Set("Authorization", "Bearer "+tok)
	putRec := httptest.NewRecorder()
	runSvc.ServeCacheHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT cache = %d: %s", putRec.Code, putRec.Body.String())
	}

	exactReq := httptest.NewRequest(http.MethodGet, "/automation-cache?key="+resolvedKey+"&restore_keys=go-", nil)
	exactReq.Header.Set("Authorization", "Bearer "+tok)
	exactRec := httptest.NewRecorder()
	runSvc.ServeCacheHTTP(exactRec, exactReq)
	if exactRec.Code != http.StatusOK || exactRec.Header().Get("X-Cache-Hit") != "exact" {
		t.Fatalf("exact GET = %d hit=%q", exactRec.Code, exactRec.Header().Get("X-Cache-Hit"))
	}

	prefixReq := httptest.NewRequest(http.MethodGet, "/automation-cache?key=go-newer-miss&restore_keys=go-", nil)
	prefixReq.Header.Set("Authorization", "Bearer "+tok)
	prefixRec := httptest.NewRecorder()
	runSvc.ServeCacheHTTP(prefixRec, prefixReq)
	if prefixRec.Code != http.StatusOK || prefixRec.Header().Get("X-Cache-Hit") != "prefix" || prefixRec.Header().Get("X-Cache-Key") != resolvedKey {
		t.Fatalf("prefix GET = %d hit=%q key=%q", prefixRec.Code, prefixRec.Header().Get("X-Cache-Hit"), prefixRec.Header().Get("X-Cache-Key"))
	}
}

func TestAsyncHTTPCallbackAndIdempotentFinishRun(t *testing.T) {
	mem, engine, _, runSvc, _, _, _ := setupEnhancementsTestEnv(t, "version: 1\nautomations: {}\n")
	ctx := context.Background()

	specBytes, _ := json.Marshal(automations.RunSpec{
		Name: "hook",
		Automation: automations.Automation{
			Action: automations.Action{
				Kind: automations.ActionHTTP,
				HTTP: &automations.HTTPAction{URL: "https://deploy.example.com/hook", WaitForCallback: true},
			},
		},
	})
	_, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		ID:           "trun_http_cb",
		Account:      "deployorg",
		AutomationID: "app/hook",
		Folder:       "/deployorg/app",
		Action:       automations.ActionHTTP,
		EventID:      "e_cb",
		Status:       storage.AutomationRunWaiting,
		Spec:         specBytes,
	}})
	if err != nil {
		t.Fatalf("seed run: %v", err)
	}
	sig := engine.CallbackSignature("trun_http_cb")

	// Bad signature rejected.
	badReq := httptest.NewRequest(http.MethodPost, "/automation-callback/trun_http_cb/deadbeef", strings.NewReader(`{}`))
	badRec := httptest.NewRecorder()
	runSvc.ServeCallbackHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("bad sig = %d, want 403", badRec.Code)
	}

	// Progress callback appends logs, sets details_url and outputs, stays waiting.
	progBody := `{"lines":["migrating..."],"details_url":"https://ops.example.com/1","outputs":{"sha":"abc123"}}`
	progReq := httptest.NewRequest(http.MethodPost, "/automation-callback/trun_http_cb/"+sig, strings.NewReader(progBody))
	progRec := httptest.NewRecorder()
	runSvc.ServeCallbackHTTP(progRec, progReq)
	if progRec.Code != http.StatusOK {
		t.Fatalf("progress cb = %d: %s", progRec.Code, progRec.Body.String())
	}
	r, _ := mem.Automations.GetAutomationRun(ctx, "trun_http_cb")
	if r.Status != storage.AutomationRunWaiting || r.DetailsURL != "https://ops.example.com/1" || r.Outputs["sha"] != "abc123" {
		t.Fatalf("after progress cb: %+v", r)
	}

	// Terminal callback succeeds; duplicate retry is idempotent 200 OK.
	doneReq := httptest.NewRequest(http.MethodPost, "/automation-callback/trun_http_cb/"+sig, strings.NewReader(`{"outcome":"succeeded","lines":["done"]}`))
	doneRec := httptest.NewRecorder()
	runSvc.ServeCallbackHTTP(doneRec, doneReq)
	if doneRec.Code != http.StatusOK {
		t.Fatalf("terminal cb = %d: %s", doneRec.Code, doneRec.Body.String())
	}
	retryReq := httptest.NewRequest(http.MethodPost, "/automation-callback/trun_http_cb/"+sig, strings.NewReader(`{"outcome":"succeeded"}`))
	retryRec := httptest.NewRecorder()
	runSvc.ServeCallbackHTTP(retryRec, retryReq)
	if retryRec.Code != http.StatusOK {
		t.Fatalf("idempotent terminal retry = %d, want 200", retryRec.Code)
	}

	// FinishRun idempotency check.
	tok := engine.RunToken("trun_http_cb", time.Now().Add(time.Hour))
	res, err := runSvc.FinishRun(ctx, &corev1.FinishAutomationRunRequest{RunToken: tok, Outcome: "succeeded", Finish: true})
	if err != nil || res.GetStatus() != "succeeded" {
		t.Fatalf("idempotent FinishRun = (%v, %v), want succeeded", res, err)
	}
	if _, err := runSvc.FinishRun(ctx, &corev1.FinishAutomationRunRequest{RunToken: tok, Outcome: "failed", Finish: true}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("mismatched FinishRun err = %v, want FailedPrecondition", err)
	}
}

func TestSelfHostedRunnerClaimByAgentIDGroupAndLabel(t *testing.T) {
	yamlCfg := `
version: 1
automations:
  deploy-label:
    on: [manual]
    concurrency_group: prod-vm-group
    concurrency: collapse-queued
    action:
      bash:
        runs_on: prod-vm
        checkout: none
        run: "echo deployed-label"
  deploy-daemon-label:
    on: [manual]
    action:
      bash:
        runs_on: deploy-fleet
        checkout: none
        run: "echo deployed-daemon-label"
`
	mem, engine, autoSvc, runSvc, alice, bob, _ := setupEnhancementsTestEnv(t, yamlCfg)
	ctx := context.Background()

	// Register two agents: deploy-agent-1 (has server-managed daemon label deploy-fleet) and outsider-agent (not in org).
	agent1, err := mem.Auth.RegisterAgent(ctx, storage.RegisterAgentInput{
		Username: "deploy-agent-1", OwnerEmail: "alice@example.com", DisplayName: "Deploy Agent 1",
	})
	if err != nil {
		t.Fatalf("RegisterAgent agent1: %v", err)
	}
	outsider, err := mem.Auth.RegisterAgent(ctx, storage.RegisterAgentInput{
		Username: "outsider-agent", OwnerEmail: "other@example.com", DisplayName: "Outsider Agent",
	})
	if err != nil {
		t.Fatalf("RegisterAgent outsider: %v", err)
	}
	agent1Ctx := authctx.WithPrincipal(ctx, authctx.Principal{SubjectID: agent1.SubjectID, SubjectKind: "agent"})
	outsiderCtx := authctx.WithPrincipal(ctx, authctx.Principal{SubjectID: outsider.SubjectID, SubjectKind: "agent"})

	// Register a daemon for deploy-agent-1 under deployorg and authorize server-managed label deploy-fleet (agent1 is NOT an org admin!).
	agent1Daemon, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: agent1.SubjectID,
		Account:   "deployorg",
		Name:      "deploy-agent-1-box",
		Runtime:   "automation-runner",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon agent1: %v", err)
	}
	if _, err := mem.Agents.SetDaemonLabels(ctx, agent1Daemon.GetId(), []string{"deploy-fleet"}); err != nil {
		t.Fatalf("SetDaemonLabels: %v", err)
	}

	// 1. Test label targeting (admin-only when label != username and not server-managed).
	labelRun, err := autoSvc.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "deployorg", AutomationId: "app/deploy-label",
	})
	if err != nil {
		t.Fatalf("RunAutomation(deploy-label): %v", err)
	}
	// Engine.Drain must NOT touch or error the runs_on job even without DispatchURL.
	engine.Drain(ctx)
	stored, _ := mem.Automations.GetAutomationRun(ctx, labelRun.GetId())
	if stored.Status != storage.AutomationRunQueued || stored.RunsOn != "prod-vm" {
		t.Fatalf("after Drain: status=%s runs_on=%q, want queued/prod-vm", stored.Status, stored.RunsOn)
	}
	// Non-admin writer ("bobby") cannot claim an admin label job.
	bobReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg","label":"prod-vm"}`)).WithContext(bob)
	bobRec := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(bobRec, bobReq)
	if bobRec.Code != http.StatusNoContent {
		t.Fatalf("non-admin writer claim for label = %d, want 204", bobRec.Code)
	}
	// Unrelated outsider agent gets 403 Forbidden.
	outReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg","label":"prod-vm"}`)).WithContext(outsiderCtx)
	outRec := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(outRec, outReq)
	if outRec.Code != http.StatusForbidden {
		t.Fatalf("outsider claim = %d, want 403", outRec.Code)
	}
	// Admin ("alice") claims the label job cleanly.
	aliceReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg","label":"prod-vm"}`)).WithContext(alice)
	aliceRec := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(aliceRec, aliceReq)
	if aliceRec.Code != http.StatusOK {
		body, _ := io.ReadAll(aliceRec.Body)
		t.Fatalf("admin claim = %d: %s", aliceRec.Code, string(body))
	}
	var labelJob RunnerJob
	if err := json.Unmarshal(aliceRec.Body.Bytes(), &labelJob); err != nil {
		t.Fatalf("decode RunnerJob: %v", err)
	}
	if labelJob.RunID != labelRun.GetId() || labelJob.RunToken == "" || strings.TrimSpace(labelJob.Script) != "echo deployed-label" {
		t.Fatalf("unexpected RunnerJob: %+v", labelJob)
	}

	// 2. Test server-managed daemon label targeting (deploy-fleet): non-admin agent claims with NO --label!
	fleetRun, err := autoSvc.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "deployorg", AutomationId: "app/deploy-daemon-label",
	})
	if err != nil {
		t.Fatalf("RunAutomation(deploy-daemon-label): %v", err)
	}
	// Non-labeled writer ("bobby") does not match deploy-fleet -> 204.
	bobFleetReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg"}`)).WithContext(bob)
	bobFleetRec := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(bobFleetRec, bobFleetReq)
	if bobFleetRec.Code != http.StatusNoContent {
		t.Fatalf("non-labeled writer claim = %d, want 204", bobFleetRec.Code)
	}
	// Labeled daemon agent1 claims without needing org admin or --label!
	agent1Req := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg"}`)).WithContext(agent1Ctx)
	agent1Rec := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(agent1Rec, agent1Req)
	if agent1Rec.Code != http.StatusOK {
		body, _ := io.ReadAll(agent1Rec.Body)
		t.Fatalf("labeled daemon agent1 claim = %d: %s", agent1Rec.Code, string(body))
	}
	var fleetJob RunnerJob
	if err := json.Unmarshal(agent1Rec.Body.Bytes(), &fleetJob); err != nil || fleetJob.RunID != fleetRun.GetId() {
		t.Fatalf("unexpected fleet RunnerJob: %+v (%v)", fleetJob, err)
	}

	// Restricted/scoped API keys for agent1 (e.g. an ephemeral action.agent key)
	// must never be allowed to claim queued runner jobs, even without daemon_id.
	fleetRun2, err := autoSvc.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "deployorg", AutomationId: "app/deploy-daemon-label",
	})
	if err != nil {
		t.Fatalf("RunAutomation(deploy-daemon-label #2): %v", err)
	}
	scopedAgentKey, _, _, _, err := mem.Auth.CreateAPIKey(ctx, storage.CreateAPIKeyInput{
		ActorID:       agent1.SubjectID,
		Name:          "scoped-agent-ephemeral",
		HasSliceScope: true,
		SliceIDs:      []string{"slice_other"},
		MaxRole:       "contributor",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey(scoped agent1): %v", err)
	}
	scopedAgentCtx := authctx.WithPrincipal(ctx, authctx.Principal{
		SubjectID:     agent1.SubjectID,
		SubjectKind:   "agent",
		KeyID:         scopedAgentKey.ID,
		HasSliceScope: true,
		SliceIDs:      []string{"slice_other"},
		MaxRole:       "contributor",
	})
	scopedReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg"}`)).WithContext(scopedAgentCtx)
	scopedRec := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(scopedRec, scopedReq)
	if scopedRec.Code != http.StatusForbidden {
		t.Fatalf("scoped API key runner claim = %d (body=%s), want 403", scopedRec.Code, scopedRec.Body.String())
	}
	// Verify fleetRun2 remained queued and can still be claimed by the unrestricted runner.
	if runAfter, err := mem.Automations.GetAutomationRun(ctx, fleetRun2.GetId()); err != nil || runAfter.Status != storage.AutomationRunQueued {
		t.Fatalf("fleetRun2 status after rejected scoped claim = %+v (err=%v), want queued", runAfter, err)
	}
	agent1Req2 := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg"}`)).WithContext(agent1Ctx)
	agent1Rec2 := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(agent1Rec2, agent1Req2)
	if agent1Rec2.Code != http.StatusOK {
		t.Fatalf("unrestricted agent1 claim for fleetRun2 = %d: %s", agent1Rec2.Code, agent1Rec2.Body.String())
	}
	var fleetJob2 RunnerJob
	if err := json.Unmarshal(agent1Rec2.Body.Bytes(), &fleetJob2); err != nil || fleetJob2.RunID != fleetRun2.GetId() {
		t.Fatalf("unexpected fleetJob2 RunnerJob: %+v (%v)", fleetJob2, err)
	}

	// 3. Test direct agent ID targeting (agent_<hex>): only that exact agent can claim it.
	directSpec, _ := json.Marshal(automations.RunSpec{
		Name: "deploy-direct",
		Automation: automations.Automation{
			Action: automations.Action{
				Kind: automations.ActionBash,
				Bash: &automations.BashAction{
					RunsOn:   []string{agent1.SubjectID},
					Checkout: automations.BashCheckoutNone,
					Run:      "echo direct-agent",
				},
			},
		},
	})
	directCreated, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:            "deployorg",
		AutomationID:       "app/deploy-direct",
		Folder:             "/deployorg/app",
		Action:             automations.ActionBash,
		EventID:            "e_direct",
		DefinitionCommitID: labelRun.GetDefinitionCommitId(),
		RunsOn:             agent1.SubjectID,
		Spec:               directSpec,
		Status:             storage.AutomationRunQueued,
	}})
	if err != nil || len(directCreated) != 1 {
		t.Fatalf("seed direct agent run: %v", err)
	}
	// Even admin alice cannot claim a job targeted strictly at agent1's subject ID.
	aliceDirectReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg"}`)).WithContext(alice)
	aliceDirectRec := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(aliceDirectRec, aliceDirectReq)
	if aliceDirectRec.Code != http.StatusNoContent {
		t.Fatalf("non-matching admin claim for direct agent ID = %d, want 204", aliceDirectRec.Code)
	}
	// agent1 claims its own direct-ID job.
	agent1DirectReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg"}`)).WithContext(agent1Ctx)
	agent1DirectRec := httptest.NewRecorder()
	runSvc.ServeRunnerHTTP(agent1DirectRec, agent1DirectReq)
	if agent1DirectRec.Code != http.StatusOK {
		body, _ := io.ReadAll(agent1DirectRec.Body)
		t.Fatalf("direct agent1 claim = %d: %s", agent1DirectRec.Code, string(body))
	}
	var directJob RunnerJob
	if err := json.Unmarshal(agent1DirectRec.Body.Bytes(), &directJob); err != nil || directJob.RunID != directCreated[0].ID {
		t.Fatalf("unexpected direct RunnerJob: %+v (%v)", directJob, err)
	}
}

func TestAutomationDaemonRuntimeAllowsStandby(t *testing.T) {
	_, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	_, disconnect := connectTestDaemon(t, ctx, handlers, "prod-automation-agent", automationDaemonRuntime)
	defer disconnect()

	poll, err := handlers.Agent.StandbyPoll(ctx, &corev1.StandbyPollRequest{
		Name:    "prod-automation-agent",
		Runtime: automationDaemonRuntime,
	})
	if err != nil || poll.GetDaemonId() == "" {
		t.Fatalf("StandbyPoll on automation daemon = (%v, %v), want ok", poll, err)
	}
}

func TestRunnerClaimBlocksMetadataAndLabelSpoofing(t *testing.T) {
	yamlCfg := `
version: 1
automations:
  os-job:
    on: [manual]
    secrets: [DEPLOY_KEY]
    action:
      bash:
        runs_on: [linux]
        checkout: none
        run: "echo os-ok"
  label-job:
    on: [manual]
    secrets: [DEPLOY_KEY]
    action:
      bash:
        runs_on: [prod-vm]
        checkout: none
        run: "echo label-ok"
`
	mem, h := newMemoryHandlers()
	ctx := context.Background()
	alice := asUser(t, h, "owner_alice", "alice")
	bob := asUser(t, h, "user_bobby", "bobby")
	outsider := asUser(t, h, "user_outsider", "outsider")
	labelUser := asUser(t, h, "user_label", "prod-vm")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "deployorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{Account: "deployorg", Username: "bobby", Role: "writer"}); err != nil {
		t.Fatalf("InviteAccountMember: %v", err)
	}
	if _, err := h.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{Account: "deployorg", Accept: true}); err != nil {
		t.Fatalf("RespondToInvitation: %v", err)
	}

	homeRef := &corev1.SliceRef{Account: "deployorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/deployorg/app/.gitslice/config.yaml", yamlCfg)

	engine := automations.NewEngine(automations.Stores{
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree:                h.Automation.Tree,
		CallbackBaseURL:     "https://api.gitslice.io",
		DispatchSecret:      "runner-spoof-test-secret",
		AllowPrivateTargets: true,
	})
	h.Automation.Automations = mem.Automations
	h.AutomationRun.Automations = mem.Automations
	h.setAutomationEngine(engine)

	if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "deployorg",
		Name:    "DEPLOY_KEY",
		Value:   "super-secret-deploy-key",
		Scope:   &corev1.SecretScope{Paths: []string{"/deployorg/app"}},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	if _, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "deployorg", AutomationId: "app/os-job",
	}); err != nil {
		t.Fatalf("RunAutomation(os-job): %v", err)
	}
	if _, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "deployorg", AutomationId: "app/label-job",
	}); err != nil {
		t.Fatalf("RunAutomation(label-job): %v", err)
	}

	// 1. Outsider spoofing metadata.os="linux" must get 403 and never steal secrets.
	outOSReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg","metadata":{"os":"linux","arch":"amd64"}}`)).WithContext(outsider)
	outOSRec := httptest.NewRecorder()
	h.AutomationRun.ServeRunnerHTTP(outOSRec, outOSReq)
	if outOSRec.Code != http.StatusForbidden {
		t.Fatalf("outsider OS spoof status = %d body=%s, want 403", outOSRec.Code, outOSRec.Body.String())
	}

	// 2. Non-admin member spoofing metadata.os="linux" must get 204 and not register under deployorg.
	bobOSReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg","name":"rogue-vm","metadata":{"os":"linux","arch":"amd64"}}`)).WithContext(bob)
	bobOSRec := httptest.NewRecorder()
	h.AutomationRun.ServeRunnerHTTP(bobOSRec, bobOSReq)
	if bobOSRec.Code != http.StatusNoContent {
		t.Fatalf("non-admin OS spoof status = %d body=%s, want 204", bobOSRec.Code, bobOSRec.Body.String())
	}
	if bobDaemons, err := mem.Agents.ListDaemons(ctx, "user_bobby"); err == nil && len(bobDaemons) != 0 {
		t.Fatalf("non-admin should not register standalone daemon under deployorg, got %+v", bobDaemons)
	}

	// 3. Outsider whose personal username equals the label ("prod-vm") must get 403.
	spoofUserReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg"}`)).WithContext(labelUser)
	spoofUserRec := httptest.NewRecorder()
	h.AutomationRun.ServeRunnerHTTP(spoofUserRec, spoofUserReq)
	if spoofUserRec.Code != http.StatusForbidden {
		t.Fatalf("outsider username==label status = %d body=%s, want 403", spoofUserRec.Code, spoofUserRec.Body.String())
	}

	// 4. Non-admin labeling their own personal daemon ("bobby") and passing daemon_id
	//    to deployorg must NOT grant "prod-vm" trusted labels inside deployorg.
	bobDaemon, err := h.Agent.StandbyPoll(bob, &corev1.StandbyPollRequest{
		Name: "bob-personal", Runtime: automationDaemonRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("StandbyPoll(bob): %v", err)
	}
	if _, err := h.Agent.SetDaemonLabels(bob, &corev1.SetDaemonLabelsRequest{
		DaemonId: bobDaemon.GetDaemonId(), Labels: []string{"prod-vm"},
	}); err != nil {
		t.Fatalf("SetDaemonLabels(bob personal): %v", err)
	}
	bobCrossReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg","daemon_id":"`+bobDaemon.GetDaemonId()+`"}`)).WithContext(bob)
	bobCrossRec := httptest.NewRecorder()
	h.AutomationRun.ServeRunnerHTTP(bobCrossRec, bobCrossReq)
	if bobCrossRec.Code != http.StatusNoContent {
		t.Fatalf("cross-account daemon_id label transplant status = %d body=%s, want 204", bobCrossRec.Code, bobCrossRec.Body.String())
	}

	// 5. Account admin alice legitimately claims the linux job via metadata.os.
	aliceOSReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg","metadata":{"os":"linux","arch":"amd64"}}`)).WithContext(alice)
	aliceOSRec := httptest.NewRecorder()
	h.AutomationRun.ServeRunnerHTTP(aliceOSRec, aliceOSReq)
	if aliceOSRec.Code != http.StatusOK {
		t.Fatalf("admin OS claim status = %d body=%s, want 200", aliceOSRec.Code, aliceOSRec.Body.String())
	}
}

func TestRunnerClaimBlocksOrgMemberUsernameLabelCollision(t *testing.T) {
	yamlCfg := `
version: 1
automations:
  prod-deploy:
    on: [manual]
    secrets: [DEPLOY_KEY]
    action:
      bash:
        runs_on: [prod-vm]
        checkout: none
        run: "echo prod-deploy"
  sec-triage:
    on: [manual]
    action:
      agent:
        runs_on: [security-agent]
        harness: claude
        slice: deployorg/app
        role: contributor
        prompt: "Triage alert"
`
	mem, h := newMemoryHandlers()
	ctx := context.Background()
	alice := asUser(t, h, "owner_alice", "alice")
	prodVMReader := asUser(t, h, "user_prod_vm", "prod-vm")
	secAgentWriter := asUser(t, h, "user_sec_agent", "security-agent")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "deployorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	for _, m := range []struct {
		username string
		role     string
		ctx      context.Context
	}{
		{username: "prod-vm", role: "reader", ctx: prodVMReader},
		{username: "security-agent", role: "writer", ctx: secAgentWriter},
	} {
		if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{
			Account:  "deployorg",
			Username: m.username,
			Role:     m.role,
		}); err != nil {
			t.Fatalf("InviteAccountMember(%s): %v", m.username, err)
		}
		if _, err := h.Auth.RespondToInvitation(m.ctx, &corev1.RespondToInvitationRequest{
			Account: "deployorg",
			Accept:  true,
		}); err != nil {
			t.Fatalf("RespondToInvitation(%s): %v", m.username, err)
		}
	}

	homeRef := &corev1.SliceRef{Account: "deployorg", Slice: "home"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "deployorg", Slice: "app"},
		Visibility:    "private",
		IncludedPaths: []string{"/deployorg/app"},
	}); err != nil {
		t.Fatalf("CreateSlice(deployorg/app): %v", err)
	}
	commitSliceFile(t, alice, h, mem, homeRef, "/deployorg/app/.gitslice/config.yaml", yamlCfg)

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree:                h.Automation.Tree,
		CallbackBaseURL:     "https://api.gitslice.io",
		DispatchSecret:      "runner-collision-test-secret",
		AllowPrivateTargets: true,
	})
	h.Automation.Automations = mem.Automations
	h.AutomationRun.Automations = mem.Automations
	h.setAutomationEngine(engine)

	if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "deployorg",
		Name:    "DEPLOY_KEY",
		Value:   "super-secret-prod-key",
		Scope:   &corev1.SecretScope{Paths: []string{"/deployorg/app"}},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	bashRun, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "deployorg", AutomationId: "app/prod-deploy",
	})
	if err != nil {
		t.Fatalf("RunAutomation(prod-deploy): %v", err)
	}
	agentRun, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "deployorg", AutomationId: "app/sec-triage",
	})
	if err != nil {
		t.Fatalf("RunAutomation(sec-triage): %v", err)
	}

	// 1. Non-admin org reader whose username == "prod-vm" MUST NOT claim the
	//    runs_on: [prod-vm] bash job (neither with nor without explicit label).
	for _, body := range []string{
		`{"account":"deployorg"}`,
		`{"account":"deployorg","label":"prod-vm","labels":["prod-vm"]}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(body)).WithContext(prodVMReader)
		rec := httptest.NewRecorder()
		h.AutomationRun.ServeRunnerHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("org reader username==prod-vm claim(%s) = %d body=%s, want 204", body, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "super-secret-prod-key") {
			t.Fatalf("secret leaked to username-colliding reader")
		}
	}

	// 2. Non-admin org writer whose username == "security-agent" MUST NOT claim
	//    the runs_on: [security-agent] agent job or receive a minted ephemeral key.
	for _, body := range []string{
		`{"account":"deployorg","agent_harnesses":["claude"]}`,
		`{"account":"deployorg","label":"security-agent","agent_harnesses":["claude"]}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(body)).WithContext(secAgentWriter)
		rec := httptest.NewRecorder()
		h.AutomationRun.ServeRunnerHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("org writer username==security-agent claim(%s) = %d body=%s, want 204", body, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "gsk_") {
			t.Fatalf("ephemeral token leaked to username-colliding writer")
		}
	}

	// Verify both runs remained queued.
	for _, id := range []string{bashRun.GetId(), agentRun.GetId()} {
		stored, err := mem.Automations.GetAutomationRun(ctx, id)
		if err != nil || stored.Status != storage.AutomationRunQueued {
			t.Fatalf("run %s after blocked claims = (%+v, %v), want queued", id, stored, err)
		}
	}

	// 3. A legitimately enrolled non-admin runner daemon with server-managed label
	//    "prod-vm" CAN claim the prod-deploy job.
	enrolledAgent, err := mem.Auth.RegisterAgent(ctx, storage.RegisterAgentInput{
		Username: "fleet-worker-1", OwnerEmail: "alice@example.com", DisplayName: "Fleet Worker 1",
	})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	enrolledDaemon, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: enrolledAgent.SubjectID,
		Account:   "deployorg",
		Name:      "fleet-box-1",
		Runtime:   "automation-runner",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon: %v", err)
	}
	if _, err := mem.Agents.SetDaemonLabels(ctx, enrolledDaemon.GetId(), []string{"prod-vm"}); err != nil {
		t.Fatalf("SetDaemonLabels: %v", err)
	}
	enrolledCtx := authctx.WithPrincipal(ctx, authctx.Principal{SubjectID: enrolledAgent.SubjectID, SubjectKind: "agent"})
	enrolledReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg"}`)).WithContext(enrolledCtx)
	enrolledRec := httptest.NewRecorder()
	h.AutomationRun.ServeRunnerHTTP(enrolledRec, enrolledReq)
	if enrolledRec.Code != http.StatusOK {
		t.Fatalf("enrolled daemon claim = %d body=%s, want 200", enrolledRec.Code, enrolledRec.Body.String())
	}
	var claimedBash RunnerJob
	if err := json.Unmarshal(enrolledRec.Body.Bytes(), &claimedBash); err != nil || claimedBash.RunID != bashRun.GetId() || claimedBash.Secrets["DEPLOY_KEY"] != "super-secret-prod-key" {
		t.Fatalf("unexpected enrolled daemon RunnerJob: %+v (%v)", claimedBash, err)
	}

	// 4. Account admin explicitly claiming label "security-agent" with matching
	//    harness CAN claim the agent job.
	adminReq := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg","label":"security-agent","agent_harnesses":["claude"]}`)).WithContext(alice)
	adminRec := httptest.NewRecorder()
	h.AutomationRun.ServeRunnerHTTP(adminRec, adminReq)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin agent claim = %d body=%s, want 200", adminRec.Code, adminRec.Body.String())
	}
	var claimedAgent RunnerJob
	if err := json.Unmarshal(adminRec.Body.Bytes(), &claimedAgent); err != nil || claimedAgent.RunID != agentRun.GetId() {
		t.Fatalf("unexpected admin agent RunnerJob: %+v (%v)", claimedAgent, err)
	}
}

func TestRunnerClaimBlocksForeignDaemonLabelForgeryAndSingleSliceEscalation(t *testing.T) {
	mem, h := newMemoryHandlers()
	ctx := context.Background()
	alice := asUser(t, h, "owner_alice", "alice")
	bob := asUser(t, h, "user_bobby", "bobby")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "deployorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{
		Account: "deployorg", Username: "bobby", Role: "reader",
	}); err != nil {
		t.Fatalf("InviteAccountMember(bobby): %v", err)
	}
	if _, err := h.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{
		Account: "deployorg", Accept: true,
	}); err != nil {
		t.Fatalf("RespondToInvitation(bobby): %v", err)
	}

	sandboxRef := &corev1.SliceRef{Account: "deployorg", Slice: "sandbox"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           sandboxRef,
		Visibility:    "private",
		IncludedPaths: []string{"/deployorg/sandbox"},
	}); err != nil {
		t.Fatalf("CreateSlice(sandbox): %v", err)
	}
	prodRef := &corev1.SliceRef{Account: "deployorg", Slice: "prod"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           prodRef,
		Visibility:    "private",
		IncludedPaths: []string{"/deployorg/prod"},
	}); err != nil {
		t.Fatalf("CreateSlice(prod): %v", err)
	}

	// Register Bob's personal/foreign daemon (daemon.Account == "bobby").
	bobDaemon, err := mem.Agents.RegisterDaemon(bob, storage.AgentDaemonInput{
		SubjectID: optionalSubject(bob), Account: "bobby", Name: "bob-box", Runtime: automationDaemonRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon(bob): %v", err)
	}

	// Bob exposes his foreign daemon ONLY to deployorg/sandbox, and Alice enrolls it ONLY on deployorg/sandbox.
	if _, err := h.Runner.ExposeRunner(bob, &corev1.ExposeDaemonRequest{
		DaemonId: bobDaemon.GetId(), Slice: sandboxRef,
	}); err != nil {
		t.Fatalf("ExposeRunner(sandbox): %v", err)
	}
	if _, err := h.Slice.SetSliceCIDaemon(alice, &corev1.SetSliceCIDaemonRequest{
		Slice: sandboxRef, DaemonId: bobDaemon.GetId(), Add: true,
	}); err != nil {
		t.Fatalf("SetSliceCIDaemon(sandbox): %v", err)
	}

	// Bob sets a privileged label and renames his own foreign daemon to "prod-vm".
	if _, err := h.Runner.SetRunnerLabels(bob, &corev1.SetDaemonLabelsRequest{
		DaemonId: bobDaemon.GetId(), Labels: []string{"prod-vm"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels(bob): %v", err)
	}
	if _, err := h.Runner.RenameRunner(bob, &corev1.RenameDaemonRequest{
		DaemonId: bobDaemon.GetId(), DisplayName: "prod-vm",
	}); err != nil {
		t.Fatalf("RenameRunner(bob): %v", err)
	}

	homeRef := &corev1.SliceRef{Account: "deployorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/deployorg/prod/.gitslice/config.yaml", `version: 1
automations:
  prod-labeled:
    on: [manual]
    secrets: [PROD_SECRET]
    action:
      bash:
        runs_on: [prod-vm]
        checkout: none
        run: "echo prod"
  prod-any:
    on: [manual]
    secrets: [PROD_SECRET]
    action:
      bash:
        image: alpine
        checkout: none
        run: "echo any"
  targeted-bob:
    on: [manual]
    action:
      bash:
        runs_on: ["`+bobDaemon.GetId()+`"]
        checkout: none
        run: "echo targeted"
`)

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree:                h.Automation.Tree,
		CallbackBaseURL:     "https://api.gitslice.io",
		DispatchSecret:      "foreign-label-test-secret",
		AllowPrivateTargets: true,
	})
	h.Automation.Automations = mem.Automations
	h.AutomationRun.Automations = mem.Automations
	h.setAutomationEngine(engine)

	if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "deployorg",
		Name:    "PROD_SECRET",
		Value:   "top-secret-prod-token",
		Scope:   &corev1.SecretScope{Paths: []string{"/deployorg/prod"}},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	labeledRun, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "deployorg", AutomationId: "prod/prod-labeled",
	})
	if err != nil {
		t.Fatalf("RunAutomation(prod-labeled): %v", err)
	}
	untargetedRun, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "deployorg", AutomationId: "prod/prod-any",
	})
	if err != nil {
		t.Fatalf("RunAutomation(prod-any): %v", err)
	}

	// 1. Single-slice enrollment on deployorg/sandbox MUST NOT allow Bob's foreign
	//    daemon to claim account-wide or labeled jobs in deployorg/prod.
	for _, body := range []string{
		`{"account":"deployorg","daemon_id":"` + bobDaemon.GetId() + `"}`,
		`{"account":"deployorg"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(body)).WithContext(bob)
		rec := httptest.NewRecorder()
		h.AutomationRun.ServeRunnerHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("single-slice foreign daemon claim(%s) = %d body=%s, want 204", body, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "top-secret-prod-token") {
			t.Fatalf("PROD_SECRET leaked to single-slice-enrolled foreign daemon")
		}
	}

	// 2. Even if Alice enrolls Bob's foreign daemon in deployorg's account CI pool,
	//    Bob's self-managed labels/name ("prod-vm") on his foreign daemon MUST NOT
	//    be trusted to claim runs_on: [prod-vm] jobs in deployorg.
	if _, err := h.Runner.ExposeRunner(bob, &corev1.ExposeDaemonRequest{
		DaemonId: bobDaemon.GetId(), Slice: homeRef,
	}); err != nil {
		t.Fatalf("ExposeRunner(home): %v", err)
	}
	if _, err := h.Slice.SetAccountCIDaemon(alice, &corev1.SetAccountCIDaemonRequest{
		Account: "deployorg", DaemonId: bobDaemon.GetId(), Add: true,
	}); err != nil {
		t.Fatalf("SetAccountCIDaemon(bobDaemon): %v", err)
	}
	// Cancel prod-any so only prod-labeled is queued for this assertion.
	if _, err := h.Automation.CancelAutomationRun(alice, &corev1.CancelAutomationRunRequest{
		RunId: untargetedRun.GetId(),
	}); err != nil {
		t.Fatalf("CancelAutomationRun(prod-any): %v", err)
	}
	for _, body := range []string{
		`{"account":"deployorg","daemon_id":"` + bobDaemon.GetId() + `"}`,
		`{"account":"deployorg"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(body)).WithContext(bob)
		rec := httptest.NewRecorder()
		h.AutomationRun.ServeRunnerHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("foreign account-pool daemon forged label claim(%s) = %d body=%s, want 204", body, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "top-secret-prod-token") {
			t.Fatalf("PROD_SECRET leaked via foreign daemon label forgery")
		}
	}
	storedLabeled, err := mem.Automations.GetAutomationRun(ctx, labeledRun.GetId())
	if err != nil || storedLabeled.Status != storage.AutomationRunQueued {
		t.Fatalf("prod-labeled run = (%+v, %v), want queued", storedLabeled, err)
	}

	// 3. Explicit agent:<daemon_id> targeting still allows Bob's daemon to claim its own job.
	targetedRun, err := h.Automation.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account: "deployorg", AutomationId: "prod/targeted-bob",
	})
	if err != nil {
		t.Fatalf("RunAutomation(targeted-bob): %v", err)
	}
	reqTargeted := httptest.NewRequest(http.MethodPost, "/automation-runner/claim", strings.NewReader(`{"account":"deployorg","daemon_id":"`+bobDaemon.GetId()+`"}`)).WithContext(bob)
	recTargeted := httptest.NewRecorder()
	h.AutomationRun.ServeRunnerHTTP(recTargeted, reqTargeted)
	if recTargeted.Code != http.StatusOK {
		t.Fatalf("explicit agent:<daemon_id> claim = %d body=%s, want 200", recTargeted.Code, recTargeted.Body.String())
	}
	var claimedTargeted RunnerJob
	if err := json.Unmarshal(recTargeted.Body.Bytes(), &claimedTargeted); err != nil || claimedTargeted.RunID != targetedRun.GetId() {
		t.Fatalf("claimed targeted job = %+v (%v), want %s", claimedTargeted, err, targetedRun.GetId())
	}
}
