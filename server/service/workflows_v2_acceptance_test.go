package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/codeintel"
	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func setupAcceptanceEnv(t *testing.T, dispatchURL, dispatchSecret string) (*memory.Stores, *Handlers, *WorkflowEngine) {
	t.Helper()
	mem := memory.New()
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
	return mem, handlers, engine
}

func commitFilesOnSlice(t *testing.T, ctx context.Context, h *Handlers, sliceRef *corev1.SliceRef, files map[string]string) string {
	t.Helper()
	ref, err := h.Repository.GetRef(ctx, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	baseCommit := ref.GetCommitId()
	cs, err := h.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommit,
		Title:          "seed files",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	var edits []*corev1.FileEdit
	for p, content := range files {
		up, err := h.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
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
	if _, err := h.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: baseCommit,
		FileEdits:    edits,
	}); err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	sub, err := h.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: cs.GetId()})
	if err != nil {
		t.Fatalf("SubmitChangeset: %v", err)
	}
	if sub.GetNewRefCommitId() != "" {
		return sub.GetNewRefCommitId()
	}
	if _, err := h.Changeset.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	after, err := h.Repository.GetRef(ctx, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatalf("GetRef after publish: %v", err)
	}
	return after.GetCommitId()
}

func projectAccountCatalog(t *testing.T, ctx context.Context, mem *memory.Stores, engine *WorkflowEngine, account, headCommitID string) {
	t.Helper()
	commit, err := mem.Repository.GetCommit(ctx, headCommitID)
	if err != nil {
		t.Fatalf("GetCommit(%s): %v", headCommitID, err)
	}
	proj := engine.NewWorkflowProjector()
	if err := proj.Project(ctx, projector.ProjectRequest{
		Ref:        storage.DefaultTargetRef,
		Account:    account,
		CommitID:   headCommitID,
		RootTreeID: commit.GetRootTreeId(),
		Full:       true,
	}); err != nil {
		t.Fatalf("WorkflowProjector.Project(%s): %v", account, err)
	}
}

func createChangesetOnSlice(t *testing.T, ctx context.Context, h *Handlers, sliceRef *corev1.SliceRef, baseCommit, title string, files map[string]string) (*corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	cs, err := h.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommit,
		Title:          title,
	})
	if err != nil {
		t.Fatalf("CreateChangeset(%s): %v", title, err)
	}
	var edits []*corev1.FileEdit
	for p, content := range files {
		up, err := h.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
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
	ps, err := h.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: baseCommit,
		FileEdits:    edits,
	})
	if err != nil {
		t.Fatalf("UpdateChangeset(%s): %v", title, err)
	}
	refreshed, err := h.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: cs.GetId()})
	if err != nil {
		t.Fatalf("GetChangeset(%s): %v", cs.GetId(), err)
	}
	return refreshed, ps
}

func evaluateChangesetSubject(t *testing.T, ctx context.Context, mem *memory.Stores, engine *WorkflowEngine, account string, cs *corev1.Changeset, sl *corev1.Slice, ps *corev1.Patchset, actorID string) {
	t.Helper()
	ev := storage.Event{
		ID:             "ev_" + cs.GetId() + "_" + ps.GetId(),
		Kind:           storage.EventChangesetCreated,
		AccountID:      account,
		ActorSubjectID: actorID,
		ChangesetID:    cs.GetId(),
		PatchsetID:     ps.GetId(),
		SliceID:        sl.GetId(),
		TargetRef:      storage.DefaultTargetRef,
		CreatedAt:      time.Now().UTC(),
	}
	if err := engine.FanOut(ctx, ev, storage.EventEntities{Changeset: cs, Slice: sl}, []byte(`{}`)); err != nil {
		t.Fatalf("engine.FanOut: %v", err)
	}
}

func runHostedRunToCompletion(t *testing.T, h *Handlers, dispatchSecret, runID, conclusion string) {
	t.Helper()
	started, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId:         runID,
		DispatcherKey: dispatchSecret,
	})
	if err != nil {
		t.Fatalf("StartRun(%s): %v", runID, err)
	}
	exitCode := int32(0)
	if conclusion != "success" {
		exitCode = 1
	}
	if _, err := h.WorkflowRun.FinishRun(context.Background(), &corev1.FinishWorkflowRunRequest{
		RunToken:   started.GetRunToken(),
		Conclusion: conclusion,
		ExitCode:   exitCode,
	}); err != nil {
		t.Fatalf("FinishRun(%s): %v", runID, err)
	}
}

// Archetype 1: Small library (single root .gitslice/config.yaml with checks: shorthand).
func TestWorkflowV2Acceptance_Archetype1_SmallLibrary(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	const secret = "arch1-secret"
	mem, h, engine := setupAcceptanceEnv(t, dispatchSrv.URL, secret)
	mem.AddAccount("user_lib", "smalllib")
	sliceRef := &corev1.SliceRef{Account: "smalllib", Slice: "home"}
	ctx := authctx.WithSubjectID(context.Background(), "user_lib")
	sl, err := mem.Slices.Resolve(ctx, sliceRef)
	if err != nil {
		t.Fatalf("resolve smalllib/home: %v", err)
	}

	head := commitFilesOnSlice(t, ctx, h, sliceRef, map[string]string{
		"/smalllib/.gitslice/config.yaml": `version: 2
checks:
  unit:
    required: true
    runs_on: hosted
    run: go test ./...
  vet:
    required: true
    runs_on: hosted
    run: go vet ./...
`,
		"/smalllib/lib.go": "package smalllib\n",
	})
	projectAccountCatalog(t, ctx, mem, engine, "smalllib", head)

	list, err := h.Workflow.ListWorkflows(ctx, &corev1.ListWorkflowsRequest{Account: "smalllib"})
	if err != nil || len(list.GetWorkflows()) != 2 {
		t.Fatalf("ListWorkflows smalllib = (%+v, %v), want 2 shorthand checks", list, err)
	}

	cs, ps := createChangesetOnSlice(t, ctx, h, sliceRef, head, "add helper", map[string]string{
		"/smalllib/lib.go": "package smalllib\nfunc Add(a, b int) int { return a + b }\n",
	})
	evaluateChangesetSubject(t, ctx, mem, engine, "smalllib", cs, sl, ps, "user_lib")

	// Required checks block submit until both pass.
	if _, err := h.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: cs.GetId()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("submit while pending = %v, want FailedPrecondition", err)
	}
	runs, err := h.Workflow.ListRuns(ctx, &corev1.ListRunsRequest{Account: "smalllib", ChangesetId: cs.GetId(), PatchsetId: ps.GetId()})
	if err != nil || len(runs.GetRuns()) != 2 {
		t.Fatalf("ListRuns = (%+v, %v), want 2", runs, err)
	}
	for _, r := range runs.GetRuns() {
		runHostedRunToCompletion(t, h, secret, r.GetId(), "success")
	}
	if _, err := h.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatalf("submit after passing shorthand checks failed: %v", err)
	}
}

// Archetype 2: Large monorepo with colliding folder check names (backend/test vs frontend/test + root check spine).
func TestWorkflowV2Acceptance_Archetype2_LargeMonorepoCollidingChecks(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	const secret = "arch2-secret"
	mem, h, engine := setupAcceptanceEnv(t, dispatchSrv.URL, secret)
	mem.AddAccount("user_mono", "monorepo")
	sliceRef := &corev1.SliceRef{Account: "monorepo", Slice: "home"}
	ctx := authctx.WithSubjectID(context.Background(), "user_mono")
	sl, err := mem.Slices.Resolve(ctx, sliceRef)
	if err != nil {
		t.Fatalf("resolve monorepo/home: %v", err)
	}

	head := commitFilesOnSlice(t, ctx, h, sliceRef, map[string]string{
		"/monorepo/.gitslice/config.yaml": `version: 2
checks:
  license:
    required: true
    runs_on: hosted
    run: echo check-license
`,
		"/monorepo/backend/.gitslice/config.yaml": `version: 2
checks:
  test:
    required: true
    runs_on: hosted
    run: echo backend-test
`,
		"/monorepo/frontend/.gitslice/config.yaml": `version: 2
checks:
  test:
    required: true
    runs_on: hosted
    run: echo frontend-test
`,
	})
	projectAccountCatalog(t, ctx, mem, engine, "monorepo", head)

	// 1. Touching ONLY backend/ resolves folder spine (/monorepo + /monorepo/backend) -> [backend/test, license], NOT frontend/test.
	csBack, psBack := createChangesetOnSlice(t, ctx, h, sliceRef, head, "backend change", map[string]string{
		"/monorepo/backend/api.go": "package backend\n",
	})
	evaluateChangesetSubject(t, ctx, mem, engine, "monorepo", csBack, sl, psBack, "user_mono")
	checksBack, err := h.Check.ListChecks(ctx, &corev1.ListChecksRequest{ChangesetId: csBack.GetId(), PatchsetId: psBack.GetId()})
	if err != nil {
		t.Fatalf("ListChecks backend: %v", err)
	}
	gotKeysBack := map[string]bool{}
	for _, c := range checksBack.GetChecks() {
		gotKeysBack[c.GetCheckKey()] = true
	}
	if len(gotKeysBack) != 2 || !gotKeysBack["backend/test"] || !gotKeysBack["license"] || gotKeysBack["frontend/test"] {
		t.Fatalf("backend-only folder spine check keys = %v, want {backend/test, license}", gotKeysBack)
	}

	// 2. Touching BOTH backend/ and frontend/ produces distinct non-colliding keys backend/test, frontend/test, and license.
	csBoth, psBoth := createChangesetOnSlice(t, ctx, h, sliceRef, head, "cross-stack change", map[string]string{
		"/monorepo/backend/api.go":  "package backend\nconst V = 2\n",
		"/monorepo/frontend/app.ts": "export const v = 2;\n",
	})
	evaluateChangesetSubject(t, ctx, mem, engine, "monorepo", csBoth, sl, psBoth, "user_mono")

	runsBoth, err := h.Workflow.ListRuns(ctx, &corev1.ListRunsRequest{Account: "monorepo", ChangesetId: csBoth.GetId(), PatchsetId: psBoth.GetId()})
	if err != nil || len(runsBoth.GetRuns()) != 3 {
		t.Fatalf("expected 3 distinct workflow runs for cross-stack changeset, got (%+v, %v)", runsBoth, err)
	}
	// Pass backend/test and license ONLY; leave frontend/test pending -> submit MUST remain blocked!
	var frontendRunID string
	for _, r := range runsBoth.GetRuns() {
		if r.GetWorkflowId() == "frontend/test" {
			frontendRunID = r.GetId()
			continue
		}
		runHostedRunToCompletion(t, h, secret, r.GetId(), "success")
	}
	if frontendRunID == "" {
		t.Fatal("missing frontend/test run")
	}
	if _, err := h.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: csBoth.GetId()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("passing backend/test MUST NOT satisfy frontend/test: submit err = %v", err)
	}
	runHostedRunToCompletion(t, h, secret, frontendRunID, "success")
	if _, err := h.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: csBoth.GetId()}); err != nil {
		t.Fatalf("submit after all 3 distinct monorepo checks passed: %v", err)
	}
}

