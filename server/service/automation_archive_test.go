package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
)

func TestServeArchiveHTTPExcludesPathsBeforeSizeCap(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "exclorg"}); err != nil {
		t.Fatal(err)
	}
	homeRef := &corev1.SliceRef{Account: "exclorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/exclorg/app/main.ts", "console.log('ok')\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/exclorg/app/big/snapshot.json", strings.Repeat("x", 1024))
	commitSliceFile(t, alice, h, mem, homeRef, "/exclorg/app/.gitslice/config.yaml", `version: 1
automations:
  build:
    on: [manual]
    action:
      bash:
        runs_on: [ci]
        checkout: folder
        exclude:
          - big
        run: echo ok
`)

	_, trigSvc, runSvc := newAutomationTestServices(mem, "dispatch-secret")
	runResp, err := trigSvc.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account:      "exclorg",
		AutomationId: "app/build",
	})
	if err != nil {
		t.Fatalf("RunAutomation: %v", err)
	}
	started, err := runSvc.StartRun(context.Background(), &corev1.StartAutomationRunRequest{
		RunId:         runResp.GetId(),
		DispatcherKey: "dispatch-secret",
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/automation-archive", nil)
	req.Header.Set("Authorization", "Bearer "+started.GetRunToken())
	rec := httptest.NewRecorder()
	runSvc.ServeArchiveHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("archive status = %d body=%s", rec.Code, rec.Body.String())
	}
	files := readTarGz(t, rec.Body)
	if files["app/main.ts"] != "console.log('ok')\n" {
		t.Fatalf("missing app/main.ts in archive: %+v", files)
	}
	if _, leaked := files["app/big/snapshot.json"]; leaked {
		t.Fatalf("excluded path app/big/snapshot.json leaked into archive: %+v", files)
	}

	// Verify collectArchiveEntries ignores excluded huge entries before checking maxAutomationArchiveBytes.
	rootTreeID, err := mem.Repository.RootTreeForCommit(context.Background(), runResp.GetDefinitionCommitId())
	if err != nil {
		t.Fatalf("RootTreeForCommit: %v", err)
	}
	excludes, err := checkoutExcludes("exclorg", "/exclorg/app", &automations.BashAction{
		Checkout: automations.BashCheckoutFolder,
		Exclude:  []string{"big"},
	})
	if err != nil {
		t.Fatalf("checkoutExcludes: %v", err)
	}
	entries, err := runSvc.collectArchiveEntries(context.Background(), rootTreeID, "exclorg", []string{"/exclorg/app"}, nil, excludes, maxAutomationArchiveFiles, maxAutomationArchiveBytes)
	if err != nil {
		t.Fatalf("collectArchiveEntries: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Path, "/big/") {
			t.Fatalf("collectArchiveEntries returned excluded entry %q", e.Path)
		}
	}

	// Verify pathExcluded matches nested paths, skips siblings with shared prefix, and matches globs.
	if !pathExcluded("/exclorg/app/big/snapshot.json", []string{"/exclorg/app/big"}) {
		t.Fatal("expected nested excluded path to match")
	}
	if pathExcluded("/exclorg/app/bigger/keep.txt", []string{"/exclorg/app/big"}) {
		t.Fatal("sibling prefix /exclorg/app/bigger must not match /exclorg/app/big")
	}
	if !pathExcluded("/exclorg/app/meta/0001_snapshot.json", []string{"/exclorg/app/meta/*_snapshot.json"}) {
		t.Fatal("expected glob exclude to match 0001_snapshot.json")
	}
	if pathExcluded("/exclorg/app/meta/_journal.json", []string{"/exclorg/app/meta/*_snapshot.json"}) {
		t.Fatal("glob *_snapshot.json must not match _journal.json")
	}

	// Verify exclude path outside account is rejected.
	if _, err := checkoutExcludes("exclorg", "/exclorg/app", &automations.BashAction{
		Checkout: automations.BashCheckoutFolder,
		Exclude:  []string{"/otherorg/secret"},
	}); err == nil || !strings.Contains(err.Error(), "outside account") {
		t.Fatalf("checkoutExcludes(outside account) = %v, want error", err)
	}

	// Verify collectArchiveEntries enforces cap when huge entry is NOT excluded, skips it when excluded,
	// and allows unlimited total bytes when maxBytes == 0 (manifest mode).
	bigRepo := &oversizedArchiveRepo{
		RepositoryStore: mem.Repository,
		entries: []storage.TreeEntry{
			{Path: "/exclorg/app/small.txt", Kind: "blob", ContentHash: "sha256:1", Size: 10},
			{Path: "/exclorg/app/big/huge.bin", Kind: "blob", ContentHash: "sha256:2", Size: maxAutomationArchiveBytes + 1},
		},
	}
	cappedSvc := &AutomationRunService{Repository: bigRepo}
	if _, err := cappedSvc.collectArchiveEntries(context.Background(), "tree1", "exclorg", []string{"/exclorg/app"}, nil, nil, maxAutomationArchiveFiles, maxAutomationArchiveBytes); err == nil {
		t.Fatal("expected oversized unexcluded tarball archive to fail with ResourceExhausted")
	}
	gotUnlimited, err := cappedSvc.collectArchiveEntries(context.Background(), "tree1", "exclorg", []string{"/exclorg/app"}, nil, nil, maxAutomationManifestFiles, 0)
	if err != nil {
		t.Fatalf("expected manifest mode (maxBytes=0) to accept >256 MiB total, got %v", err)
	}
	if len(gotUnlimited) != 2 {
		t.Fatalf("manifest mode entries = %d, want 2", len(gotUnlimited))
	}
	got, err := cappedSvc.collectArchiveEntries(context.Background(), "tree1", "exclorg", []string{"/exclorg/app"}, nil, []string{"/exclorg/app/big"}, maxAutomationArchiveFiles, maxAutomationArchiveBytes)
	if err != nil {
		t.Fatalf("expected oversized excluded archive to succeed, got %v", err)
	}
	if len(got) != 1 || got[0].Path != "/exclorg/app/small.txt" {
		t.Fatalf("collectArchiveEntries(excluded) = %+v, want only small.txt", got)
	}
}

