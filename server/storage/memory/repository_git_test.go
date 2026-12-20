package memory

import (
	"context"
	"errors"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestMemoryGitImportURLNormalizationAndMountListing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := New()
	homeRef := &corev1.SliceRef{Account: "acme", Slice: "home"}
	repoRef := &corev1.SliceRef{Account: "acme", Slice: "repo"}

	rec1, err := store.Repository.GetOrCreateGitImport(
		ctx,
		"user_alice",
		"HTTPS://GitHub.COM/acme/repo.git/",
		"/acme/repo",
		homeRef,
		"slice_acme_home",
		storage.DefaultTargetRef,
		"deep",
		10,
	)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport: %v", err)
	}
	if rec1.Source != "https://github.com/acme/repo" {
		t.Fatalf("stored Source = %q, want normalized URL", rec1.Source)
	}

	// Lookup with different casing / ".git" / trailing slash resolves the same row.
	got, err := store.Repository.GetGitImport(ctx, "https://github.com/acme/repo.git", "/acme/repo", "slice_acme_home", storage.DefaultTargetRef, "deep")
	if err != nil {
		t.Fatalf("GetGitImport normalized: %v", err)
	}
	if got.ID != rec1.ID {
		t.Fatalf("GetGitImport ID = %q, want %q", got.ID, rec1.ID)
	}

	// GetOrCreateGitImport with equivalent URL updates in place instead of duplicating.
	rec1Again, err := store.Repository.GetOrCreateGitImport(
		ctx,
		"user_alice",
		"https://github.com/acme/repo",
		"/acme/repo",
		homeRef,
		"slice_acme_home",
		storage.DefaultTargetRef,
		"deep",
		12,
	)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport again: %v", err)
	}
	if rec1Again.ID != rec1.ID || rec1Again.TotalCommits != 12 {
		t.Fatalf("expected same row with TotalCommits=12, got %+v", rec1Again)
	}

	// Simulate a legacy unnormalized row already present in storage.
	store.backend.mu.Lock()
	legacyID := "gimp_legacy"
	store.backend.imports[legacyID] = &storage.GitImportRecord{
		ID:               legacyID,
		SubjectID:        "user_alice",
		Source:           "https://github.com/acme/legacy.git",
		MountPath:        "/acme/legacy",
		AuthoringAccount: "acme",
		AuthoringSlice:   "repo",
		AuthoringSliceID: "slice_acme_repo",
		TargetRef:        storage.DefaultTargetRef,
		Mode:             "deep",
		Status:           "completed",
		TotalCommits:     5,
		ImportedCount:    5,
		LastGitCommitID:  "aaaa",
	}
	store.backend.importsByKey[gitImportKey("https://github.com/acme/legacy.git", "/acme/legacy", "slice_acme_repo", storage.DefaultTargetRef, "deep")] = legacyID
	store.backend.mu.Unlock()

	legacyResumed, err := store.Repository.GetOrCreateGitImport(
		ctx,
		"user_alice",
		"https://github.com/acme/legacy",
		"/acme/legacy",
		repoRef,
		"slice_acme_repo",
		storage.DefaultTargetRef,
		"deep",
		8,
	)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport legacy: %v", err)
	}
	if legacyResumed.ID != legacyID || legacyResumed.TotalCommits != 8 || legacyResumed.Status != "running" {
		t.Fatalf("legacy row should be resumed in place, got %+v", legacyResumed)
	}

	// Add a second row on /acme/repo with fewer commits and verify ListGitImportsByMount ordering.
	if err := store.Repository.RecordGitImportCommit(ctx, storage.GitImportedCommitRecord{
		ImportID:       rec1.ID,
		GitCommitID:    "1111",
		NativeCommitID: "sha256:n1",
		Message:        "c1",
		Position:       1,
	}); err != nil {
		t.Fatalf("RecordGitImportCommit: %v", err)
	}
	rec2, err := store.Repository.GetOrCreateGitImport(
		ctx,
		"user_alice",
		"https://github.com/acme/repo",
		"/acme/repo",
		repoRef,
		"slice_acme_repo",
		storage.DefaultTargetRef,
		storage.GitMirrorModeFollow,
		1,
	)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport follow: %v", err)
	}

	list, err := store.Repository.ListGitImportsByMount(ctx, "/acme/repo", storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("ListGitImportsByMount: %v", err)
	}
	if len(list) != 2 || list[0].ID != rec1.ID || list[1].ID != rec2.ID {
		t.Fatalf("ListGitImportsByMount = %+v, want [%s, %s]", list, rec1.ID, rec2.ID)
	}

	// ResumeGitImport updates status and rejects unknown IDs.
	resumed, err := store.Repository.ResumeGitImport(ctx, rec1.ID, 25)
	if err != nil {
		t.Fatalf("ResumeGitImport: %v", err)
	}
	if resumed.TotalCommits != 25 || resumed.Status != "running" {
		t.Fatalf("ResumeGitImport = %+v", resumed)
	}
	if _, err := store.Repository.ResumeGitImport(ctx, "gimp_missing", 5); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("ResumeGitImport(missing) err = %v, want ErrNotFound", err)
	}
}
