package service

import (
	"context"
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
	entries, err := runSvc.collectArchiveEntries(context.Background(), rootTreeID, "exclorg", []string{"/exclorg/app"}, excludes)
	if err != nil {
		t.Fatalf("collectArchiveEntries: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Path, "/big/") {
			t.Fatalf("collectArchiveEntries returned excluded entry %q", e.Path)
		}
	}

	// Verify pathExcluded matches nested paths and skips siblings with shared prefix.
	if !pathExcluded("/exclorg/app/big/snapshot.json", []string{"/exclorg/app/big"}) {
		t.Fatal("expected nested excluded path to match")
	}
	if pathExcluded("/exclorg/app/bigger/keep.txt", []string{"/exclorg/app/big"}) {
		t.Fatal("sibling prefix /exclorg/app/bigger must not match /exclorg/app/big")
	}

	// Verify exclude path outside account is rejected.
	if _, err := checkoutExcludes("exclorg", "/exclorg/app", &automations.BashAction{
		Checkout: automations.BashCheckoutFolder,
		Exclude:  []string{"/otherorg/secret"},
	}); err == nil || !strings.Contains(err.Error(), "outside account") {
		t.Fatalf("checkoutExcludes(outside account) = %v, want error", err)
	}

	// Verify collectArchiveEntries enforces cap when huge entry is NOT excluded, and skips it when excluded.
	bigRepo := &oversizedArchiveRepo{
		RepositoryStore: mem.Repository,
		entries: []storage.TreeEntry{
			{Path: "/exclorg/app/small.txt", Kind: "blob", ContentHash: "sha256:1", Size: 10},
			{Path: "/exclorg/app/big/huge.bin", Kind: "blob", ContentHash: "sha256:2", Size: maxAutomationArchiveBytes + 1},
		},
	}
	cappedSvc := &AutomationRunService{Repository: bigRepo}
	if _, err := cappedSvc.collectArchiveEntries(context.Background(), "tree1", "exclorg", []string{"/exclorg/app"}, nil); err == nil {
		t.Fatal("expected oversized unexcluded archive to fail with ResourceExhausted")
	}
	got, err := cappedSvc.collectArchiveEntries(context.Background(), "tree1", "exclorg", []string{"/exclorg/app"}, []string{"/exclorg/app/big"})
	if err != nil {
		t.Fatalf("expected oversized excluded archive to succeed, got %v", err)
	}
	if len(got) != 1 || got[0].Path != "/exclorg/app/small.txt" {
		t.Fatalf("collectArchiveEntries(excluded) = %+v, want only small.txt", got)
	}
}

type oversizedArchiveRepo struct {
	storage.RepositoryStore
	entries []storage.TreeEntry
}

func (r *oversizedArchiveRepo) ListTreeAtTree(_ context.Context, _, _ string) ([]storage.TreeEntry, error) {
	return r.entries, nil
}