func TestServeArchiveIncludeOverridesExcludeAndGlobs(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "ovorg"}); err != nil {
		t.Fatal(err)
	}
	homeRef := &corev1.SliceRef{Account: "ovorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/ovorg/turbo/index.ts", "export const ok = true;\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/ovorg/turbo/meta/_journal.json", `{"entries":[]}`)
	commitSliceFile(t, alice, h, mem, homeRef, "/ovorg/turbo/meta/0001_snapshot.json", `{"huge":true}`)
	commitSliceFile(t, alice, h, mem, homeRef, "/ovorg/turbo/.gitslice/config.yaml", `version: 1
automations:
  override-check:
    on: [manual]
    action:
      bash:
        runs_on: [ci]
        checkout: folder
        exclude:
          - meta
        include:
          - meta/_journal.json
        run: echo ok
  glob-check:
    on: [manual]
    action:
      bash:
        runs_on: [ci]
        checkout: folder
        exclude:
          - meta/*_snapshot.json
        run: echo ok
`)

	_, trigSvc, runSvc := newAutomationTestServices(mem, "dispatch-secret")
	for _, autoID := range []string{"turbo/override-check", "turbo/glob-check"} {
		runResp, err := trigSvc.RunAutomation(alice, &corev1.RunAutomationRequest{
			Account:      "ovorg",
			AutomationId: autoID,
		})
		if err != nil {
			t.Fatalf("RunAutomation(%s): %v", autoID, err)
		}
		started, err := runSvc.StartRun(context.Background(), &corev1.StartAutomationRunRequest{
			RunId:         runResp.GetId(),
			DispatcherKey: "dispatch-secret",
		})
		if err != nil {
			t.Fatalf("StartRun(%s): %v", autoID, err)
		}
		req := httptest.NewRequest(http.MethodGet, "/automation-archive", nil)
		req.Header.Set("Authorization", "Bearer "+started.GetRunToken())
		rec := httptest.NewRecorder()
		runSvc.ServeArchiveHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s archive status = %d body=%s", autoID, rec.Code, rec.Body.String())
		}
		files := readTarGz(t, rec.Body)
		if files["turbo/meta/_journal.json"] != `{"entries":[]}` {
			t.Fatalf("%s missing turbo/meta/_journal.json: %+v", autoID, files)
		}
		if _, leaked := files["turbo/meta/0001_snapshot.json"]; leaked {
			t.Fatalf("%s leaked turbo/meta/0001_snapshot.json: %+v", autoID, files)
		}
	}
}