// Archetype 3 + Row 25: Public contributor fork project (ApprovePatchsetCI & AllowPatchsetSecrets + confidential cache isolation).
func TestWorkflowV2Acceptance_Archetype3_PublicForkAndCacheIsolation(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	const secret = "arch3-secret"
	mem, h, engine := setupAcceptanceEnv(t, dispatchSrv.URL, secret)
	mem.AddAccount("user_maint", "ossproj")
	mem.AddAccount("user_ext", "extcontrib")
	sliceRef := &corev1.SliceRef{Account: "ossproj", Slice: "repo"}
	sl := mem.PutSlice(sliceRef, []string{"/ossproj/repo"}, "public")
	maintCtx := authctx.WithSubjectID(context.Background(), "user_maint")
	extCtx := authctx.WithSubjectID(context.Background(), "user_ext")

	if _, err := h.Secret.CreateSecret(maintCtx, &corev1.CreateSecretRequest{
		Account: "ossproj",
		Name:    "SIGNING_KEY",
		Value:   "top-secret-signing-key",
		Scope:   &corev1.SecretScope{Paths: []string{"/ossproj/repo"}},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	head := commitFilesOnSlice(t, maintCtx, h, sliceRef, map[string]string{
		"/ossproj/repo/.gitslice/config.yaml": `version: 2
checks:
  ci:
    required: true
    runs_on: hosted
    secrets: [SIGNING_KEY]
    caches:
      - key: secret-cache
        paths: [.secret-cache]
    run: echo ci
`,
		"/ossproj/repo/.gitslice/workflows/warm-cache.yaml": `version: 2
on: [manual]
runs_on: hosted
bash:
  runtime: go
  caches:
    - key: trusted-private
      paths: [.priv]
    - key: public-shared
      paths: [.shared]
      share_with_untrusted_read: true
  run: echo warm
`,
		"/ossproj/repo/main.go": "package repo\n",
	})
	projectAccountCatalog(t, maintCtx, mem, engine, "ossproj", head)

	// 1. Seed 3 cache tiers from trusted runs:
	//    (a) confidential=true (from secret-bearing check workflow via trusted changeset)
	//    (b) confidential=false, share_with_untrusted_read=false
	//    (c) confidential=false, share_with_untrusted_read=true
	csMaint, psMaint := createChangesetOnSlice(t, maintCtx, h, sliceRef, head, "maintainer warm secret cache", map[string]string{
		"/ossproj/repo/main.go": "package repo\nconst M = 1\n",
	})
	evaluateChangesetSubject(t, maintCtx, mem, engine, "ossproj", csMaint, sl, psMaint, "user_maint")
	maintRuns, _ := h.Workflow.ListRuns(maintCtx, &corev1.ListRunsRequest{Account: "ossproj", ChangesetId: csMaint.GetId(), PatchsetId: psMaint.GetId()})
	if len(maintRuns.GetRuns()) != 1 {
		t.Fatalf("expected 1 maintainer run, got %d", len(maintRuns.GetRuns()))
	}
	maintStart, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId: maintRuns.GetRuns()[0].GetId(), DispatcherKey: secret,
	})
	if err != nil {
		t.Fatalf("StartRun maintainer: %v", err)
	}
	if maintStart.GetSecrets()["SIGNING_KEY"] != "top-secret-signing-key" {
		t.Fatalf("trusted maintainer run missing SIGNING_KEY secret: %+v", maintStart.GetSecrets())
	}
	putSecretCache := httptest.NewRequest(http.MethodPut, "/v1/runs/cache?key=secret-cache", strings.NewReader("confidential-payload"))
	putSecretCache.Header.Set("Authorization", "Bearer "+maintStart.GetRunToken())
	rec := httptest.NewRecorder()
	h.WorkflowRun.ServeRunsHTTP(rec, putSecretCache)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("PUT secret-cache status=%d body=%s", rec.Code, rec.Body.String())
	}

	warmTrig, err := h.Workflow.TriggerWorkflow(maintCtx, &corev1.TriggerWorkflowRequest{Account: "ossproj", WorkflowId: "repo/warm-cache"})
	if err != nil {
		t.Fatalf("TriggerWorkflow warm-cache: %v", err)
	}
	warmStart, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId: warmTrig.GetRun().GetId(), DispatcherKey: secret,
	})
	if err != nil {
		t.Fatalf("StartRun warm-cache: %v", err)
	}
	for k, payload := range map[string]string{
		"trusted-private": "private-payload",
		"public-shared":   "shared-deps-payload",
	} {
		req := httptest.NewRequest(http.MethodPut, "/v1/runs/cache?key="+k, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+warmStart.GetRunToken())
		w := httptest.NewRecorder()
		h.WorkflowRun.ServeRunsHTTP(w, req)
		if w.Code != http.StatusOK && w.Code != http.StatusCreated {
			t.Fatalf("PUT %s status=%d body=%s", k, w.Code, w.Body.String())
		}
	}

	// 2. External contributor opens changeset on public slice -> CI is gated (0 runs dispatched before ApprovePatchsetCI)!
	csExt, psExt := createChangesetOnSlice(t, extCtx, h, sliceRef, head, "external fork PR", map[string]string{
		"/ossproj/repo/main.go": "package repo\nconst Ext = 1\n",
	})
	evaluateChangesetSubject(t, extCtx, mem, engine, "ossproj", csExt, sl, psExt, "user_ext")
	extRunsBefore, _ := h.Workflow.ListRuns(maintCtx, &corev1.ListRunsRequest{Account: "ossproj", ChangesetId: csExt.GetId(), PatchsetId: psExt.GetId()})
	if len(extRunsBefore.GetRuns()) != 0 {
		t.Fatalf("external contributor CI MUST be gated before ApprovePatchsetCI, got %d runs", len(extRunsBefore.GetRuns()))
	}

	// 3. Maintainer approves secretless CI -> run queues & starts WITHOUT secrets, AND enforces cache isolation (Row 25)!
	appResp, err := h.Check.ApprovePatchsetCI(maintCtx, &corev1.ApprovePatchsetCIRequest{
		ChangesetId: csExt.GetId(),
		PatchsetId:  psExt.GetId(),
	})
	if err != nil || len(appResp.GetQueuedRunIds()) != 1 {
		t.Fatalf("ApprovePatchsetCI = (%+v, %v), want 1 queued run", appResp, err)
	}
	extRun1ID := appResp.GetQueuedRunIds()[0]
	extStart1, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId: extRun1ID, DispatcherKey: secret,
	})
	if err != nil {
		t.Fatalf("StartRun external secretless: %v", err)
	}
	if len(extStart1.GetSecrets()) != 0 {
		t.Fatalf("secretless external run MUST NOT receive secrets, got %+v", extStart1.GetSecrets())
	}

	// Confidential cache read -> 404 (denied).
	getConf := httptest.NewRequest(http.MethodGet, "/v1/runs/cache?key=secret-cache", nil)
	getConf.Header.Set("Authorization", "Bearer "+extStart1.GetRunToken())
	wConf := httptest.NewRecorder()
	h.WorkflowRun.ServeRunsHTTP(wConf, getConf)
	if wConf.Code != http.StatusNotFound {
		t.Fatalf("untrusted read of confidential cache status=%d, want 404", wConf.Code)
	}
	// Non-shared trusted cache read -> 404 (denied).
	getPriv := httptest.NewRequest(http.MethodGet, "/v1/runs/cache?key=trusted-private", nil)
	getPriv.Header.Set("Authorization", "Bearer "+extStart1.GetRunToken())
	wPriv := httptest.NewRecorder()
	h.WorkflowRun.ServeRunsHTTP(wPriv, getPriv)
	if wPriv.Code != http.StatusNotFound {
		t.Fatalf("untrusted read of non-shared cache status=%d, want 404", wPriv.Code)
	}
	// Public shared cache (confidential=FALSE AND share_with_untrusted_read=TRUE) -> 200 OK!
	getShared := httptest.NewRequest(http.MethodGet, "/v1/runs/cache?key=public-shared", nil)
	getShared.Header.Set("Authorization", "Bearer "+extStart1.GetRunToken())
	wShared := httptest.NewRecorder()
	h.WorkflowRun.ServeRunsHTTP(wShared, getShared)
	if wShared.Code != http.StatusOK || wShared.Body.String() != "shared-deps-payload" {
		t.Fatalf("untrusted read of shared cache status=%d body=%q", wShared.Code, wShared.Body.String())
	}
	// Untrusted fork attempt to write trusted cache -> 403 Forbidden!
	putPoison := httptest.NewRequest(http.MethodPut, "/v1/runs/cache?key=public-shared", strings.NewReader("poisoned"))
	putPoison.Header.Set("Authorization", "Bearer "+extStart1.GetRunToken())
	wPoison := httptest.NewRecorder()
	h.WorkflowRun.ServeRunsHTTP(wPoison, putPoison)
	if wPoison.Code != http.StatusForbidden {
		t.Fatalf("untrusted cache write status=%d, want 403 Forbidden", wPoison.Code)
	}

	// 4. Maintainer explicitly allows secrets for this patchset -> retriggered run now receives SIGNING_KEY!
	secResp, err := h.Check.AllowPatchsetSecrets(maintCtx, &corev1.AllowPatchsetSecretsRequest{
		ChangesetId: csExt.GetId(),
		PatchsetId:  psExt.GetId(),
	})
	if err != nil || len(secResp.GetRetriggeredRunIds()) != 1 {
		t.Fatalf("AllowPatchsetSecrets = (%+v, %v), want 1 retriggered run", secResp, err)
	}
	extStart2, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId: secResp.GetRetriggeredRunIds()[0], DispatcherKey: secret,
	})
	if err != nil {
		t.Fatalf("StartRun after AllowPatchsetSecrets: %v", err)
	}
	if extStart2.GetSecrets()["SIGNING_KEY"] != "top-secret-signing-key" {
		t.Fatalf("expected SIGNING_KEY after AllowPatchsetSecrets, got %+v", extStart2.GetSecrets())
	}
}

