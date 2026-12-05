package service

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type countingWalkRepo struct {
	storage.RepositoryStore
	listTreeCalls atomic.Int64
	walkTreeCalls atomic.Int64
	mu            sync.Mutex
	afterPaths    []string
}

func (r *countingWalkRepo) ListTreeAtTree(ctx context.Context, rootTreeID, p string) ([]storage.TreeEntry, error) {
	r.listTreeCalls.Add(1)
	return r.RepositoryStore.ListTreeAtTree(ctx, rootTreeID, p)
}

func (r *countingWalkRepo) WalkTreeAtTree(ctx context.Context, rootTreeID, prefix, afterPath string, visit func(storage.TreeEntry) (bool, error)) error {
	r.walkTreeCalls.Add(1)
	r.mu.Lock()
	r.afterPaths = append(r.afterPaths, afterPath)
	r.mu.Unlock()
	return r.RepositoryStore.WalkTreeAtTree(ctx, rootTreeID, prefix, afterPath, visit)
}

type countingAuthStore struct {
	storage.AuthStore
	accountRoleCalls atomic.Int64
	listSlugsCalls   atomic.Int64
}

func (a *countingAuthStore) AccountRole(ctx context.Context, subjectID, accountSlug string) (string, error) {
	a.accountRoleCalls.Add(1)
	return a.AuthStore.AccountRole(ctx, subjectID, accountSlug)
}

func (a *countingAuthStore) ListSubjectAccountSlugs(ctx context.Context, subjectID string) ([]string, error) {
	a.listSlugsCalls.Add(1)
	return a.AuthStore.ListSubjectAccountSlugs(ctx, subjectID)
}

type countingObjectStore struct {
	ObjectStore
	gets atomic.Int64
}

func (c *countingObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	c.gets.Add(1)
	return c.ObjectStore.Get(ctx, key, offset, length)
}

func TestCheckoutStreamingSingleAndMultiPrefix(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	countingRepo := &countingWalkRepo{RepositoryStore: mem.Repository}
	handlers.Repository.Repository = countingRepo

	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	putFile := func(p, body string) storage.FileEntry {
		data := []byte(body)
		hash := objectid.RawContentHash(data)
		mem.PutObject(objectstore.BlobKey(hash), data)
		return storage.FileEntry{
			Path:        p,
			BlobID:      objectid.BlobID(data),
			ContentHash: hash,
			Mode:        0o100644,
			Size:        int64(len(data)),
		}
	}

	// Build > 1000 entries under /acme/single plus special-ASCII multi-prefix subtrees.
	var files []storage.FileEntry
	for i := 0; i < 1050; i++ {
		files = append(files, putFile(fmt.Sprintf("/acme/single/f_%04d.txt", i), fmt.Sprintf("body %d\n", i)))
	}
	files = append(files,
		putFile("/acme/foo/a.go", "package foo\n"),
		putFile("/acme/foo/sub/b.go", "package sub\n"),
		putFile("/acme/foo-bar/c.go", "package foobar\n"),
		putFile("/acme/baz/d.go", "package baz\n"),
		putFile("/acme/outside/e.go", "package outside\n"),
	)
	mem.PutCommitWithFiles("c_stream", files, nil)

	// 1. Single-prefix checkout streams in 1000-entry chunks using WalkTreeAtTree (never ListTreeAtTree).
	singleRef := &corev1.SliceRef{Account: "acme", Slice: "single"}
	mem.PutSlice(singleRef, []string{"/acme/single"}, "private")
	stream := &checkoutStream{ctx: ctx}
	if err := handlers.Repository.Checkout(&corev1.CheckoutRequest{
		Slice:          singleRef,
		CommitId:       "c_stream",
		IncludeContent: false,
	}, stream); err != nil {
		t.Fatalf("single Checkout: %v", err)
	}
	if countingRepo.listTreeCalls.Load() != 0 {
		t.Fatalf("Checkout called ListTreeAtTree %d times, want 0", countingRepo.listTreeCalls.Load())
	}
	if countingRepo.walkTreeCalls.Load() != 1 {
		t.Fatalf("single-prefix Checkout called WalkTreeAtTree %d times, want 1", countingRepo.walkTreeCalls.Load())
	}
	var gotSingle []string
	entryMsgs := 0
	for _, msg := range stream.msgs[1:] {
		if entries := msg.GetEntries().GetEntries(); len(entries) > 0 {
			entryMsgs++
			if len(entries) > checkoutEntriesPerMessage {
				t.Fatalf("chunk had %d entries, want <= %d", len(entries), checkoutEntriesPerMessage)
			}
			for _, e := range entries {
				gotSingle = append(gotSingle, e.GetPath())
			}
		}
	}
	if entryMsgs != 2 || len(gotSingle) != 1050 {
		t.Fatalf("single checkout msgs=%d entries=%d, want 2 msgs / 1050 entries", entryMsgs, len(gotSingle))
	}
	if !sort.StringsAreSorted(gotSingle) {
		t.Fatal("single-prefix Checkout entries not sorted")
	}

	// 2. Multi-prefix checkout with nested + disjoint prefixes prunes nested prefix
	// and merges remaining prefixes in canonical sorted order with zero duplicates.
	multiRef := &corev1.SliceRef{Account: "acme", Slice: "multi"}
	mem.PutSlice(multiRef, []string{"/acme/foo/sub", "/acme/foo", "/acme/foo-bar", "/acme/baz"}, "private")
	countingRepo.walkTreeCalls.Store(0)
	multiStream := &checkoutStream{ctx: ctx}
	if err := handlers.Repository.Checkout(&corev1.CheckoutRequest{
		Slice:          multiRef,
		CommitId:       "c_stream",
		IncludeContent: true,
	}, multiStream); err != nil {
		t.Fatalf("multi Checkout: %v", err)
	}
	if countingRepo.listTreeCalls.Load() != 0 {
		t.Fatalf("multi Checkout called ListTreeAtTree %d times, want 0", countingRepo.listTreeCalls.Load())
	}
	// /acme/foo/sub is pruned because /acme/foo contains it -> 3 disjoint prefixes walked.
	if got := countingRepo.walkTreeCalls.Load(); got != 3 {
		t.Fatalf("multi Checkout walked %d prefixes, want 3 (nested /acme/foo/sub pruned)", got)
	}
	var gotMulti []string
	contents := map[string]string{}
	for _, msg := range multiStream.msgs[1:] {
		for _, e := range msg.GetEntries().GetEntries() {
			gotMulti = append(gotMulti, e.GetPath())
		}
		for _, c := range msg.GetContents().GetContents() {
			contents[c.GetContentHash()] = string(c.GetData())
		}
	}
	wantMulti := []string{
		"/acme/baz/d.go",
		"/acme/foo-bar/c.go",
		"/acme/foo/a.go",
		"/acme/foo/sub",
		"/acme/foo/sub/b.go",
	}
	if !reflect.DeepEqual(gotMulti, wantMulti) {
		t.Fatalf("multi Checkout paths = %v, want %v", gotMulti, wantMulti)
	}
	if len(contents) != 4 {
		t.Fatalf("multi Checkout content blobs = %d, want 4", len(contents))
	}
}

