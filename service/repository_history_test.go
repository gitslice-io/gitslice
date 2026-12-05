package service

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type spyBoundedEntityRepo struct {
	storage.RepositoryStore
	unboundedCalls int
	limitedCalls   int
	lastLimit      int
	byPathCalls    int
	byEntityCalls  int
	byEitherCalls  int
}

func (r *spyBoundedEntityRepo) CurrentPathEntitiesByPrefixes(ctx context.Context, refName string, prefixes []string) ([]storage.CurrentPathEntity, error) {
	r.unboundedCalls++
	return r.RepositoryStore.CurrentPathEntitiesByPrefixes(ctx, refName, prefixes)
}

func (r *spyBoundedEntityRepo) CurrentPathEntitiesByPrefixesLimited(ctx context.Context, refName string, prefixes []string, limit int) ([]storage.CurrentPathEntity, error) {
	r.limitedCalls++
	r.lastLimit = limit
	return r.RepositoryStore.CurrentPathEntitiesByPrefixesLimited(ctx, refName, prefixes, limit)
}

func (r *spyBoundedEntityRepo) ListCommitPageByPathPrefixes(ctx context.Context, refName string, prefixes []string, limit int, pageToken string) (*storage.CommitListPage, error) {
	r.byPathCalls++
	return r.RepositoryStore.ListCommitPageByPathPrefixes(ctx, refName, prefixes, limit, pageToken)
}

func (r *spyBoundedEntityRepo) ListCommitPageByEntityRefs(ctx context.Context, refName string, refs []storage.HistoryEntityRef, limit int, pageToken string) (*storage.CommitListPage, error) {
	r.byEntityCalls++
	return r.RepositoryStore.ListCommitPageByEntityRefs(ctx, refName, refs, limit, pageToken)
}

func (r *spyBoundedEntityRepo) ListCommitPageByEntityRefsOrPathPrefixes(ctx context.Context, refName string, refs []storage.HistoryEntityRef, prefixes []string, limit int, pageToken string) (*storage.CommitListPage, error) {
	r.byEitherCalls++
	return r.RepositoryStore.ListCommitPageByEntityRefsOrPathPrefixes(ctx, refName, refs, prefixes, limit, pageToken)
}