// Archetype 4 + Row 9 (service layer): Private deployment repo (manual trigger, slice grant, authority_digest invalidation, mid-run revocation, confidential artifact ACL).
func TestWorkflowV2Acceptance_Archetype4_PrivateDeploymentRepoAndGrants(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	const secret = "arch4-secret"
	mem, h, engine := setupAcceptanceEnv(t, dispatchSrv.URL, secret)
	mem.AddAccount("user_admin", "privops")
	mem.AddAccount("user_reader", "readeracct")
	mem.AddAccountRole("user_reader", "privops", "reader")
	appSliceRef := &corev1.SliceRef{Account: "privops", Slice: "prod"}
	deploySliceRef := &corev1.SliceRef{Account: "privops", Slice: "deploy"}
	mem.PutSlice(appSliceRef, []string{"/privops/app"}, "private")
	mem.PutSlice(deploySliceRef, []string{"/privops/deploy"}, "private")
	adminCtx := authctx.WithSubjectID(context.Background(), "user_admin")
	readerCtx := authctx.WithSubjectID(context.Background(), "user_reader")

	if _, err := h.Secret.CreateSecret(adminCtx, &corev1.CreateSecretRequest{
		Account: "privops",
		Name:    "PROD_TOKEN",
		Value:   "prod-secret-value",
		Scope:   &corev1.SecretScope{Paths: []string{"/privops/deploy"}},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	head := commitFilesOnSlice(t, adminCtx, h, deploySliceRef, map[string]string{
		"/privops/deploy/.gitslice/workflows/release.yaml": `version: 2
on: [manual]
slice: privops/prod
runs_on: hosted
secrets: [PROD_TOKEN]
bash:
  runtime: go
  run: echo deploy-prod
`,
	})
	projectAccountCatalog(t, adminCtx, mem, engine, "privops", head)

	// 1. Trigger BEFORE cross-folder slice grant fails closed with grant_required.
	blocked, err := h.Workflow.TriggerWorkflow(adminCtx, &corev1.TriggerWorkflowRequest{
		Account: "privops", WorkflowId: "deploy/release",
	})
	if err != nil {
		t.Fatalf("TriggerWorkflow before grant: %v", err)
	}
	if blocked.GetRun().GetPhase() != "completed" || blocked.GetRun().GetReason() != "grant_required" {
		t.Fatalf("expected fail-closed grant_required, got %+v", blocked.GetRun())
	}

	// 2. Admin approves cross-folder slice grant -> trigger succeeds & confidential artifact respects ACL!
	grant, err := h.Workflow.ApproveSliceBinding(adminCtx, &corev1.ApproveSliceBindingRequest{
		Account: "privops", WorkflowId: "deploy/release", TargetSlice: "privops/prod",
	})
	if err != nil || grant.GetAuthorityDigest() == "" {
		t.Fatalf("ApproveSliceBinding = (%+v, %v)", grant, err)
	}

	okTrig, err := h.Workflow.TriggerWorkflow(adminCtx, &corev1.TriggerWorkflowRequest{
		Account: "privops", WorkflowId: "deploy/release",
	})
	if err != nil || okTrig.GetRun().GetPhase() != "queued" {
		t.Fatalf("TriggerWorkflow after grant = (%+v, %v)", okTrig, err)
	}
	run1ID := okTrig.GetRun().GetId()
	st1, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{RunId: run1ID, DispatcherKey: secret})
	if err != nil {
		t.Fatalf("StartRun #1: %v", err)
	}
	// Stage confidential artifact (workflow declares secrets: [PROD_TOKEN] -> confidential=true).
	putArt := httptest.NewRequest(http.MethodPut, "/v1/runs/artifacts/manifest.json", strings.NewReader(`{"release":"v1"}`))
	putArt.Header.Set("Authorization", "Bearer "+st1.GetRunToken())
	wPut := httptest.NewRecorder()
	h.WorkflowRun.ServeRunsHTTP(wPut, putArt)
	if wPut.Code != http.StatusOK && wPut.Code != http.StatusCreated {
		t.Fatalf("PUT artifact status=%d body=%s", wPut.Code, wPut.Body.String())
	}
	if _, err := h.WorkflowRun.FinishRun(context.Background(), &corev1.FinishWorkflowRunRequest{
		RunToken: st1.GetRunToken(), Conclusion: "success",
	}); err != nil {
		t.Fatalf("FinishRun #1: %v", err)
	}
	// Admin downloads confidential artifact -> 200 OK; reader without secret access -> 403 Forbidden!
	dlAdmin := httptest.NewRequest(http.MethodGet, "/v1/artifacts/"+run1ID+"/manifest.json", nil).WithContext(adminCtx)
	wAdmin := httptest.NewRecorder()
	h.Workflow.ServeUserArtifactHTTP(wAdmin, dlAdmin)
	if wAdmin.Code != http.StatusOK || wAdmin.Body.String() != `{"release":"v1"}` {
		t.Fatalf("admin confidential artifact download status=%d body=%q", wAdmin.Code, wAdmin.Body.String())
	}
	dlReader := httptest.NewRequest(http.MethodGet, "/v1/artifacts/"+run1ID+"/manifest.json", nil).WithContext(readerCtx)
	wReader := httptest.NewRecorder()
	h.Workflow.ServeUserArtifactHTTP(wReader, dlReader)
	if wReader.Code != http.StatusForbidden {
		t.Fatalf("reader confidential artifact download status=%d, want 403 Forbidden", wReader.Code)
	}

	// 3. Start second run, then revoke slice binding mid-run -> active run immediately canceled & token rejected!
	trig2, err := h.Workflow.TriggerWorkflow(adminCtx, &corev1.TriggerWorkflowRequest{Account: "privops", WorkflowId: "deploy/release"})
	if err != nil {
		t.Fatalf("TriggerWorkflow #2: %v", err)
	}
	run2ID := trig2.GetRun().GetId()
	st2, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{RunId: run2ID, DispatcherKey: secret})
	if err != nil {
		t.Fatalf("StartRun #2: %v", err)
	}
	revResp, err := h.Workflow.RevokeSliceBinding(adminCtx, &corev1.RevokeSliceBindingRequest{
		Account:            "privops",
		WorkflowId:         "deploy/release",
		TargetSlice:        "privops/prod",
		TargetSliceVersion: grant.GetTargetSliceVersion(),
		CheckoutScopeHash:  grant.GetCheckoutScopeHash(),
		AuthorityDigest:    grant.GetAuthorityDigest(),
	})
	if err != nil || revResp.GetCanceledRuns() != 1 {
		t.Fatalf("RevokeSliceBinding = (%+v, %v), want CanceledRuns=1", revResp, err)
	}
	if _, err := h.WorkflowRun.AppendRunLog(context.Background(), &corev1.AppendWorkflowRunLogRequest{
		RunToken: st2.GetRunToken(),
		Lines:    []*corev1.WorkflowRunLogLine{{Stream: "stdout", Text: "after revoke"}},
	}); err == nil {
		t.Fatal("AppendRunLog after grant revocation MUST fail")
	}

	// 4. Re-grant, then mutate workflow secrets -> authority_digest changes and invalidates prior grant!
	_, err = h.Workflow.ApproveSliceBinding(adminCtx, &corev1.ApproveSliceBindingRequest{
		Account: "privops", WorkflowId: "deploy/release", TargetSlice: "privops/prod",
	})
	if err != nil {
		t.Fatalf("re-ApproveSliceBinding: %v", err)
	}
	head2 := commitFilesOnSlice(t, adminCtx, h, deploySliceRef, map[string]string{
		"/privops/deploy/.gitslice/workflows/release.yaml": `version: 2
on: [manual]
slice: privops/prod
runs_on: hosted
secrets: [PROD_TOKEN, EXTRA_SECRET]
bash:
  runtime: go
  run: echo deploy-prod-v2
`,
	})
	projectAccountCatalog(t, adminCtx, mem, engine, "privops", head2)
	trig3, err := h.Workflow.TriggerWorkflow(adminCtx, &corev1.TriggerWorkflowRequest{Account: "privops", WorkflowId: "deploy/release"})
	if err != nil {
		t.Fatalf("TriggerWorkflow after secret change: %v", err)
	}
	if trig3.GetRun().GetReason() != "grant_required" {
		t.Fatalf("changed authority_digest must invalidate old grant, got phase=%q reason=%q", trig3.GetRun().GetPhase(), trig3.GetRun().GetReason())
	}
}