func TestListDirectoryRecursiveUsesKeysetWalkTree(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	countingRepo := &countingWalkRepo{RepositoryStore: mem.Repository}
	handlers.Repository.Repository = countingRepo

	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem.PutCommitWithFiles("c_list", []storage.FileEntry{
		{Path: "/acme/p/a.go", BlobID: "b1", ContentHash: "sha256:1", Mode: 0o100644, Size: 1},
		{Path: "/acme/p/dir/b.go", BlobID: "b2", ContentHash: "sha256:2", Mode: 0o100644, Size: 1},
		{Path: "/acme/p/dir-2/c.go", BlobID: "b3", ContentHash: "sha256:3", Mode: 0o100644, Size: 1},
		{Path: "/acme/p/z.go", BlobID: "b4", ContentHash: "sha256:4", Mode: 0o100644, Size: 1},
	}, nil)

	var all []string
	cursor := ""
	pages := 0
	for {
		pages++
		res, err := handlers.Repository.ListDirectory(ctx, &corev1.ListDirectoryRequest{
			CommitId:  "c_list",
			Path:      "/acme/p",
			Recursive: true,
			PageSize:  2,
			Cursor:    cursor,
		})
		if err != nil {
			t.Fatalf("ListDirectory page %d: %v", pages, err)
		}
		if !res.GetRecursive() {
			t.Fatal("expected Recursive=true")
		}
		for _, e := range res.GetEntries() {
			all = append(all, e.GetPath())
		}
		if res.GetNextCursor() == "" {
			break
		}
		cursor = res.GetNextCursor()
	}

	if countingRepo.listTreeCalls.Load() != 0 {
		t.Fatalf("listTree called ListTreeAtTree %d times, want 0", countingRepo.listTreeCalls.Load())
	}
	if countingRepo.walkTreeCalls.Load() != int64(pages) {
		t.Fatalf("walkTreeCalls = %d, want %d", countingRepo.walkTreeCalls.Load(), pages)
	}
	want := []string{"/acme/p/a.go", "/acme/p/dir", "/acme/p/dir-2", "/acme/p/dir-2/c.go", "/acme/p/dir/b.go", "/acme/p/z.go"}
	if !reflect.DeepEqual(all, want) {
		t.Fatalf("paged recursive ListDirectory = %v, want %v", all, want)
	}
	if len(countingRepo.afterPaths) < 2 || countingRepo.afterPaths[0] != "" || countingRepo.afterPaths[1] != "/acme/p/dir" {
		t.Fatalf("unexpected keyset afterPaths: %v", countingRepo.afterPaths)
	}
}

