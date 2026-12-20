package service

import (
	"context"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestBeginGitImportResumesAcrossURLFormatsAndAuthoringSlices(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	homeRef := &corev1.SliceRef{Account: "acme", Slice: "home"}
	repoRef := &corev1.SliceRef{Account: "acme", Slice: "okou"}
	mem.PutSlice(repoRef, []string{"/acme/okou"}, "private")

	upload := func(slice *corev1.SliceRef, data string) (string, string) {
		t.Helper()
		b := []byte(data)
		res, err := handlers.Blob.UploadBlobs(ctx, &corev1.UploadBlobsRequest{
			Slice: slice,
			Blobs: []*corev1.UploadBlobsEntry{{
				ContentHash: objectid.RawContentHash(b),
				Data:        b,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return res.Blobs[0].BlobId, res.Blobs[0].ContentHash
	}

	blob1, hash1 := upload(homeRef, "v1\n")
	blob2, hash2 := upload(repoRef, "v2\n")

	// Initial import via acme/home with unnormalized ".git" URL.
	begin1, err := handlers.Repository.BeginGitImport(ctx, &corev1.BeginGitImportRequest{
		Source:         "HTTPS://GitHub.COM/okou-ai/okou.git/",
		MountPath:      "/acme/okou",
		AuthoringSlice: homeRef,
		Mode:           "deep",
		TotalCommits:   1,
		Resume:         true,
	})
	if err != nil {
		t.Fatalf("BeginGitImport 1: %v", err)
	}
	if begin1.HasExistingFiles || begin1.ExistingMountFileCount != 0 || begin1.ExistingSource != "" {
		t.Fatalf("expected clean mount provenance on first import, got %+v", begin1)
	}

	res1, err := handlers.Repository.ImportGitCommitBatch(ctx, &corev1.ImportGitCommitBatchRequest{
		ImportId:       begin1.ImportId,
		AuthoringSlice: homeRef,
		MountPath:      "/acme/okou",
		Commits: []*corev1.ImportGitCommitInput{{
			GitCommitId: "1111111111111111111111111111111111111111",
			Position:    1,
			Message:     "commit 1",
			Edits: []*corev1.FileEdit{{
				Op: "upsert", Path: "/acme/okou/a.txt", BlobId: blob1, ContentHash: hash1, Mode: 0o100644,
			}},
		}},
	})
	if err != nil {
		t.Fatalf("ImportGitCommitBatch 1: %v", err)
	}
	if _, err := handlers.Repository.CompleteGitImport(ctx, &corev1.CompleteGitImportRequest{
		ImportId:       begin1.ImportId,
		AuthoringSlice: homeRef,
		MountPath:      "/acme/okou",
		FinalCommitId:  res1.FinalCommitId,
	}); err != nil {
		t.Fatalf("CompleteGitImport 1: %v", err)
	}

	// Resume via a DIFFERENT authoring slice (acme/okou) and URL without ".git".
	begin2, err := handlers.Repository.BeginGitImport(ctx, &corev1.BeginGitImportRequest{
		Source:         "https://github.com/okou-ai/okou",
		MountPath:      "/acme/okou",
		AuthoringSlice: repoRef,
		Mode:           "deep",
		TotalCommits:   2,
		Resume:         true,
	})
	if err != nil {
		t.Fatalf("BeginGitImport 2: %v", err)
	}
	if begin2.ImportId != begin1.ImportId {
		t.Fatalf("expected cross-slice resume to reuse import_id %q, got %q", begin1.ImportId, begin2.ImportId)
	}
	if len(begin2.CompletedCommits) != 1 || begin2.CompletedCommits[0].GitCommitId != "1111111111111111111111111111111111111111" {
		t.Fatalf("unexpected CompletedCommits: %+v", begin2.CompletedCommits)
	}
	if begin2.ExistingSource != "https://github.com/okou-ai/okou" {
		t.Fatalf("ExistingSource = %q, want normalized URL", begin2.ExistingSource)
	}
	if begin2.LastGitCommitId != "1111111111111111111111111111111111111111" {
		t.Fatalf("LastGitCommitId = %q", begin2.LastGitCommitId)
	}
	if !begin2.HasExistingFiles || begin2.ExistingMountFileCount != 1 {
		t.Fatalf("expected HasExistingFiles=true count=1, got %v %d", begin2.HasExistingFiles, begin2.ExistingMountFileCount)
	}
	if begin2.ExistingAuthoringSlice.GetAccount() != "acme" || begin2.ExistingAuthoringSlice.GetSlice() != "home" {
		t.Fatalf("ExistingAuthoringSlice = %+v, want acme/home", begin2.ExistingAuthoringSlice)
	}
	if begin2.ExistingMode != "deep" {
		t.Fatalf("ExistingMode = %q, want deep", begin2.ExistingMode)
	}

	// Batch and Complete under the new authoring slice acme/okou must succeed
	// using the resumed import_id.
	res2, err := handlers.Repository.ImportGitCommitBatch(ctx, &corev1.ImportGitCommitBatchRequest{
		ImportId:       begin2.ImportId,
		AuthoringSlice: repoRef,
		MountPath:      "/acme/okou",
		Commits: []*corev1.ImportGitCommitInput{{
			GitCommitId: "2222222222222222222222222222222222222222",
			Position:    2,
			Message:     "commit 2",
			Edits: []*corev1.FileEdit{{
				Op: "upsert", Path: "/acme/okou/a.txt", BlobId: blob2, ContentHash: hash2, Mode: 0o100644,
			}},
		}},
	})
	if err != nil {
		t.Fatalf("ImportGitCommitBatch 2 (cross-slice): %v", err)
	}
	if _, err := handlers.Repository.CompleteGitImport(ctx, &corev1.CompleteGitImportRequest{
		ImportId:       begin2.ImportId,
		AuthoringSlice: repoRef,
		MountPath:      "/acme/okou",
		FinalCommitId:  res2.FinalCommitId,
	}); err != nil {
		t.Fatalf("CompleteGitImport 2 (cross-slice): %v", err)
	}

	// Verify no duplicate git_imports rows were created.
	rows, err := mem.Repository.ListGitImportsByMount(ctx, "/acme/okou", storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ImportedCount != 2 {
		t.Fatalf("expected 1 consolidated git_imports row with ImportedCount=2, got %+v", rows)
	}

	// Attempting a different source URL on the occupied mount must NOT return
	// the original repo's commits, while still surfacing existing provenance.
	mismatch, err := handlers.Repository.BeginGitImport(ctx, &corev1.BeginGitImportRequest{
		Source:         "https://github.com/other/different-repo",
		MountPath:      "/acme/okou",
		AuthoringSlice: repoRef,
		Mode:           "deep",
		Resume:         false,
	})
	if err != nil {
		t.Fatalf("BeginGitImport mismatch: %v", err)
	}
	if len(mismatch.CompletedCommits) != 0 {
		t.Fatalf("expected 0 completed commits on resume=false mismatch, got %+v", mismatch.CompletedCommits)
	}
	if mismatch.ExistingSource != "https://github.com/okou-ai/okou" || mismatch.LastGitCommitId != "2222222222222222222222222222222222222222" || !mismatch.HasExistingFiles {
		t.Fatalf("expected existing provenance on mismatch, got %+v", mismatch)
	}
}

func TestBeginGitImportRecognizesHistoryFromFollowMirrorAndDifferentModes(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	repoRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(repoRef, []string{"/acme/app"}, "private")

	upload := func(data string) (string, string) {
		t.Helper()
		b := []byte(data)
		res, err := handlers.Blob.UploadBlobs(ctx, &corev1.UploadBlobsRequest{
			Slice: repoRef,
			Blobs: []*corev1.UploadBlobsEntry{{
				ContentHash: objectid.RawContentHash(b),
				Data:        b,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return res.Blobs[0].BlobId, res.Blobs[0].ContentHash
	}

	blob1, hash1 := upload("one\n")
	blob2, hash2 := upload("two\n")

	// 1. Initial deep import of commit 1.
	begin1, err := handlers.Repository.BeginGitImport(ctx, &corev1.BeginGitImportRequest{
		Source:         "https://github.com/acme/app.git",
		MountPath:      "/acme/app",
		AuthoringSlice: repoRef,
		Mode:           "deep",
		TotalCommits:   1,
		Resume:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	batch1, err := handlers.Repository.ImportGitCommitBatch(ctx, &corev1.ImportGitCommitBatchRequest{
		ImportId:       begin1.ImportId,
		AuthoringSlice: repoRef,
		MountPath:      "/acme/app",
		Commits: []*corev1.ImportGitCommitInput{{
			GitCommitId: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Position:    1,
			Message:     "c1",
			Edits: []*corev1.FileEdit{{
				Op: "upsert", Path: "/acme/app/f.txt", BlobId: blob1, ContentHash: hash1, Mode: 0o100644,
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Repository.CompleteGitImport(ctx, &corev1.CompleteGitImportRequest{
		ImportId:       begin1.ImportId,
		AuthoringSlice: repoRef,
		MountPath:      "/acme/app",
		FinalCommitId:  batch1.FinalCommitId,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Simulate a follow-mirror batch publishing commit 2 under mode="follow".
	sliceObj, err := mem.Slices.Resolve(ctx, repoRef)
	if err != nil {
		t.Fatal(err)
	}
	followRec, err := mem.Repository.GetOrCreateGitImport(ctx, "user_alice", "https://github.com/acme/app", "/acme/app", repoRef, sliceObj.Id, storage.DefaultTargetRef, storage.GitMirrorModeFollow, 1)
	if err != nil {
		t.Fatal(err)
	}
	followPublished, err := mem.Changesets.PublishGitImportBatch(ctx, storage.GitImportBatchInput{
		ImportID:  followRec.ID,
		SubjectID: "user_alice",
		SliceID:   sliceObj.Id,
		TargetRef: storage.DefaultTargetRef,
		Commits: []storage.GitImportCommitSpec{{
			GitCommitID:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			Position:     1,
			Title:        "c2 via follow",
			ChangedPaths: []string{"/acme/app/f.txt"},
			FileEdits: []*corev1.FileEdit{{
				Op: "upsert", Path: "/acme/app/f.txt", BlobId: blob2, ContentHash: hash2, Mode: 0o100644,
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 3. GetGitImportStatus should report primary deep mode/status AND the latest
	// tip SHA from follow/commit history.
	st, err := handlers.Repository.GetGitImportStatus(ctx, &corev1.GetGitImportStatusRequest{
		Slice: repoRef,
	})
	if err != nil {
		t.Fatalf("GetGitImportStatus: %v", err)
	}
	if !st.Found || st.Mode != "deep" || st.Status != "completed" {
		t.Fatalf("unexpected status mode/state: %+v", st)
	}
	if st.LastGitCommitId != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
		t.Fatalf("LastGitCommitId = %q, want bbb...", st.LastGitCommitId)
	}
	if st.FinalNativeCommitId != followPublished[0].NativeCommitID {
		t.Fatalf("FinalNativeCommitId = %q, want %q", st.FinalNativeCommitId, followPublished[0].NativeCommitID)
	}
	if !st.HasExistingFiles {
		t.Fatalf("expected HasExistingFiles=true")
	}

	// 4. Resuming a deep import recognizes BOTH commit 1 (deep) AND commit 2 (follow).
	begin2, err := handlers.Repository.BeginGitImport(ctx, &corev1.BeginGitImportRequest{
		Source:         "https://github.com/acme/app",
		MountPath:      "/acme/app",
		AuthoringSlice: repoRef,
		Mode:           "deep",
		TotalCommits:   2,
		Resume:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if begin2.ImportId != begin1.ImportId {
		t.Fatalf("expected deep import_id %q to be reused, got %q", begin1.ImportId, begin2.ImportId)
	}
	seen := map[string]bool{}
	for _, c := range begin2.CompletedCommits {
		seen[c.GitCommitId] = true
	}
	if !seen["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"] || !seen["bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"] {
		t.Fatalf("expected both deep and follow commits in CompletedCommits, got %+v", begin2.CompletedCommits)
	}
	if begin2.FinalCommitId != followPublished[0].NativeCommitID {
		t.Fatalf("FinalCommitId = %q, want follow native commit %q", begin2.FinalCommitId, followPublished[0].NativeCommitID)
	}
}

func TestGetGitImportStatusReadOnlyFallbackAndAuthz(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := authctx.WithSubjectID(context.Background(), "user_alice")
	bob := authctx.WithSubjectID(context.Background(), "user_bob")
	anon := context.Background()

	privRef := &corev1.SliceRef{Account: "acme", Slice: "secret"}
	pubRef := &corev1.SliceRef{Account: "acme", Slice: "public-repo"}
	mem.PutSlice(privRef, []string{"/acme/secret"}, "private")
	mem.PutSlice(pubRef, []string{"/acme/public-repo"}, "public")

	// Empty request fails with InvalidArgument.
	if _, err := handlers.Repository.GetGitImportStatus(alice, &corev1.GetGitImportStatusRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty GetGitImportStatus err = %v, want InvalidArgument", err)
	}

	// Read-only check on empty mount: Found=false, HasExistingFiles=false, and
	// NEVER inserts any git_imports rows.
	emptySt, err := handlers.Repository.GetGitImportStatus(alice, &corev1.GetGitImportStatusRequest{
		Slice: privRef,
	})
	if err != nil {
		t.Fatalf("GetGitImportStatus empty: %v", err)
	}
	if emptySt.Found || emptySt.HasExistingFiles || emptySt.MountPath != "/acme/secret" {
		t.Fatalf("unexpected empty status: %+v", emptySt)
	}
	rows, err := mem.Repository.ListGitImportsByMount(alice, "/acme/secret", storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("GetGitImportStatus mutated git_imports: %+v", rows)
	}

	// Authz: anonymous and non-member cannot read private slice or mount path.
	if _, err := handlers.Repository.GetGitImportStatus(anon, &corev1.GetGitImportStatusRequest{Slice: privRef}); status.Code(err) != codes.Unauthenticated && status.Code(err) != codes.PermissionDenied {
		t.Fatalf("anon private slice err = %v, want Unauthenticated/PermissionDenied", err)
	}
	if _, err := handlers.Repository.GetGitImportStatus(bob, &corev1.GetGitImportStatusRequest{Slice: privRef}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("bob private slice err = %v, want PermissionDenied", err)
	}
	if _, err := handlers.Repository.GetGitImportStatus(bob, &corev1.GetGitImportStatusRequest{MountPath: "/acme/secret"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("bob private mount err = %v, want PermissionDenied", err)
	}
	// Mount path outside slice is rejected with PermissionDenied.
	if _, err := handlers.Repository.GetGitImportStatus(alice, &corev1.GetGitImportStatusRequest{
		Slice:     privRef,
		MountPath: "/acme/public-repo",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outside slice mount err = %v, want PermissionDenied", err)
	}

	// Public slice is readable anonymously.
	pubSt, err := handlers.Repository.GetGitImportStatus(anon, &corev1.GetGitImportStatusRequest{Slice: pubRef})
	if err != nil {
		t.Fatalf("anon public slice GetGitImportStatus: %v", err)
	}
	if pubSt.Found || pubSt.MountPath != "/acme/public-repo" {
		t.Fatalf("unexpected public empty status: %+v", pubSt)
	}

	// History fallback: publish a commit touching /acme/public-repo whose
	// git_import_commits record exists under a parent mount (/acme) so there is
	// NO git_imports row anchored at mount_path="/acme/public-repo".
	b := []byte("hello\n")
	up, err := handlers.Blob.UploadBlobs(alice, &corev1.UploadBlobsRequest{
		Slice: pubRef,
		Blobs: []*corev1.UploadBlobsEntry{{
			ContentHash: objectid.RawContentHash(b),
			Data:        b,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	homeRef := &corev1.SliceRef{Account: "acme", Slice: "home"}
	homeSlice, err := mem.Slices.Resolve(alice, homeRef)
	if err != nil {
		t.Fatal(err)
	}
	parentImp, err := mem.Repository.GetOrCreateGitImport(alice, "user_alice", "https://github.com/acme/monorepo.git", "/acme", homeRef, homeSlice.Id, storage.DefaultTargetRef, "deep", 1)
	if err != nil {
		t.Fatal(err)
	}
	pubCommits, err := mem.Changesets.PublishGitImportBatch(alice, storage.GitImportBatchInput{
		ImportID:  parentImp.ID,
		SubjectID: "user_alice",
		SliceID:   homeSlice.Id,
		TargetRef: storage.DefaultTargetRef,
		Commits: []storage.GitImportCommitSpec{{
			GitCommitID:  "cccccccccccccccccccccccccccccccccccccccc",
			Position:     1,
			Title:        "history fallback commit",
			ChangedPaths: []string{"/acme/public-repo/readme.md"},
			FileEdits: []*corev1.FileEdit{{
				Op: "upsert", Path: "/acme/public-repo/readme.md", BlobId: up.Blobs[0].BlobId, ContentHash: up.Blobs[0].ContentHash, Mode: 0o100644,
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	fallbackSt, err := handlers.Repository.GetGitImportStatus(alice, &corev1.GetGitImportStatusRequest{
		MountPath: "/acme/public-repo",
	})
	if err != nil {
		t.Fatalf("GetGitImportStatus fallback: %v", err)
	}
	if !fallbackSt.Found {
		t.Fatalf("expected Found=true from commit history fallback, got %+v", fallbackSt)
	}
	if fallbackSt.LastGitCommitId != "cccccccccccccccccccccccccccccccccccccccc" {
		t.Fatalf("LastGitCommitId = %q, want ccc...", fallbackSt.LastGitCommitId)
	}
	if fallbackSt.FinalNativeCommitId != pubCommits[0].NativeCommitID {
		t.Fatalf("FinalNativeCommitId = %q, want %q", fallbackSt.FinalNativeCommitId, pubCommits[0].NativeCommitID)
	}
	if !fallbackSt.HasExistingFiles {
		t.Fatalf("expected HasExistingFiles=true")
	}
	if fallbackSt.Source != "https://github.com/acme/monorepo" {
		t.Fatalf("Source = %q, want normalized parent import source", fallbackSt.Source)
	}
	// Confirm still zero git_imports rows created for /acme/public-repo.
	subRows, err := mem.Repository.ListGitImportsByMount(alice, "/acme/public-repo", storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	if len(subRows) != 0 {
		t.Fatalf("expected GetGitImportStatus not to create git_imports rows, got %+v", subRows)
	}
}