// Archetype 5 + Row 4 (service layer): External-CI-only repo (external attestations, single-producer ownership, admin override audit trail).
func TestWorkflowV2Acceptance_Archetype5_ExternalCIOnlyRepoAndOwnership(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	const secret = "arch5-secret"
	mem, h, engine := setupAcceptanceEnv(t, dispatchSrv.URL, secret)
	mem.AddAccount("user_admin", "extorg")
	mem.AddAccount("user_bot", "botacct")
	mem.AddAccountRole("user_bot", "extorg", "writer")
	sliceRef := &corev1.SliceRef{Account: "extorg", Slice: "svc"}
	sl := mem.PutSlice(sliceRef, []string{"/extorg/svc"}, "private")
	adminCtx := authctx.WithSubjectID(context.Background(), "user_admin")
	botCtx := authctx.WithSubjectID(context.Background(), "user_bot")

	head := commitFilesOnSlice(t, adminCtx, h, sliceRef, map[string]string{
		"/extorg/svc/.gitslice/config.yaml": `version: 2
checks:
  owned-unit:
    required: true
    runs_on: hosted
    run: echo unit
`,
		"/extorg/svc/.gitslice/workflows/unrelated.yaml": `version: 2
on: [manual]
runs_on: hosted
bash:
  runtime: go
  run: echo other
`,
	})
	projectAccountCatalog(t, adminCtx, mem, engine, "extorg", head)

	cs, ps := createChangesetOnSlice(t, adminCtx, h, sliceRef, head, "external ci change", map[string]string{
		"/extorg/svc/app.go": "package svc\n",
	})
	evaluateChangesetSubject(t, adminCtx, mem, engine, "extorg", cs, sl, ps, "user_admin")

	// 1. External CI bot reports ad-hoc external check cleanly with log attachment.
	extV, err := h.Check.ReportCheck(botCtx, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.GetId(), PatchsetId: ps.GetId(),
		CheckKey: "external/buildkite", Status: "passed", Summary: "buildkite green", Log: "bk log line 1\n",
	})
	if err != nil || extV.GetStatus() != "passed" || extV.GetActiveEvidence().GetEvidenceKind() != "external_attestation" {
		t.Fatalf("ReportCheck external = (%+v, %v)", extV, err)
	}
	logResp, err := h.Check.GetCheckEvidenceLog(botCtx, &corev1.GetCheckEvidenceLogRequest{EvidenceId: extV.GetActiveEvidence().GetId()})
	if err != nil || !strings.Contains(logResp.GetContent(), "bk log line 1") {
		t.Fatalf("GetCheckEvidenceLog = (%+v, %v)", logResp, err)
	}

	// 2. Single-producer ownership: external CI bot CANNOT spoof workflow-owned svc/owned-unit.
	if _, err := h.Check.ReportCheck(botCtx, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.GetId(), PatchsetId: ps.GetId(),
		CheckKey: "svc/owned-unit", Status: "passed",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("external spoof of workflow-owned check = %v, want PermissionDenied", err)
	}

	// 3. Unrelated workflow run CANNOT report svc/owned-unit via WorkflowRunService.ReportCheck (Row 4).
	unrelTrig, err := h.Workflow.TriggerWorkflow(adminCtx, &corev1.TriggerWorkflowRequest{
		Account: "extorg", WorkflowId: "svc/unrelated", ChangesetId: cs.GetId(),
	})
	if err != nil {
		t.Fatalf("TriggerWorkflow unrelated: %v", err)
	}
	unrelStart, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId: unrelTrig.GetRun().GetId(), DispatcherKey: secret,
	})
	if err != nil {
		t.Fatalf("StartRun unrelated: %v", err)
	}
	if _, err := h.WorkflowRun.ReportCheck(context.Background(), &corev1.ReportWorkflowCheckRequest{
		RunToken: unrelStart.GetRunToken(), CheckKey: "svc/owned-unit", Status: "passed",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unrelated workflow ReportCheck = %v, want PermissionDenied", err)
	}

	// 4. Fail owned-unit via real run, confirm non-admin override rejected, then admin override preserves audit trail!
	ownedRuns, _ := h.Workflow.ListRuns(adminCtx, &corev1.ListRunsRequest{Account: "extorg", WorkflowId: "svc/owned-unit", ChangesetId: cs.GetId()})
	if len(ownedRuns.GetRuns()) != 1 {
		t.Fatalf("expected 1 owned-unit run, got %d", len(ownedRuns.GetRuns()))
	}
	runHostedRunToCompletion(t, h, secret, ownedRuns.GetRuns()[0].GetId(), "failure")

	if _, err := h.Check.ReportCheck(botCtx, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.GetId(), PatchsetId: ps.GetId(),
		CheckKey: "svc/owned-unit", Status: "passed", AdminOverride: true, OverrideReason: "unauthorized",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-admin override = %v, want PermissionDenied", err)
	}

	ovr, err := h.Check.ReportCheck(adminCtx, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.GetId(), PatchsetId: ps.GetId(),
		CheckKey: "svc/owned-unit", Status: "passed", AdminOverride: true, OverrideReason: "emergency fix verified",
	})
	if err != nil || ovr.GetStatus() != "overridden" || ovr.GetOverrideEvidence().GetEvidenceKind() != "administrative_override" || ovr.GetActiveEvidence().GetReportedStatus() != "failed" {
		t.Fatalf("admin override must preserve underlying failed evidence: %+v err=%v", ovr, err)
	}
	if _, err := h.Changeset.SubmitChangeset(adminCtx, &corev1.SubmitChangesetRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatalf("submit after admin override failed: %v", err)
	}
}

// Archetype 6 + Row 8: Self-hosted installation without Cloudflare (Doorbell unconfigured -> local fallback coordinator + self-hosted runner + hosted fails closed).
func TestWorkflowV2Acceptance_Archetype6_SelfHostedWithoutCloudflareAndRow08(t *testing.T) {
	// Zero Cloudflare Doorbell AND zero Cloudflare hosted dispatcher!
	mem, h, engine := setupAcceptanceEnv(t, "", "")
	if engine.Doorbell() != nil || engine.HasHostedDispatcher() {
		t.Fatal("expected pure self-hosted configuration without Cloudflare")
	}
	mem.AddAccount("user_sh", "selfhost")
	sliceRef := &corev1.SliceRef{Account: "selfhost", Slice: "core"}
	sl := mem.PutSlice(sliceRef, []string{"/selfhost/core"}, "private")
	ctx := authctx.WithSubjectID(context.Background(), "user_sh")

	// Register & connect a self-hosted runner (StandbyPoll works without DoorbellUrl).
	standby, err := h.Runner.StandbyPoll(ctx, &corev1.StandbyPollRequest{
		Name: "onprem-box-1", Runtime: workflowRunnerRuntime,
		Metadata: &corev1.RunnerMetadata{Os: "linux", Arch: "amd64", Labels: []string{"onprem"}},
	})
	if err != nil || standby.GetRunnerId() == "" || standby.GetDoorbellUrl() != "" {
		t.Fatalf("StandbyPoll without Cloudflare = (%+v, %v), want empty DoorbellUrl", standby, err)
	}
	if _, _, err := mem.Runners.SetAccountRunnerPool(ctx, "selfhost", []string{standby.GetRunnerId()}); err != nil {
		t.Fatalf("SetAccountRunnerPool: %v", err)
	}
	conn := h.Runner.hub.RegisterDaemon(standby.GetRunnerId(), storage.InstanceKey(standby.GetRunnerId(), "inst1"), 2)
	defer h.Runner.hub.UnregisterDaemon(conn)

	head := commitFilesOnSlice(t, ctx, h, sliceRef, map[string]string{
		"/selfhost/core/.gitslice/config.yaml": `version: 2
checks:
  local-pool:
    required: true
    runs_on: pool
    container:
      image: alpine
    run: echo onprem-ok
  hosted-only:
    required: false
    runs_on: hosted
    run: echo should-never-fallback
`,
	})
	projectAccountCatalog(t, ctx, mem, engine, "selfhost", head)

	cs, ps := createChangesetOnSlice(t, ctx, h, sliceRef, head, "self-hosted test", map[string]string{
		"/selfhost/core/app.go": "package core\n",
	})
	evaluateChangesetSubject(t, ctx, mem, engine, "selfhost", cs, sl, ps, "user_sh")

	// 1. Hosted check MUST fail closed with hosted_unavailable and ZERO fallback to self-hosted runner (Row 8)!
	hostedRuns, _ := h.Workflow.ListRuns(ctx, &corev1.ListRunsRequest{Account: "selfhost", WorkflowId: "core/hosted-only", ChangesetId: cs.GetId()})
	if len(hostedRuns.GetRuns()) != 1 {
		t.Fatalf("expected 1 hosted-only run, got %d", len(hostedRuns.GetRuns()))
	}
	hr := hostedRuns.GetRuns()[0]
	if hr.GetPhase() != "completed" || hr.GetConclusion() != "infra_error" || hr.GetReason() != "hosted_unavailable" || hr.GetAssignedRunnerId() != "" {
		t.Fatalf("hosted check must fail closed without fallback: %+v", hr)
	}

	// 2. Pool check gets claimed & dispatched to self-hosted runner via local fallback coordinator!
	var assigned *corev1.WorkflowRunAssignment
	select {
	case msg := <-conn.Send:
		if ar := msg.GetAssignRuns(); ar != nil && len(ar.GetRuns()) > 0 {
			assigned = ar.GetRuns()[0]
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for self-hosted runner assignment")
	}
	if assigned == nil || assigned.GetWorkflowId() != "core/local-pool" {
		t.Fatalf("unexpected assignment: %+v", assigned)
	}
	// Verify local fallback AlarmCoordinator armed the dispatch deadline without Cloudflare Doorbell!
	if !engine.alarms.IsArmed() {
		t.Fatal("expected local fallback AlarmCoordinator to be armed after runner claim")
	}
	h.Runner.handleWorkflowRunUpdate(ctx, standby.GetRunnerId(), conn, &corev1.WorkflowRunUpdate{
		RunId: assigned.GetRunId(), ExecutionEpoch: assigned.GetExecutionEpoch(),
		ClientSeq: 1, LogChunk: "onprem pass\n", Conclusion: "success", ExitCode: 0, Final: true,
	})
	if _, err := h.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatalf("submit after self-hosted runner check passed: %v", err)
	}
}

