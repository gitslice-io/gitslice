package service

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestReleasesAndAssetsLifecycle(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := asUser(t, handlers, "user_alice", "alice")
	bob := asUser(t, handlers, "user_bob", "bobby")

	if _, err := handlers.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "labs"}); err != nil {
		t.Fatal(err)
	}
	seedPathInMemoryRepo(t, mem, "commit_base", "/labs/app/main.go", "package main\n")
	sliceRef := &corev1.SliceRef{Account: "labs", Slice: "app"}
	if _, err := handlers.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           sliceRef,
		IncludedPaths: []string{"/labs/app"},
		Visibility:    "public",
	}); err != nil {
		t.Fatal(err)
	}

	// Create published release v1.0.0 and draft v1.1.0-rc1.
	rel, err := handlers.Release.CreateRelease(alice, &corev1.CreateReleaseRequest{
		Slice:    sliceRef,
		TagName:  "v1.0.0",
		CommitId: "commit_base",
		Title:    "v1.0.0 — Initial release",
		Body:     "## Highlights\n- First stable release",
	})
	if err != nil {
		t.Fatalf("CreateRelease(v1.0.0): %v", err)
	}
	if rel.GetAuthorUsername() != "alice" || rel.GetPublishedAt() == "" {
		t.Fatalf("unexpected release: %+v", rel)
	}
	if _, err := handlers.Release.CreateRelease(alice, &corev1.CreateReleaseRequest{
		Slice:      sliceRef,
		TagName:    "v1.1.0-rc1",
		CommitId:   "commit_base",
		Title:      "Draft RC",
		Prerelease: true,
		Draft:      true,
	}); err != nil {
		t.Fatalf("CreateRelease(draft): %v", err)
	}

	// Public visitor Bob sees only published release even with include_drafts=true.
	bobList, err := handlers.Release.ListReleases(bob, &corev1.ListReleasesRequest{
		Slice:         sliceRef,
		IncludeDrafts: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(bobList.GetReleases()) != 1 || bobList.GetReleases()[0].GetTagName() != "v1.0.0" {
		t.Fatalf("bob expected only v1.0.0, got %+v", bobList.GetReleases())
	}

	// Maintainer Alice sees both with include_drafts=true.
	aliceList, err := handlers.Release.ListReleases(alice, &corev1.ListReleasesRequest{
		Slice:         sliceRef,
		IncludeDrafts: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(aliceList.GetReleases()) != 2 {
		t.Fatalf("alice expected 2 releases, got %d", len(aliceList.GetReleases()))
	}

	// Upload a binary asset and download it over HTTP as public visitor Bob.
	payload := []byte("gitslice-binary-v1.0.0")
	asset, err := handlers.Release.UploadReleaseAsset(alice, &corev1.UploadReleaseAssetRequest{
		ReleaseId:   rel.GetId(),
		Name:        "app-linux-amd64.tar.gz",
		ContentType: "application/gzip",
		Data:        payload,
	})
	if err != nil {
		t.Fatalf("UploadReleaseAsset: %v", err)
	}
	if asset.GetSizeBytes() != int64(len(payload)) || asset.GetSha256() == "" || asset.GetDownloadUrl() == "" {
		t.Fatalf("unexpected asset: %+v", asset)
	}

	req := httptest.NewRequest(http.MethodGet, asset.GetDownloadUrl(), nil).WithContext(bob)
	rec := httptest.NewRecorder()
	handlers.Release.ServeAssetHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET asset = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("downloaded asset mismatch: got %q", rec.Body.String())
	}
	if rec.Header().Get("X-Checksum-SHA256") != asset.GetSha256() {
		t.Fatalf("missing X-Checksum-SHA256 header")
	}

	got, err := handlers.Release.GetRelease(bob, &corev1.GetReleaseRequest{Slice: sliceRef, TagName: "v1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.GetAssets()) != 1 || got.GetAssets()[0].GetDownloadCount() != 1 {
		t.Fatalf("expected download_count=1, got %+v", got.GetAssets())
	}
}

func TestUserFacingWorkflowArtifactsListAndDownload(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := asUser(t, handlers, "user_alice", "alice")

	if _, err := handlers.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "labs"}); err != nil {
		t.Fatal(err)
	}
	runID := "wrun_test_artifact_1"
	if err := mem.Workflows.PutRevision(alice, storage.WorkflowRevisionRecord{
		RevisionDigest:   "sha256:rev_art_1",
		AccountID:        "labs",
		WorkflowID:       "app/build",
		CompiledSpecJSON: `{}`,
		AuthorityDigest:  "sha256:auth_art_1",
	}); err != nil {
		t.Fatal(err)
	}
	evID, _, err := mem.Workflows.IngestDeduplicatedEvent(alice, storage.WorkflowEventRecord{
		ID:          "wev_art_1",
		AccountID:   "labs",
		Kind:        "manual",
		RootEventID: "wev_art_1",
		TrustLevel:  "trusted",
	}, "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	inv, _, err := mem.Workflows.CreateOrGetInvocation(alice, storage.WorkflowInvocationRecord{
		ID:             "winv_art_1",
		AccountID:      "labs",
		WorkflowID:     "app/build",
		EventID:        evID,
		InvocationKey:  "art_1",
		RevisionDigest: "sha256:rev_art_1",
		MaxAttempts:    1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Workflows.CreateRootRun(alice, storage.WorkflowRunRecord{
		ID:              runID,
		AccountID:       "labs",
		WorkflowID:      "app/build",
		InvocationID:    inv.ID,
		Folder:          "/labs/app",
		Action:          "bash",
		EventID:         evID,
		EventKind:       "manual",
		ExecutionTarget: "hosted",
		TrustClass:      "hosted",
	}); err != nil {
		t.Fatalf("CreateRootRun: %v", err)
	}
	started, _, err := mem.Workflows.StartHostedRun(alice, runID, "lease_art_1", 0, time.Minute)
	if err != nil {
		t.Fatalf("StartHostedRun: %v", err)
	}
	content := []byte("coverage: 92.4%\n")
	if err := mem.Objects.Put(alice, workflowArtifactObjectKey("deadbeef"), bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	if err := mem.Workflows.StageArtifact(alice, storage.WorkflowArtifactRecord{
		ID:        "wart_1",
		AccountID: "labs",
		RunID:     started.ID,
		RootRunID: started.ID,
		Attempt:   started.Attempt,
		Folder:    "/labs/app",
		Name:      "coverage.txt",
		SizeBytes: int64(len(content)),
		SHA256:    "deadbeef",
		ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}, started.ExecutionEpoch); err != nil {
		t.Fatal(err)
	}
	exit0 := 0
	if _, err := mem.Workflows.FinishRunAndPromoteStaged(alice, started.ID, started.ExecutionEpoch, "success", "", &exit0); err != nil {
		t.Fatalf("FinishRunAndPromoteStaged: %v", err)
	}

	listed, err := handlers.Workflow.ListRunArtifacts(alice, &corev1.ListRunArtifactsRequest{
		RunId: started.ID,
	})
	if err != nil {
		t.Fatalf("ListRunArtifacts: %v", err)
	}
	if len(listed.GetArtifacts()) != 1 || listed.GetArtifacts()[0].GetName() != "coverage.txt" {
		t.Fatalf("unexpected artifacts: %+v", listed.GetArtifacts())
	}

	req := httptest.NewRequest(http.MethodGet, listed.GetArtifacts()[0].GetDownloadUrl(), nil).WithContext(alice)
	rec := httptest.NewRecorder()
	handlers.Workflow.ServeUserArtifactHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("GET user artifact = %d %q, want 200 %q", rec.Code, rec.Body.String(), string(content))
	}
}