func TestHistoryEntityRefsForPathPrefixesBounded(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	spy := &spyBoundedEntityRepo{RepositoryStore: mem.Repository}
	handlers.Repository.Repository = spy
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	data := []byte("hello\n")
	hash := objectid.RawContentHash(data)
	blobID := objectid.BlobID(data)
	mem.PutObject(objectstore.BlobKey(hash), data)

	var files []storage.FileEntry
	var changed []string
	// Small folder: 3 files (<= 256)
	for i := 0; i < 3; i++ {
		p := fmt.Sprintf("/acme/small/f_%03d.txt", i)
		files = append(files, storage.FileEntry{Path: p, BlobID: blobID, ContentHash: hash, Mode: 0o100644, Size: int64(len(data))})
		changed = append(changed, p)
	}
	// Boundary folder: exactly 256 files (== 256)
	for i := 0; i < 256; i++ {
		p := fmt.Sprintf("/acme/exact256/f_%03d.txt", i)
		files = append(files, storage.FileEntry{Path: p, BlobID: blobID, ContentHash: hash, Mode: 0o100644, Size: int64(len(data))})
		changed = append(changed, p)
	}
	// Large folder: 257 files (> 256)
	for i := 0; i < 257; i++ {
		p := fmt.Sprintf("/acme/large/f_%03d.txt", i)
		files = append(files, storage.FileEntry{Path: p, BlobID: blobID, ContentHash: hash, Mode: 0o100644, Size: int64(len(data))})
		changed = append(changed, p)
	}
	mem.PutCommitWithFiles("commit_many_files", files, changed)

	// 1. Small folder (<= 256) gets full entity move-tracking via bounded query (limit 257).
	refs, includePrefixes, err := handlers.Repository.historyEntityRefsForPathPrefixes(ctx, storage.DefaultTargetRef, "/acme/small", []string{"/acme/small"})
	if err != nil {
		t.Fatalf("small folder: %v", err)
	}
	if spy.unboundedCalls != 0 {
		t.Fatalf("unbounded CurrentPathEntitiesByPrefixes calls = %d, want 0", spy.unboundedCalls)
	}
	if spy.lastLimit != maxHistoryMoveTrackEntities+1 {
		t.Fatalf("limit = %d, want %d", spy.lastLimit, maxHistoryMoveTrackEntities+1)
	}
	if len(refs) < 3 || !includePrefixes {
		t.Fatalf("small folder refs=%d includePrefixes=%v, want >=3 and true", len(refs), includePrefixes)
	}

	// 2. Boundary folder (exactly 256 files) still gets move-tracking.
	refs, includePrefixes, err = handlers.Repository.historyEntityRefsForPathPrefixes(ctx, storage.DefaultTargetRef, "/acme/exact256", []string{"/acme/exact256"})
	if err != nil {
		t.Fatalf("exact256 folder: %v", err)
	}
	if len(refs) < 256 || !includePrefixes {
		t.Fatalf("exact256 folder refs=%d includePrefixes=%v, want >=256 and true", len(refs), includePrefixes)
	}

	// 3. Large folder (> 256 files) returns nil, false, nil and ListCommits uses ListCommitPageByPathPrefixes directly.
	refs, includePrefixes, err = handlers.Repository.historyEntityRefsForPathPrefixes(ctx, storage.DefaultTargetRef, "/acme/large", []string{"/acme/large"})
	if err != nil {
		t.Fatalf("large folder: %v", err)
	}
	if refs != nil || includePrefixes {
		t.Fatalf("large folder = (len=%d, includePrefixes=%v), want (nil, false)", len(refs), includePrefixes)
	}

	spy.byPathCalls, spy.byEntityCalls, spy.byEitherCalls = 0, 0, 0
	resp, err := handlers.Repository.ListCommits(ctx, &corev1.ListCommitsRequest{
		Path:  "/acme/large",
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListCommits(/acme/large): %v", err)
	}
	if spy.byPathCalls != 1 || spy.byEntityCalls != 0 || spy.byEitherCalls != 0 {
		t.Fatalf("ListCommits(/acme/large) calls: byPath=%d byEntity=%d byEither=%d, want 1/0/0", spy.byPathCalls, spy.byEntityCalls, spy.byEitherCalls)
	}
	if len(resp.Commits) != 1 || resp.Commits[0].Id != "commit_many_files" {
		t.Fatalf("ListCommits(/acme/large) = %+v, want [commit_many_files]", resp.Commits)
	}

	// 4. Exact file inside the large folder still gets full move-tracking.
	refs, includePrefixes, err = handlers.Repository.historyEntityRefsForPathPrefixes(ctx, storage.DefaultTargetRef, "/acme/large/f_001.txt", []string{"/acme/large/f_001.txt"})
	if err != nil {
		t.Fatalf("exact file in large folder: %v", err)
	}
	if len(refs) == 0 || includePrefixes {
		t.Fatalf("exact file refs=%d includePrefixes=%v, want >0 and false", len(refs), includePrefixes)
	}
	if spy.unboundedCalls != 0 {
		t.Fatalf("unbounded CurrentPathEntitiesByPrefixes calls = %d, want 0", spy.unboundedCalls)
	}
}

func TestListCommitsMultiPageWithIdenticalTimestamps(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	baseTime := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	olderTime := baseTime.Add(-time.Minute)
	newerTime := baseTime.Add(time.Minute)

	seeded := []struct {
		id string
		at time.Time
	}{
		{id: "c_old", at: olderTime},
		{id: "c_tie_1", at: baseTime},
		{id: "c_tie_2", at: baseTime},
		{id: "c_tie_3", at: baseTime},
		{id: "c_tie_4", at: baseTime},
		{id: "c_new", at: newerTime},
	}
	for _, c := range seeded {
		mem.PutCommitWithFiles(c.id, nil, []string{"/acme/paginated/a.txt"})
		mem.SetCommitCreatedAt(c.id, c.at)
	}

	want := []string{"c_new", "c_tie_4", "c_tie_3", "c_tie_2", "c_tie_1", "c_old"}
	for _, limit := range []int32{1, 2, 3} {
		var got []string
		token := ""
		for page := 0; page < 10; page++ {
			resp, err := handlers.Repository.ListCommits(ctx, &corev1.ListCommitsRequest{
				Path:      "/acme/paginated",
				Limit:     limit,
				PageToken: token,
			})
			if err != nil {
				t.Fatalf("limit=%d page=%d: %v", limit, page, err)
			}
			for _, c := range resp.Commits {
				got = append(got, c.Id)
			}
			if resp.NextPageToken == "" {
				break
			}
			token = resp.NextPageToken
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ListCommits limit=%d got=%v want=%v", limit, got, want)
		}
	}
}