// Row 7: Local gs ci proof with matching Dockerfile hash but wrong tree / untrusted scope -> rejected; user_attestation never gains server-execution authority or creates a WorkflowRun.
func TestWorkflowV2Acceptance_Row07_LocalCIProofValidationAndNoWorkflowRun(t *testing.T) {
	mem, h, engine := setupAcceptanceEnv(t, "", "")
	mem.AddAccount("user_admin", "acme")
	mem.AddAccount("user_reviewer", "revacct")
	mem.AddAccount("user_untrusted", "extacct")
	mem.AddAccountRole("user_reviewer", "acme", "writer")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "lib"}
	sl := mem.PutSlice(sliceRef, []string{"/acme/lib"}, "public")
	adminCtx := authctx.WithSubjectID(context.Background(), "user_admin")
	reviewerCtx := authctx.WithSubjectID(context.Background(), "user_reviewer")
	untrustedCtx := authctx.WithSubjectID(context.Background(), "user_untrusted")

	const dockerfileContent = "FROM alpine:3.20\n"
	dfSum := sha256.Sum256([]byte(dockerfileContent))
	dfHash := "sha256:" + hex.EncodeToString(dfSum[:])

	cfgYAML := `version: 2
checks:
  unit:
    required: true
    runs_on: pool
    local_ci: review
    container:
      build:
        dockerfile: .gitslice/Dockerfile
    run: echo ok
`
	head := commitFilesOnSlice(t, adminCtx, h, sliceRef, map[string]string{
		"/acme/lib/.gitslice/config.yaml": cfgYAML,
		"/acme/lib/.gitslice/Dockerfile":  dockerfileContent,
		"/acme/lib/app.go":                "package lib\n",
	})
	projectAccountCatalog(t, adminCtx, mem, engine, "acme", head)

	// Compute exact HEAD container_spec_digest matching local_container_ci.go.
	headTree, _ := mem.Repository.RootTreeForCommit(adminCtx, head)
	cf, err := workflowspec.LoadFolder(adminCtx, TreeFiles{Repository: mem.Repository, Objects: mem.Objects}, headTree, "acme", "/acme/lib", workflowspec.ErrNotFound)
	if err != nil || cf == nil {
		t.Fatalf("LoadFolder: %v", err)
	}
	rawContainer, _ := json.Marshal(cf.Workflows["unit"].Bash.Container)
	cSum := sha256.Sum256(rawContainer)
	containerDigest := "sha256:" + hex.EncodeToString(cSum[:])

	// Case A: Matching Dockerfile hash, WRONG result_tree_id -> rejected!
	csWrongTree, psWrongTree := createPatchsetWithAttestationsForSlice(t, adminCtx, mem, h, sliceRef, head, "/acme/lib/app.go", "package lib\nconst A = 1\n", "wrong tree proof", []*corev1.LocalCheckAttestation{{
		CheckKey: "lib/unit", Status: "passed", Runtime: "container",
		DockerfileHash: dfHash, ContainerSpecDigest: containerDigest, ResultTreeId: "sha256:000000000000000000000000000000000000000000000000000000000000dead",
	}})
	if subj, serr := mem.Workflows.GetValidationSubjectByPatchset(adminCtx, csWrongTree.GetId(), psWrongTree.GetId()); serr == nil {
		if evs, _ := mem.Workflows.ListCheckEvidence(adminCtx, subj.ID, "lib/unit"); len(evs) != 0 {
			t.Fatalf("wrong-tree local CI proof MUST be rejected, got %+v", evs)
		}
	}

	// Case B: Matching Dockerfile hash + matching tree, UNTRUSTED external contributor -> rejected!
	csUntrusted, psUntrusted := createPatchsetWithAttestationsForSlice(t, untrustedCtx, mem, h, sliceRef, head, "/acme/lib/app.go", "package lib\nconst B = 1\n", "untrusted local proof", []*corev1.LocalCheckAttestation{{
		CheckKey: "lib/unit", Status: "passed", Runtime: "container",
		DockerfileHash: dfHash, ContainerSpecDigest: containerDigest,
	}})
	if subj, serr := mem.Workflows.GetValidationSubjectByPatchset(adminCtx, csUntrusted.GetId(), psUntrusted.GetId()); serr == nil {
		if evs, _ := mem.Workflows.ListCheckEvidence(adminCtx, subj.ID, "lib/unit"); len(evs) != 0 {
			t.Fatalf("untrusted author local CI proof MUST be rejected, got %+v", evs)
		}
	}

	// Case C: Matching Dockerfile hash + matching tree, sensitive CI path touched -> rejected!
	csSens, psSens := createPatchsetWithAttestationsForSlice(t, adminCtx, mem, h, sliceRef, head, "/acme/lib/.gitslice/Dockerfile", "FROM alpine:3.21\n", "touch dockerfile", []*corev1.LocalCheckAttestation{{
		CheckKey: "lib/unit", Status: "passed", Runtime: "container",
		DockerfileHash: dfHash, ContainerSpecDigest: containerDigest,
	}})
	if subj, serr := mem.Workflows.GetValidationSubjectByPatchset(adminCtx, csSens.GetId(), psSens.GetId()); serr == nil {
		if evs, _ := mem.Workflows.ListCheckEvidence(adminCtx, subj.ID, "lib/unit"); len(evs) != 0 {
			t.Fatalf("sensitive CI path local CI proof MUST be rejected, got %+v", evs)
		}
	}

	// Case D: Valid proof by trusted author -> records user_attestation WITHOUT creating a WorkflowRun;
	// requires independent reviewer approval under local_ci: review (never gains server-execution authority!).
	csOK, psOK := createPatchsetWithAttestationsForSlice(t, adminCtx, mem, h, sliceRef, head, "/acme/lib/app.go", "package lib\nconst OK = 1\n", "valid local proof", []*corev1.LocalCheckAttestation{{
		CheckKey: "lib/unit", Status: "passed", Runtime: "container",
		DockerfileHash: dfHash, ContainerSpecDigest: containerDigest, Summary: "passed locally",
	}})
	csOKFull, _ := h.Changeset.GetChangeset(adminCtx, &corev1.GetChangesetRequest{ChangesetId: csOK.GetId()})
	evaluateChangesetSubject(t, adminCtx, mem, engine, "acme", csOKFull, sl, psOK, "user_admin")

	// Zero WorkflowRuns created!
	runs, err := h.Workflow.ListRuns(adminCtx, &corev1.ListRunsRequest{Account: "acme", ChangesetId: csOK.GetId(), PatchsetId: psOK.GetId()})
	if err != nil || len(runs.GetRuns()) != 0 {
		t.Fatalf("user_attestation must NEVER create a WorkflowRun, got (%+v, %v)", runs, err)
	}
	checks, err := h.Check.ListChecks(adminCtx, &corev1.ListChecksRequest{ChangesetId: csOK.GetId(), PatchsetId: psOK.GetId()})
	if err != nil || len(checks.GetChecks()) != 1 || checks.GetChecks()[0].GetActiveEvidence().GetEvidenceKind() != "user_attestation" {
		t.Fatalf("expected user_attestation evidence, got (%+v, %v)", checks, err)
	}
	// Author cannot self-submit under local_ci: review and cannot self-approve attestation.
	if _, err := h.Changeset.SubmitChangeset(adminCtx, &corev1.SubmitChangesetRequest{ChangesetId: csOK.GetId()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("local_ci: review must require independent reviewer before submit, got %v", err)
	}
	evID := checks.GetChecks()[0].GetActiveEvidence().GetId()
	if _, err := h.Check.ApproveLocalAttestation(adminCtx, &corev1.ApproveLocalAttestationRequest{
		ChangesetId: csOK.GetId(), PatchsetId: psOK.GetId(), EvidenceId: evID,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("author self-approval must fail PermissionDenied, got %v", err)
	}
	// Independent reviewer approves -> submit succeeds!
	if _, err := h.Check.ApproveLocalAttestation(reviewerCtx, &corev1.ApproveLocalAttestationRequest{
		ChangesetId: csOK.GetId(), PatchsetId: psOK.GetId(), EvidenceId: evID,
	}); err != nil {
		t.Fatalf("independent reviewer ApproveLocalAttestation: %v", err)
	}
	if _, err := h.Changeset.SubmitChangeset(adminCtx, &corev1.SubmitChangesetRequest{ChangesetId: csOK.GetId()}); err != nil {
		t.Fatalf("submit after independent reviewer approval failed: %v", err)
	}
}

// Row 10 (service layer): Preview run rejected by capability token on check/cache/SCIP writes; failing run discards staged SCIP.
func TestWorkflowV2Acceptance_Row10_PreviewTokenCeilingsAndStagedSCIP(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	const secret = "row10-secret"
	mem, h, engine := setupAcceptanceEnv(t, dispatchSrv.URL, secret)
	mem.AddAccount("user_alice", "acme")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "code"}
	sl := mem.PutSlice(sliceRef, []string{"/acme/code"}, "private")
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	head := commitFilesOnSlice(t, ctx, h, sliceRef, map[string]string{
		"/acme/code/.gitslice/workflows/index.yaml": `version: 2
on: [manual, changeset]
runs_on: hosted
capabilities: [codeintel_publish]
checks:
  scip-index:
    required: false
bash:
  runtime: go
  caches:
    - key: go-cache
      paths: [.cache]
  run: echo index
`,
		"/acme/code/main.go": "package code\n",
	})
	projectAccountCatalog(t, ctx, mem, engine, "acme", head)

	cs, _ := createChangesetOnSlice(t, ctx, h, sliceRef, head, "preview changeset", map[string]string{
		"/acme/code/main.go": "package code\nconst X = 1\n",
	})

	// 1. Preview run (DefinitionFromChangeset: true) -> capability token rejects check, cache, AND SCIP writes!
	prevTrig, err := h.Workflow.TriggerWorkflow(ctx, &corev1.TriggerWorkflowRequest{
		Account: "acme", WorkflowId: "code/index", ChangesetId: cs.GetId(), DefinitionFromChangeset: true,
	})
	if err != nil {
		t.Fatalf("TriggerWorkflow preview: %v", err)
	}
	prevStart, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId: prevTrig.GetRun().GetId(), DispatcherKey: secret,
	})
	if err != nil {
		t.Fatalf("StartRun preview: %v", err)
	}
	if _, err := h.WorkflowRun.ReportCheck(context.Background(), &corev1.ReportWorkflowCheckRequest{
		RunToken: prevStart.GetRunToken(), CheckKey: "code/scip-index", Status: "passed",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("preview ReportCheck = %v, want PermissionDenied", err)
	}
	putCache := httptest.NewRequest(http.MethodPut, "/v1/runs/cache?key=go-cache", strings.NewReader("preview-cache"))
	putCache.Header.Set("Authorization", "Bearer "+prevStart.GetRunToken())
	wCache := httptest.NewRecorder()
	h.WorkflowRun.ServeRunsHTTP(wCache, putCache)
	if wCache.Code != http.StatusForbidden {
		t.Fatalf("preview PUT /v1/runs/cache status=%d, want 403 Forbidden", wCache.Code)
	}
	putSCIP := httptest.NewRequest(http.MethodPost, "/v1/runs/codeintel?indexer=scip-go&path_prefix=/acme/code", strings.NewReader("scip-bytes"))
	putSCIP.Header.Set("Authorization", "Bearer "+prevStart.GetRunToken())
	wSCIP := httptest.NewRecorder()
	h.WorkflowRun.ServeRunsHTTP(wSCIP, putSCIP)
	if wSCIP.Code != http.StatusForbidden {
		t.Fatalf("preview POST /v1/runs/codeintel status=%d, want 403 Forbidden", wSCIP.Code)
	}

	// 2. Real (non-preview) failing run stages SCIP, then discards it on FinishRun(failure).
	realTrig, err := h.Workflow.TriggerWorkflow(ctx, &corev1.TriggerWorkflowRequest{
		Account: "acme", WorkflowId: "code/index",
	})
	if err != nil {
		t.Fatalf("TriggerWorkflow real: %v", err)
	}
	realStart, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId: realTrig.GetRun().GetId(), DispatcherKey: secret,
	})
	if err != nil {
		t.Fatalf("StartRun real: %v", err)
	}
	stageReq := httptest.NewRequest(http.MethodPost, "/v1/runs/codeintel?indexer=scip-go&path_prefix=/acme/code", strings.NewReader("staged-scip-fail"))
	stageReq.Header.Set("Authorization", "Bearer "+realStart.GetRunToken())
	wStage := httptest.NewRecorder()
	h.WorkflowRun.ServeRunsHTTP(wStage, stageReq)
	if wStage.Code != http.StatusOK {
		t.Fatalf("POST /v1/runs/codeintel status=%d body=%s", wStage.Code, wStage.Body.String())
	}
	if _, err := h.WorkflowRun.FinishRun(context.Background(), &corev1.FinishWorkflowRunRequest{
		RunToken: realStart.GetRunToken(), Conclusion: "failure", ExitCode: 1,
	}); err != nil {
		t.Fatalf("FinishRun failure: %v", err)
	}
	if latest, err := h.CodeIntel.LatestSCIPIndex(ctx, sl, "scip-go", "/acme/code", nil); err != nil || latest != nil {
		t.Fatalf("failed run's staged SCIP upload MUST NOT be promoted to CodeIntel: latest=%+v err=%v", latest, err)
	}

	// 3. Succeeding run stages valid SCIP index -> promoted ONLY after fenced FinishRun(success)!
	okTrig, err := h.Workflow.TriggerWorkflow(ctx, &corev1.TriggerWorkflowRequest{
		Account: "acme", WorkflowId: "code/index",
	})
	if err != nil {
		t.Fatalf("TriggerWorkflow ok: %v", err)
	}
	okStart, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId: okTrig.GetRun().GetId(), DispatcherKey: secret,
	})
	if err != nil {
		t.Fatalf("StartRun ok: %v", err)
	}
	validSCIP := codeintel.EncodeSCIPIndex(&codeintel.SCIPIndex{
		Metadata: codeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []codeintel.SCIPDocument{{
			RelativePath: "main.go",
			Language:     "go",
		}},
	})
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write(validSCIP)
	_ = gzw.Close()
	stageOK := httptest.NewRequest(http.MethodPost, "/v1/runs/codeintel?indexer=scip-go&path_prefix=/acme/code", bytes.NewReader(gzBuf.Bytes()))
	stageOK.Header.Set("Authorization", "Bearer "+okStart.GetRunToken())
	wStageOK := httptest.NewRecorder()
	h.WorkflowRun.ServeRunsHTTP(wStageOK, stageOK)
	if wStageOK.Code != http.StatusOK {
		t.Fatalf("POST /v1/runs/codeintel ok status=%d body=%s", wStageOK.Code, wStageOK.Body.String())
	}
	// Still invisible BEFORE FinishRun(success)!
	if latest, err := h.CodeIntel.LatestSCIPIndex(ctx, sl, "scip-go", "/acme/code", nil); err != nil || latest != nil {
		t.Fatalf("staged SCIP must stay invisible before FinishRun(success): latest=%+v err=%v", latest, err)
	}
	if _, err := h.WorkflowRun.FinishRun(context.Background(), &corev1.FinishWorkflowRunRequest{
		RunToken: okStart.GetRunToken(), Conclusion: "success", ExitCode: 0,
	}); err != nil {
		t.Fatalf("FinishRun success: %v", err)
	}
	if latest, err := h.CodeIntel.LatestSCIPIndex(ctx, sl, "scip-go", "/acme/code", nil); err != nil || latest == nil {
		t.Fatalf("fenced FinishRun(success) must promote staged SCIP: latest=%+v err=%v", latest, err)
	}
}