func TestServeArchiveManifestAndBlobsAuthorization(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "manorg"}); err != nil {
		t.Fatal(err)
	}
	homeRef := &corev1.SliceRef{Account: "manorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/manorg/app/hello.txt", "hello world\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/manorg/other/secret.txt", "top-secret\n")
	commitSliceFile(t, alice, h, mem, homeRef, "/manorg/app/.gitslice/config.yaml", `version: 1
automations:
  build:
    on: [manual]
    action:
      bash:
        runs_on: [ci]
        checkout: folder
        run: echo ok
`)

	_, trigSvc, runSvc := newAutomationTestServices(mem, "dispatch-secret")
	runResp, err := trigSvc.RunAutomation(alice, &corev1.RunAutomationRequest{
		Account:      "manorg",
		AutomationId: "app/build",
	})
	if err != nil {
		t.Fatalf("RunAutomation: %v", err)
	}
	started, err := runSvc.StartRun(context.Background(), &corev1.StartAutomationRunRequest{
		RunId:         runResp.GetId(),
		DispatcherKey: "dispatch-secret",
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	// 1. GET /automation-archive/manifest returns entries scoped to /manorg/app.
	mReq := httptest.NewRequest(http.MethodGet, "/automation-archive/manifest", nil)
	mReq.Header.Set("Authorization", "Bearer "+started.GetRunToken())
	mRec := httptest.NewRecorder()
	runSvc.ServeArchiveHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK {
		t.Fatalf("manifest status = %d body=%s", mRec.Code, mRec.Body.String())
	}
	var manifest archiveManifestResponse
	if err := json.NewDecoder(mRec.Body).Decode(&manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	var helloHash string
	for _, entry := range manifest.Entries {
		if entry.Path == "app/hello.txt" {
			helloHash = entry.ContentHash
		}
		if strings.HasPrefix(entry.Path, "other/") {
			t.Fatalf("manifest leaked out-of-scope entry %q", entry.Path)
		}
	}
	if helloHash == "" {
		t.Fatalf("manifest missing app/hello.txt: %+v", manifest.Entries)
	}

	// 2. POST /automation-archive/blobs serves allowed hashes keyed by content_hash.
	bBody, _ := json.Marshal(archiveBlobsRequest{Hashes: []string{helloHash}})
	bReq := httptest.NewRequest(http.MethodPost, "/automation-archive/blobs", bytes.NewReader(bBody))
	bReq.Header.Set("Authorization", "Bearer "+started.GetRunToken())
	bRec := httptest.NewRecorder()
	runSvc.ServeArchiveHTTP(bRec, bReq)
	if bRec.Code != http.StatusOK {
		t.Fatalf("blobs status = %d body=%s", bRec.Code, bRec.Body.String())
	}
	blobs := readTarGz(t, bRec.Body)
	if blobs[helloHash] != "hello world\n" {
		t.Fatalf("blobs[%s] = %q, want hello world", helloHash, blobs[helloHash])
	}

	// 3. POST /automation-archive/blobs rejects hashes outside the run's checkout scope.
	rootTreeID, err := mem.Repository.RootTreeForCommit(context.Background(), runResp.GetDefinitionCommitId())
	if err != nil {
		t.Fatalf("RootTreeForCommit: %v", err)
	}
	secretEntry, err := mem.Repository.GetEntryAtTree(context.Background(), rootTreeID, "/manorg/other/secret.txt")
	if err != nil {
		t.Fatalf("GetEntryAtTree(secret): %v", err)
	}
	forbidBody, _ := json.Marshal(archiveBlobsRequest{Hashes: []string{secretEntry.ContentHash}})
	forbidReq := httptest.NewRequest(http.MethodPost, "/automation-archive/blobs", bytes.NewReader(forbidBody))
	forbidReq.Header.Set("Authorization", "Bearer "+started.GetRunToken())
	forbidRec := httptest.NewRecorder()
	runSvc.ServeArchiveHTTP(forbidRec, forbidReq)
	if forbidRec.Code != http.StatusForbidden {
		t.Fatalf("out-of-scope blob status = %d, want 403 (body=%s)", forbidRec.Code, forbidRec.Body.String())
	}
}

type oversizedArchiveRepo struct {
	storage.RepositoryStore
	entries []storage.TreeEntry
}

func (r *oversizedArchiveRepo) ListTreeAtTree(_ context.Context, _, _ string) ([]storage.TreeEntry, error) {
	return r.entries, nil
}