func TestFilterReadableRootEntriesBatchedSingleAuthLookup(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	authCounter := &countingAuthStore{AuthStore: mem.Auth}
	handlers.Repository.Auth = authCounter

	mem.AddAccountRole("user_alice", "team_b", "reader")
	var files []storage.FileEntry
	for i := 0; i < 40; i++ {
		acct := fmt.Sprintf("tenant_%02d", i)
		files = append(files, storage.FileEntry{
			Path:        fmt.Sprintf("/%s/app/main.go", acct),
			BlobID:      "b",
			ContentHash: "sha256:x",
			Mode:        0o100644,
			Size:        1,
		})
	}
	files = append(files,
		storage.FileEntry{Path: "/acme/app/main.go", BlobID: "b", ContentHash: "sha256:x", Mode: 0o100644, Size: 1},
		storage.FileEntry{Path: "/team_b/app/main.go", BlobID: "b", ContentHash: "sha256:x", Mode: 0o100644, Size: 1},
	)
	mem.PutCommitWithFiles("c_root", files, nil)

	aliceCtx := authctx.WithSubjectID(context.Background(), "user_alice")
	res, err := handlers.Repository.ListDirectory(aliceCtx, &corev1.ListDirectoryRequest{
		CommitId: "c_root",
		Path:     "/",
	})
	if err != nil {
		t.Fatalf("ListDirectory(/): %v", err)
	}
	var names []string
	for _, e := range res.GetEntries() {
		names = append(names, e.GetName())
	}
	if !reflect.DeepEqual(names, []string{"acme", "team_b"}) {
		t.Fatalf("root entries = %v, want [acme team_b]", names)
	}
	if got := authCounter.listSlugsCalls.Load(); got != 1 {
		t.Fatalf("ListSubjectAccountSlugs calls = %d, want 1", got)
	}
	if got := authCounter.accountRoleCalls.Load(); got != 0 {
		t.Fatalf("AccountRole calls = %d, want 0 (must not issue N serial per-account queries)", got)
	}

	// Anonymous caller gets Unauthenticated when root has account directories.
	if _, err := handlers.Repository.ListDirectory(context.Background(), &corev1.ListDirectoryRequest{
		CommitId: "c_root",
		Path:     "/",
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("anonymous ListDirectory(/) err = %v, want Unauthenticated", err)
	}
}

func TestDiffLoadedChangesetPreIndexedAndBoundedBatchStop(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	objCounter := &countingObjectStore{ObjectStore: mem.Objects}
	handlers.Changeset.ObjectStore = objCounter

	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem.PutCommitWithFiles("c_base", []storage.FileEntry{
		{Path: "/acme/app/keep.txt", BlobID: "b0", ContentHash: "sha256:0", Mode: 0o100644, Size: 1},
	}, nil)

	// Create a patchset with 180 upserted files (3 batches of diffFileConcurrency=64).
	const totalFiles = 180
	edits := make([]*corev1.FileEdit, 0, totalFiles)
	changedPaths := make([]string, 0, totalFiles)
	for i := 0; i < totalFiles; i++ {
		p := fmt.Sprintf("/acme/app/file_%03d.txt", i)
		body := []byte(strings.Repeat(fmt.Sprintf("line-%03d\n", i), 20))
		hash := objectid.RawContentHash(body)
		mem.PutObject(objectstore.BlobKey(hash), body)
		edits = append(edits, &corev1.FileEdit{
			Op:          "upsert",
			Path:        p,
			BlobId:      objectid.BlobID(body),
			ContentHash: hash,
			Mode:        0o100644,
		})
		changedPaths = append(changedPaths, p)
	}
	cs := &corev1.Changeset{
		Id:                "cs_bounded",
		CurrentPatchsetId: "ps_1",
		Patchsets: []*corev1.Patchset{
			{
				Id:           "ps_1",
				Number:       1,
				BaseCommitId: "c_base",
				FileEdits:    edits,
				ChangedPaths: changedPaths,
			},
		},
	}

	// Small maxOutputBytes (2 KiB) must truncate inside batch 1 and NEVER fetch
	// blobs for batch 2 or batch 3 (<= diffFileConcurrency blob reads!).
	resp, err := handlers.Changeset.diffLoadedChangeset(ctx, cs, "", "ps_1", nil, "", 2048, false)
	if err != nil {
		t.Fatalf("diffLoadedChangeset: %v", err)
	}
	if !strings.Contains(resp.GetDiff(), "diff output truncated") {
		t.Fatalf("expected truncation marker in diff output, got len=%d", len(resp.GetDiff()))
	}
	if gets := objCounter.gets.Load(); gets > diffFileConcurrency {
		t.Fatalf("bounded diff fetched %d blobs across %d files, want <= %d (must stop after first batch)", gets, totalFiles, diffFileConcurrency)
	}

	// Verify StatsOnly with pre-indexed edits covers all 180 files accurately.
	statsResp, err := handlers.Changeset.diffLoadedChangeset(ctx, cs, "", "ps_1", nil, "", maxDiffOutputBytes, true)
	if err != nil {
		t.Fatalf("diffLoadedChangeset(statsOnly): %v", err)
	}
	if len(statsResp.GetFileStats()) != totalFiles {
		t.Fatalf("FileStats count = %d, want %d", len(statsResp.GetFileStats()), totalFiles)
	}
	for _, st := range statsResp.GetFileStats() {
		if st.GetChangeKind() != "added" || st.GetAdditions() != 20 {
			t.Fatalf("unexpected stat %+v", st)
		}
	}
}