// Row 12: Regeneration run returns unauthorized file or symlink -> entire writeback rejected atomically.
func TestWorkflowV2Acceptance_Row12_RegenerationWritebackAtomicRejection(t *testing.T) {
	mem, h := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "regen-acc"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/regenacc"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}
	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice", Account: "acme", Name: "regen-acc-runner", Runtime: workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = mem.Runners.ExposeRunner(ctx, runner.GetId(), slice.Id, "user_alice")
	_, _, _ = mem.Runners.SetSliceRunnerPool(ctx, slice.Id, []string{runner.GetId()})
	conn := h.Runner.hub.RegisterDaemon(runner.GetId(), storage.InstanceKey(runner.GetId(), "inst"), 2)
	defer h.Runner.hub.UnregisterDaemon(conn)

	baseCommit := commitFilesOnSlice(t, ctx, h, sliceRef, map[string]string{
		"/acme/regenacc/.gitslice/config.yaml": `version: 2
merge:
  rules:
    - paths: ["lock.txt"]
      merge: regenerate:regenacc/regen-lock
`,
		"/acme/regenacc/.gitslice/workflows/regen-lock.yaml": `version: 2
on: [manual]
runs_on: pool
capabilities: [regeneration_writeback]
bash:
  container:
    image: alpine
  run: echo regen
`,
		"/acme/regenacc/manifest.json": `{"a":1,"b":1}`,
		"/acme/regenacc/lock.txt":      "a=1\nc1\nc2\nb=1\n",
	})

	cs, origPS := createChangesetOnSlice(t, ctx, h, sliceRef, baseCommit, "bump b", map[string]string{
		"/acme/regenacc/manifest.json": `{"a":1,"b":2}`,
		"/acme/regenacc/lock.txt":      "a=1\nc1\nc2\nb=2\n",
	})
	commitFilesOnSlice(t, ctx, h, sliceRef, map[string]string{
		"/acme/regenacc/lock.txt": "a=2\nc1\nc2\nb=1\n",
	})

	_, _ = h.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId: cs.GetId(), ExpectedCurrentPatchsetId: origPS.GetId(),
	})

	var regenAssign *corev1.WorkflowRunAssignment
	select {
	case msg := <-conn.Send:
		for _, r := range msg.GetAssignRuns().GetRuns() {
			if r.GetWorkflowId() == "regenacc/regen-lock" {
				regenAssign = r
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for regen-lock assignment")
	}
	if regenAssign == nil {
		t.Fatal("missing regen-lock assignment")
	}
	runObj, err := mem.Workflows.GetRun(ctx, regenAssign.GetRunId())
	if err != nil {
		t.Fatal(err)
	}
	beforeCS, _ := h.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: cs.GetId()})
	beforeCount := len(beforeCS.GetPatchsets())

	// Case A: Mixed batch containing BOTH an authorized file AND an unauthorized file -> ENTIRE writeback rejected atomically!
	err = h.Runner.applyRegeneratedRunFiles(ctx, runObj, []*corev1.CapturedRunFile{
		{Path: "regenacc/lock.txt", Content: []byte("a=2\nb=2\n"), Mode: 0o100644},
		{Path: "regenacc/manifest.json", Content: []byte("pwned"), Mode: 0o100644},
	})
	if !errors.Is(err, workflows.ErrRegenWritebackRejected) {
		t.Fatalf("unauthorized mixed writeback err = %v, want ErrRegenWritebackRejected", err)
	}

	// Case B: Symlink on authorized path -> ENTIRE writeback rejected atomically!
	err = h.Runner.applyRegeneratedRunFiles(ctx, runObj, []*corev1.CapturedRunFile{
		{Path: "regenacc/lock.txt", Content: []byte("/etc/passwd"), Mode: 0o120777},
	})
	if !errors.Is(err, workflows.ErrRegenWritebackRejected) {
		t.Fatalf("symlink writeback err = %v, want ErrRegenWritebackRejected", err)
	}

	// Case C: Path traversal -> rejected atomically!
	err = h.Runner.applyRegeneratedRunFiles(ctx, runObj, []*corev1.CapturedRunFile{
		{Path: "regenacc/../escape.txt", Content: []byte("bad"), Mode: 0o100644},
	})
	if !errors.Is(err, workflows.ErrRegenWritebackRejected) {
		t.Fatalf("path traversal writeback err = %v, want ErrRegenWritebackRejected", err)
	}

	// Verify ZERO partial patchsets were written!
	afterCS, _ := h.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: cs.GetId()})
	if len(afterCS.GetPatchsets()) != beforeCount {
		t.Fatalf("atomic rejection failed: patchset count grew from %d to %d", beforeCount, len(afterCS.GetPatchsets()))
	}
}

type captureWatchSink struct {
	mu     sync.Mutex
	events []*corev1.WatchEvent
	notify chan struct{}
}

func (s *captureWatchSink) Send(ev *corev1.WatchEvent) error {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return nil
}

func (s *captureWatchSink) snapshot() []*corev1.WatchEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*corev1.WatchEvent, len(s.events))
	copy(out, s.events)
	return out
}

// Row 17: Runner log streaming + disconnect/reconnect contiguous replay (after_seq) + run.log.gap control frame when truncated.
func TestWorkflowV2Acceptance_Row17_RunnerLogReplayAndTruncationGap(t *testing.T) {
	mem, h, _ := setupAcceptanceEnv(t, "", "")
	mem.AddAccount("user_alice", "acme")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "logs"}, []string{"/acme/logs"}, "private")
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice", Account: "acme", Name: "log-runner", Runtime: workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatal(err)
	}
	conn := h.Runner.hub.RegisterDaemon(runner.GetId(), storage.InstanceKey(runner.GetId(), "inst"), 2)
	defer h.Runner.hub.UnregisterDaemon(conn)

	// 1. Seed run and stream chunks with disconnect/reconnect duplicate retries -> RunAck + contiguous replay via after_seq.
	_ = mem.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
		RevisionDigest: "sha256:rev_r17", AccountID: "acme", WorkflowID: "logs/build",
		CompiledSpecJSON: `{"id":"logs/build"}`, AuthorityDigest: "sha256:auth_r17",
	})
	_, _, _ = mem.Workflows.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID: "ev_r17", AccountID: "acme", Kind: "manual",
	}, "logs/build", "manual", "manual:r17", time.Hour)
	_, _, _ = mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID: "inv_r17", AccountID: "acme", WorkflowID: "logs/build", EventID: "ev_r17",
		RevisionDigest: "sha256:rev_r17", MaxAttempts: 1,
	})
	if err := mem.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID: "run_r17_stream", AccountID: "acme", WorkflowID: "logs/build", InvocationID: "inv_r17",
		Folder: "/acme/logs", ExecutionTarget: "runner", TrustClass: "pool",
	}); err != nil {
		t.Fatalf("CreateRootRun: %v", err)
	}
	if _, _, err := mem.Workflows.ClaimRunnerRun(ctx, "run_r17_stream", runner.GetId(), conn.Instance, "l_r17", 0, time.Minute, time.Minute); err != nil {
		t.Fatalf("ClaimRunnerRun: %v", err)
	}

	// Send chunks 1, 2, then simulate disconnect & replay 2 (duplicate!), 3, 4.
	frames := []struct {
		seq   int64
		chunk string
	}{
		{1, "line-1\n"},
		{2, "line-2\n"},
		{2, "line-2\n"}, // duplicate retransmit after reconnect
		{3, "line-3\n"},
		{4, "line-4\n"},
	}
	for _, f := range frames {
		h.Runner.handleWorkflowRunUpdate(ctx, runner.GetId(), conn, &corev1.WorkflowRunUpdate{
			RunId: "run_r17_stream", ExecutionEpoch: 1, ClientSeq: f.seq, Stream: "stdout", LogChunk: f.chunk,
		})
		select {
		case ackMsg := <-conn.Send:
			ack := ackMsg.GetRunAck()
			if ack == nil || ack.GetAckedClientSeq() != f.seq {
				t.Fatalf("expected RunAck(seq=%d), got %+v", f.seq, ackMsg)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing RunAck for seq=%d", f.seq)
		}
	}

	fullLogs, err := h.Workflow.ListRunLogs(ctx, &corev1.ListRunLogsRequest{RunId: "run_r17_stream", AfterSeq: 0})
	if err != nil || len(fullLogs.GetLogs()) != 4 {
		t.Fatalf("full replay = (%+v, %v), want 4 contiguous deduplicated chunks", fullLogs, err)
	}
	for i, l := range fullLogs.GetLogs() {
		if l.GetSeq() != int64(i+1) {
			t.Fatalf("log[%d].Seq = %d, want %d", i, l.GetSeq(), i+1)
		}
	}
	tailLogs, err := h.Workflow.ListRunLogs(ctx, &corev1.ListRunLogsRequest{RunId: "run_r17_stream", AfterSeq: 2})
	if err != nil || len(tailLogs.GetLogs()) != 2 || tailLogs.GetLogs()[0].GetSeq() != 3 || tailLogs.GetLogs()[1].GetSeq() != 4 {
		t.Fatalf("after_seq=2 replay = (%+v, %v), want [3, 4]", tailLogs, err)
	}

	// 2. Truncated live window (MinRetainedSeq = 6, client resumes from after_seq = 2) -> emits explicit run.log.gap then seqs 6, 7!
	_, _, _ = mem.Workflows.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID: "ev_r17_gap", AccountID: "acme", Kind: "manual",
	}, "logs/build", "manual", "manual:r17gap", time.Hour)
	_, _, _ = mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID: "inv_r17_gap", AccountID: "acme", WorkflowID: "logs/build", EventID: "ev_r17_gap",
		RevisionDigest: "sha256:rev_r17", MaxAttempts: 1,
	})
	if err := mem.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID: "run_r17_gap", AccountID: "acme", WorkflowID: "logs/build", InvocationID: "inv_r17_gap",
		Folder: "/acme/logs", ExecutionTarget: "runner", TrustClass: "pool", MinRetainedSeq: 6,
	}); err != nil {
		t.Fatalf("CreateRootRun gap: %v", err)
	}
	if _, _, err := mem.Workflows.ClaimRunnerRun(ctx, "run_r17_gap", runner.GetId(), conn.Instance, "l_r17_gap", 0, time.Minute, time.Minute); err != nil {
		t.Fatalf("ClaimRunnerRun gap: %v", err)
	}
	_, _, _ = mem.Workflows.AppendRunLog(ctx, "run_r17_gap", 1, 6, "stdout", "retained-6\n")
	_, _, _ = mem.Workflows.AppendRunLog(ctx, "run_r17_gap", 1, 7, "stdout", "retained-7\n")

	watchCtx, cancel := context.WithCancel(ctx)
	sink := &captureWatchSink{notify: make(chan struct{}, 16)}
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- notification.RunWatchSession(watchCtx, notification.WatchDeps{
			Auth:      mem.Auth,
			Slices:    mem.Slices,
			Workflows: mem.Workflows,
			Watch:     h.watch,
		}, notification.WatchSessionOptions{
			SubjectID:       "user_alice",
			LogRunIDs:       []string{"run_r17_gap"},
			LogAfterSeq:     map[string]int64{"run_r17_gap": 2},
			IncludeSnapshot: true,
		}, sink)
	}()

	deadline := time.Now().Add(3 * time.Second)
	var gapSeen bool
	var logSeqs []int64
	for time.Now().Before(deadline) {
		evs := sink.snapshot()
		gapSeen = false
		logSeqs = nil
		for _, e := range evs {
			if e.GetKind() == "run.log.gap" && e.GetRunId() == "run_r17_gap" && e.GetLogGapDroppedThroughSeq() == 5 {
				gapSeen = true
			}
			if e.GetKind() == "run.log" && e.GetRunId() == "run_r17_gap" {
				logSeqs = append(logSeqs, e.GetLogSeq())
			}
		}
		if gapSeen && len(logSeqs) >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel()
	<-watchDone

	if !gapSeen {
		t.Fatalf("expected run.log.gap(dropped_through_seq=5), got events: %+v", sink.snapshot())
	}
	if len(logSeqs) != 2 || logSeqs[0] != 6 || logSeqs[1] != 7 {
		t.Fatalf("expected contiguous post-gap log seqs [6, 7], got %v", logSeqs)
	}
}

// Row 18: Doorbell capacity-aware demand calculation excludes waiting parents, blocked approvals/grants,
// future delayed retries, concurrency-capped runs, canceled runs, and trust-class-incompatible jobs.
func TestWorkflowV2Acceptance_Row18_DoorbellCapacityAwareDemandCalculation(t *testing.T) {
	var lastEligible atomic.Int32
	var ringCount atomic.Int32
	doorbellSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RunnerID       string `json:"runner_id"`
			EligibleQueued int    `json:"eligible_queued"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ringCount.Add(1)
		lastEligible.Store(int32(body.EligibleQueued))
		_, _ = w.Write([]byte(`{"listening":1}`))
	}))
	defer doorbellSrv.Close()

	mem, h, _ := setupAcceptanceEnv(t, "", "")
	mem.AddAccount("user_alice", "acme")
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	bell, err := doorbell.New(doorbellSrv.URL, "bell-secret-r18")
	if err != nil {
		t.Fatalf("doorbell.New: %v", err)
	}
	h.setDoorbell(bell)

	// Register a detached pool runner (no host_exec, labels=[ci]).
	poll0, err := h.Runner.StandbyPoll(ctx, &corev1.StandbyPollRequest{
		Name: "pool-runner-1", Runtime: workflowRunnerRuntime, DoorbellOpen: true,
		Metadata: &corev1.RunnerMetadata{Os: "linux", Arch: "amd64", Labels: []string{"ci"}, AllowHostExec: false},
	})
	if err != nil {
		t.Fatalf("StandbyPoll initial: %v", err)
	}
	_ = mem.Runners.SetRunnerStatus(ctx, poll0.GetRunnerId(), "online")

	putSpec := func(revID, wfID string, spec workflowspec.CompiledWorkflow) {
		raw, _ := json.Marshal(spec)
		_ = mem.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
			RevisionDigest: revID, AccountID: "acme", WorkflowID: wfID, CompiledSpecJSON: string(raw), AuthorityDigest: "sha256:a",
		})
	}
	putSpec("sha256:r18_pool", "app/pool", workflowspec.CompiledWorkflow{
		ID: "app/pool", ExecutorKind: workflowspec.ExecutorBash,
		RunsOn: &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool, OS: "linux", Arch: "amd64", Labels: []string{"ci"}},
	})
	putSpec("sha256:r18_hostexec", "app/hostexec", workflowspec.CompiledWorkflow{
		ID: "app/hostexec", ExecutorKind: workflowspec.ExecutorBash,
		RunsOn: &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool, HostExec: true},
	})
	putSpec("sha256:r18_self", "app/self", workflowspec.CompiledWorkflow{
		ID: "app/self", ExecutorKind: workflowspec.ExecutorBash,
		RunsOn: &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassSelfHosted, Targets: []string{"other-runner"}},
	})

	addRun := func(id, wfID, revID string, r storage.WorkflowRunRecord) storage.WorkflowRunRecord {
		invID := "inv_" + id
		_, _, _ = mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
			ID: invID, AccountID: "acme", WorkflowID: wfID, EventID: "ev_" + id, RevisionDigest: revID, MaxAttempts: 1,
		})
		r.ID = id
		r.AccountID = "acme"
		r.WorkflowID = wfID
		r.InvocationID = invID
		if err := mem.Workflows.CreateRootRun(ctx, r); err != nil {
			t.Fatalf("CreateRootRun(%s): %v", id, err)
		}
		return r
	}

	// 1. Exactly ONE genuinely eligible queued pool run!
	eligibleRun := addRun("r18_eligible", "app/pool", "sha256:r18_pool", storage.WorkflowRunRecord{
		ExecutionTarget: "runner", TrustClass: "pool", Phase: "queued",
	})
	// 2. Waiting pipeline parent -> EXCLUDED!
	waitingParent := addRun("r18_waiting_parent", "app/pool", "sha256:r18_pool", storage.WorkflowRunRecord{
		ExecutionTarget: "server", TrustClass: "hosted", Phase: "waiting", WaitingReason: "pipeline_children",
	})
	// 3. Blocked approvals & missing cross-folder grant -> EXCLUDED!
	addRun("r18_blocked_approval", "app/pool", "sha256:r18_pool", storage.WorkflowRunRecord{
		ExecutionTarget: "runner", TrustClass: "pool", Phase: "queued", QueueReason: "approval_required",
	})
	addRun("r18_blocked_grant", "app/pool", "sha256:r18_pool", storage.WorkflowRunRecord{
		ExecutionTarget: "runner", TrustClass: "pool", Phase: "queued",
		TargetSliceID: "slice_ungranted", TargetSliceVersion: 1, CheckoutScopeHash: "h", AuthorityDigest: "sha256:ungranted",
	})
	// 4. Future delayed retry -> EXCLUDED!
	futureRetry := time.Now().UTC().Add(10 * time.Minute)
	addRun("r18_delayed_retry", "app/pool", "sha256:r18_pool", storage.WorkflowRunRecord{
		ExecutionTarget: "runner", TrustClass: "pool", Phase: "queued", NextAttemptAt: &futureRetry,
	})
	// 5. Concurrency-capped run -> EXCLUDED!
	addRun("r18_concurrency_capped", "app/pool", "sha256:r18_pool", storage.WorkflowRunRecord{
		ExecutionTarget: "runner", TrustClass: "pool", Phase: "queued", QueueReason: "concurrency_capped",
	})
	// 6. Canceled run -> EXCLUDED!
	addRun("r18_canceled", "app/pool", "sha256:r18_pool", storage.WorkflowRunRecord{
		ExecutionTarget: "runner", TrustClass: "pool", Phase: "completed", Conclusion: "canceled",
	})
	// 7. Trust-class-incompatible jobs (hosted, other self-hosted target, host_exec) -> EXCLUDED!
	hostedJob := addRun("r18_hosted", "app/pool", "sha256:r18_pool", storage.WorkflowRunRecord{
		ExecutionTarget: "hosted", TrustClass: "hosted", Phase: "queued",
	})
	addRun("r18_other_self", "app/self", "sha256:r18_self", storage.WorkflowRunRecord{
		ExecutionTarget: "runner", TrustClass: "self_hosted", Phase: "queued",
	})
	addRun("r18_host_exec", "app/hostexec", "sha256:r18_hostexec", storage.WorkflowRunRecord{
		ExecutionTarget: "runner", TrustClass: "pool", Phase: "queued",
	})

	// StandbyPoll must report EligibleQueued == 1 (NOT 10!).
	poll1, err := h.Runner.StandbyPoll(ctx, &corev1.StandbyPollRequest{
		Name: "pool-runner-1", Runtime: workflowRunnerRuntime, DoorbellOpen: true,
		Metadata: &corev1.RunnerMetadata{Os: "linux", Arch: "amd64", Labels: []string{"ci"}, AllowHostExec: false},
	})
	if err != nil {
		t.Fatalf("StandbyPoll: %v", err)
	}
	if poll1.GetEligibleQueued() != 1 || !poll1.GetPending() {
		t.Fatalf("EligibleQueued = %d (pending=%v), want 1 (all ineligible runs must be excluded)", poll1.GetEligibleQueued(), poll1.GetPending())
	}

	// Waiting parent & hosted job MUST trigger ZERO Doorbell rings (no spurious scale-up)!
	h.Runner.wakeWorkflowRunners(ctx, waitingParent)
	h.Runner.wakeWorkflowRunners(ctx, hostedJob)
	h.Runner.WaitDoorbellRings(ctx)
	if ringCount.Load() != 0 {
		t.Fatalf("spurious doorbell rings for waiting parent / hosted job: %d", ringCount.Load())
	}

	// Waking on eligible run rings Doorbell with exact eligible_queued == 1!
	h.Runner.wakeWorkflowRunners(ctx, eligibleRun)
	h.Runner.WaitDoorbellRings(ctx)
	if ringCount.Load() != 1 || lastEligible.Load() != 1 {
		t.Fatalf("doorbell rings=%d lastEligible=%d, want rings=1 eligible_queued=1", ringCount.Load(), lastEligible.Load())
	}
}

// Row 24: Two concurrent runs fetching archive manifest & blobs -> isolated scopes and ZERO cross-tenant blob oracle.
func TestWorkflowV2Acceptance_Row24_ConcurrentArchiveFetchZeroCrossTenantBlobOracle(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	const secret = "row24-secret"
	mem, h, engine := setupAcceptanceEnv(t, dispatchSrv.URL, secret)
	mem.AddAccount("user_a", "tenanta")
	mem.AddAccount("user_b", "tenantb")
	sliceA := &corev1.SliceRef{Account: "tenanta", Slice: "vault"}
	sliceB := &corev1.SliceRef{Account: "tenantb", Slice: "web"}
	mem.PutSlice(sliceA, []string{"/tenanta/vault"}, "private")
	mem.PutSlice(sliceB, []string{"/tenantb/web"}, "private")
	ctxA := authctx.WithSubjectID(context.Background(), "user_a")
	ctxB := authctx.WithSubjectID(context.Background(), "user_b")

	wfYAML := `version: 2
on: [manual]
runs_on: hosted
bash:
  runtime: go
  checkout: folder
  run: echo ok
`
	headA := commitFilesOnSlice(t, ctxA, h, sliceA, map[string]string{
		"/tenanta/vault/.gitslice/workflows/ci.yaml": wfYAML,
		"/tenanta/vault/secret.txt":                  "TENANT-A-TOP-SECRET-KEY\n",
	})
	headB := commitFilesOnSlice(t, ctxB, h, sliceB, map[string]string{
		"/tenantb/web/.gitslice/workflows/ci.yaml": wfYAML,
		"/tenantb/web/index.txt":                   "tenant-b-public-index\n",
	})
	projectAccountCatalog(t, ctxA, mem, engine, "tenanta", headA)
	projectAccountCatalog(t, ctxB, mem, engine, "tenantb", headB)

	trigA, err := h.Workflow.TriggerWorkflow(ctxA, &corev1.TriggerWorkflowRequest{Account: "tenanta", WorkflowId: "vault/ci"})
	if err != nil {
		t.Fatalf("TriggerWorkflow A: %v", err)
	}
	trigB, err := h.Workflow.TriggerWorkflow(ctxB, &corev1.TriggerWorkflowRequest{Account: "tenantb", WorkflowId: "web/ci"})
	if err != nil {
		t.Fatalf("TriggerWorkflow B: %v", err)
	}
	startA, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{RunId: trigA.GetRun().GetId(), DispatcherKey: secret})
	if err != nil {
		t.Fatalf("StartRun A: %v", err)
	}
	startB, err := h.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{RunId: trigB.GetRun().GetId(), DispatcherKey: secret})
	if err != nil {
		t.Fatalf("StartRun B: %v", err)
	}

	fetchManifest := func(tok string) archiveManifestResponse {
		req := httptest.NewRequest(http.MethodGet, "/v1/runs/archive/manifest", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.WorkflowRun.ServeRunsHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET manifest status=%d body=%s", rec.Code, rec.Body.String())
		}
		var m archiveManifestResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatalf("unmarshal manifest: %v", err)
		}
		return m
	}

	var manA, manB archiveManifestResponse
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); manA = fetchManifest(startA.GetRunToken()) }()
	go func() { defer wg.Done(); manB = fetchManifest(startB.GetRunToken()) }()
	wg.Wait()

	var secretHash, indexHash string
	for _, e := range manA.Entries {
		if strings.HasSuffix(e.Path, "secret.txt") {
			secretHash = e.ContentHash
		}
		if strings.Contains(e.Path, "index.txt") {
			t.Fatalf("tenant A manifest leaked tenant B entry: %+v", e)
		}
	}
	for _, e := range manB.Entries {
		if strings.HasSuffix(e.Path, "index.txt") {
			indexHash = e.ContentHash
		}
		if strings.Contains(e.Path, "secret.txt") {
			t.Fatalf("tenant B manifest leaked tenant A entry: %+v", e)
		}
	}
	if secretHash == "" || indexHash == "" {
		t.Fatalf("missing hashes: secretHash=%q indexHash=%q", secretHash, indexHash)
	}

	// Concurrent valid fetches succeed with exact contents, while cross-tenant blob oracle attempts are rejected 403!
	fetchBlobs := func(tok string, hashes []string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(archiveBlobsRequest{Hashes: hashes})
		req := httptest.NewRequest(http.MethodPost, "/v1/runs/archive/blobs", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.WorkflowRun.ServeRunsHTTP(rec, req)
		return rec
	}

	extractTarGz := func(raw []byte) map[string]string {
		gz, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		out := map[string]string{}
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("tar.Next: %v", err)
			}
			data, _ := io.ReadAll(tr)
			out[hdr.Name] = string(data)
		}
		return out
	}

	var recAOK, recBOK, recBOracle, recBMixed, recAOracle *httptest.ResponseRecorder
	wg.Add(5)
	go func() { defer wg.Done(); recAOK = fetchBlobs(startA.GetRunToken(), []string{secretHash}) }()
	go func() { defer wg.Done(); recBOK = fetchBlobs(startB.GetRunToken(), []string{indexHash}) }()
	go func() { defer wg.Done(); recBOracle = fetchBlobs(startB.GetRunToken(), []string{secretHash}) }()
	go func() { defer wg.Done(); recBMixed = fetchBlobs(startB.GetRunToken(), []string{indexHash, secretHash}) }()
	go func() { defer wg.Done(); recAOracle = fetchBlobs(startA.GetRunToken(), []string{indexHash}) }()
	wg.Wait()

	if recAOK.Code != http.StatusOK || extractTarGz(recAOK.Body.Bytes())[secretHash] != "TENANT-A-TOP-SECRET-KEY\n" {
		t.Fatalf("tenant A own blob fetch failed: code=%d", recAOK.Code)
	}
	if recBOK.Code != http.StatusOK || extractTarGz(recBOK.Body.Bytes())[indexHash] != "tenant-b-public-index\n" {
		t.Fatalf("tenant B own blob fetch failed: code=%d", recBOK.Code)
	}
	if recBOracle.Code != http.StatusForbidden {
		t.Fatalf("cross-tenant blob oracle (B -> A) status=%d, want 403 Forbidden", recBOracle.Code)
	}
	if recBMixed.Code != http.StatusForbidden {
		t.Fatalf("cross-tenant mixed blob oracle (B -> [B, A]) status=%d, want 403 Forbidden", recBMixed.Code)
	}
	if recAOracle.Code != http.StatusForbidden {
		t.Fatalf("cross-tenant blob oracle (A -> B) status=%d, want 403 Forbidden", recAOracle.Code)
	}
}
