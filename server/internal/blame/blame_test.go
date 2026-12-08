package blame

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/core/diffutil"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func backwardBlame(versions [][]string, commits []string) []string {
	newest := len(versions) - 1
	owner := make([]string, len(versions[newest]))
	pos := make([]int, len(owner))
	for i := range pos {
		pos[i] = i
	}
	for v := newest; v > 0; v-- {
		match := diffutil.MatchLines(versions[v-1], versions[v], 0)
		for i := range owner {
			if owner[i] != "" {
				continue
			}
			if j := match[pos[i]]; j >= 0 {
				pos[i] = j
			} else {
				owner[i] = commits[v]
			}
		}
	}
	for i := range owner {
		if owner[i] == "" {
			owner[i] = commits[0]
		}
	}
	return owner
}

func makeSteps(versions [][]string, commits []string, from int) []Step {
	var steps []Step
	for v := len(versions) - 1; v >= from; v-- {
		step := Step{Commit: &corev1.Commit{Id: commits[v]}, Version: Version{Hash: fmt.Sprint(v), Lines: versions[v]}}
		if v > 0 {
			step.Parent = &Version{Hash: fmt.Sprint(v - 1), Lines: versions[v-1]}
		}
		steps = append(steps, step)
	}
	return steps
}

func carryAll(owners []string, steps []Step) []string {
	for i := len(steps) - 1; i >= 0; i-- {
		owners = Carry(owners, steps[i])
	}
	return owners
}

func TestCarriedBlameMatchesTheWalkFromAnySnapshot(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for round := 0; round < 200; round++ {
		lines := make([]string, 5+rng.Intn(30))
		for i := range lines {
			lines[i] = fmt.Sprintf("l%d", rng.Intn(8))
		}
		versions := [][]string{lines}
		commits := []string{"c0"}
		for v := 1; v < 2+rng.Intn(12); v++ {
			next := append([]string(nil), versions[v-1]...)
			for e := 0; e < 1+rng.Intn(4); e++ {
				switch k := rng.Intn(3); {
				case k == 0 && len(next) > 1:
					at := rng.Intn(len(next))
					next = append(next[:at], next[at+1:]...)
				case k == 1:
					at := rng.Intn(len(next) + 1)
					next = append(next[:at], append([]string{fmt.Sprintf("n%d.%d", v, e)}, next[at:]...)...)
				default:
					next[rng.Intn(len(next))] = fmt.Sprintf("e%d.%d", v, e)
				}
			}
			versions = append(versions, next)
			commits = append(commits, fmt.Sprintf("c%d", v))
		}
		want := backwardBlame(versions, commits)
		if got := carryAll(nil, makeSteps(versions, commits, 0)); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("round %d from creation:\n got %v\nwant %v", round, got, want)
		}
		for snap := 0; snap < len(versions)-1; snap++ {
			base := backwardBlame(versions[:snap+1], commits[:snap+1])
			if got := carryAll(base, makeSteps(versions, commits, snap+1)); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("round %d from a snapshot of version %d:\n got %v\nwant %v", round, snap, got, want)
			}
		}
	}
}

type pagedTestRepo struct {
	storage.RepositoryStore
	commits []*corev1.Commit
}

func (r *pagedTestRepo) ListCommitPageByPathPrefixes(_ context.Context, _ string, _ []string, limit int, pageToken string) (*storage.CommitListPage, error) {
	offset := 0
	if pageToken != "" {
		var err error
		offset, err = strconv.Atoi(pageToken)
		if err != nil {
			return nil, err
		}
	}
	if offset >= len(r.commits) {
		return &storage.CommitListPage{}, nil
	}
	end := min(offset+limit, len(r.commits))
	next := ""
	if end < len(r.commits) {
		next = strconv.Itoa(end)
	}
	return &storage.CommitListPage{Commits: r.commits[offset:end], NextPageToken: next}, nil
}

func TestWalkStopsPagePrefetchAndBlobsBetweenPages(t *testing.T) {
	mem := memory.New()
	ctx := context.Background()
	const filePath = "/acme/payment/paged.txt"

	contents := [][]byte{
		[]byte("line1-c1\nline2-c1\nline3-c1\nline4-c1\n"),
		[]byte("line1-c1\nline2-c2\nline3-c1\nline4-c1\n"),
		[]byte("line1-c1\nline2-c2\nline3-c3\nline4-c1\n"),
		[]byte("line1-c1\nline2-c2\nline3-c3\nline4-c4\n"),
	}
	commitIDs := []string{"c1", "c2", "c3", "c4"}
	for i, data := range contents {
		hash := objectid.RawContentHash(data)
		mem.PutObject(objectstore.BlobKey(hash), data)
		mem.PutCommitWithFiles(commitIDs[i], []storage.FileEntry{{
			Path:        filePath,
			BlobID:      objectid.BlobID(data),
			ContentHash: hash,
			Mode:        0o100644,
			Size:        int64(len(data)),
		}}, []string{filePath})
	}
	var newestFirst []*corev1.Commit
	for i := len(commitIDs) - 1; i >= 0; i-- {
		c, err := mem.Repository.GetCommit(ctx, commitIDs[i])
		if err != nil {
			t.Fatal(err)
		}
		newestFirst = append(newestFirst, c)
	}

	engine := &Engine{
		Repository: &pagedTestRepo{RepositoryStore: mem.Repository, commits: newestFirst},
		Blames:     mem.Blames,
		Objects:    mem.Objects,
	}

	headEntry, found, err := engine.Entry(ctx, "c4", filePath)
	if err != nil || !found {
		t.Fatalf("Entry(c4) = (%v, %v, %v)", headEntry, found, err)
	}

	type pagePair struct {
		blobsCtx    context.Context
		prefetchCtx context.Context
	}
	var pages []pagePair
	state := &WalkState{
		RefName:      storage.DefaultTargetRef,
		Filters:      CommitFilters{Prefixes: []string{filePath}},
		HeadCommitID: "c4",
		HeadPath:     filePath,
		HeadEntry:    headEntry,
		PageSize:     2,
		OnPageContexts: func(blobsCtx, prefetchCtx context.Context) {
			for idx, prev := range pages {
				if !errors.Is(prev.blobsCtx.Err(), context.Canceled) {
					t.Errorf("page %d blobsCtx.Err() = %v when starting page %d, want context.Canceled", idx, prev.blobsCtx.Err(), len(pages))
				}
				if !errors.Is(prev.prefetchCtx.Err(), context.Canceled) {
					t.Errorf("page %d prefetchCtx.Err() = %v when starting page %d, want context.Canceled", idx, prev.prefetchCtx.Err(), len(pages))
				}
			}
			pages = append(pages, pagePair{blobsCtx: blobsCtx, prefetchCtx: prefetchCtx})
		},
	}

	res, err := engine.WalkWithState(ctx, state)
	if err != nil {
		t.Fatalf("WalkWithState() error = %v", err)
	}
	if len(pages) != 2 {
		t.Fatalf("walked %d pages, want 2", len(pages))
	}
	for idx, p := range pages {
		if !errors.Is(p.blobsCtx.Err(), context.Canceled) || !errors.Is(p.prefetchCtx.Err(), context.Canceled) {
			t.Fatalf("page %d contexts not canceled after walk: blobs=%v prefetch=%v", idx, p.blobsCtx.Err(), p.prefetchCtx.Err())
		}
	}
	wantOwners := []string{"c1", "c2", "c3", "c4"}
	if fmt.Sprint(res.Owners) != fmt.Sprint(wantOwners) {
		t.Fatalf("owners = %v, want %v", res.Owners, wantOwners)
	}
}

type countingRefRepo struct {
	storage.RepositoryStore
	calls atomic.Int64
}

func (r *countingRefRepo) GetRef(ctx context.Context, name string) (*corev1.Ref, error) {
	r.calls.Add(1)
	return r.RepositoryStore.GetRef(ctx, name)
}

func TestWarmerRespectsInjectedActivityGate(t *testing.T) {
	mem := memory.New()
	repo := &countingRefRepo{RepositoryStore: mem.Repository}
	gate := activity.NewIdle(time.Minute)
	warmer := NewWarmer(&Engine{Repository: repo, Blames: mem.Blames, Objects: mem.Objects}, gate, nil)
	warmer.Interval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		warmer.Run(ctx)
	}()

	time.Sleep(40 * time.Millisecond)
	if got := repo.calls.Load(); got != 0 {
		cancel()
		<-done
		t.Fatalf("GetRef called %d times while injected gate was idle, want 0", got)
	}

	gate.Begin()()
	deadline := time.Now().Add(2 * time.Second)
	for repo.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if repo.calls.Load() == 0 {
		t.Fatal("Warmer.Run did not poll after injected gate woke")
	}
}

func TestMovedFromCapsCandidatesAndPrioritizesMatches(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	engine := &Engine{Repository: mem.Repository, Blames: mem.Blames, Objects: mem.Objects}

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

	const noiseCount = 150
	oldFiles := make([]storage.FileEntry, 0, noiseCount+1)
	changedPaths := make([]string, 0, noiseCount+2)
	for i := 0; i < noiseCount; i++ {
		p := fmt.Sprintf("/acme/noise/file_%03d.txt", i)
		oldFiles = append(oldFiles, putFile(p, fmt.Sprintf("noise line %d\n", i)))
		changedPaths = append(changedPaths, p)
	}
	// Place the true moved source at the very end of ChangedPaths so an
	// unprioritized cap would miss it, while matching basename puts it first.
	trueOldPath := "/acme/old/pkg/token.go"
	trueNewPath := "/acme/new/pkg/token.go"
	origBody := "package pkg\nfunc Verify() bool {\n\treturn true\n}\n"
	editedBody := "package pkg\nfunc Verify() bool {\n\treturn true\n}\n// moved\n"

	oldFiles = append(oldFiles, putFile(trueOldPath, origBody))
	changedPaths = append(changedPaths, trueOldPath, trueNewPath)

	mem.PutCommitWithFiles("c1", oldFiles, nil)
	// c2 deletes all noise files + trueOldPath, and adds trueNewPath with editedBody.
	newEntry := putFile(trueNewPath, editedBody)
	mem.PutCommitWithFiles("c2", []storage.FileEntry{newEntry}, []string{"c1"})

	commit := &corev1.Commit{
		Id:           "c2",
		ParentIds:    []string{"c1"},
		ChangedPaths: changedPaths,
	}

	// 1. Edited rename: candidate count is capped to MaxMoveCandidates and
	// prioritization finds trueOldPath despite sitting at index 150.
	trace := NewTrace()
	got, redacted, err := engine.MovedFrom(WithTrace(ctx, trace), commit, trueNewPath, Version{
		Hash:  newEntry.ContentHash,
		Lines: SplitLines([]byte(editedBody)),
	}, nil)
	if err != nil {
		t.Fatalf("MovedFrom edited: %v", err)
	}
	if redacted {
		t.Fatal("expected redacted=false")
	}
	if got != trueOldPath {
		t.Fatalf("MovedFrom = %q, want %q", got, trueOldPath)
	}
	if gotCands := trace.Candidates.Load(); gotCands != MaxMoveCandidates {
		t.Fatalf("trace.Candidates = %d, want %d", gotCands, MaxMoveCandidates)
	}
	if gotEntries := trace.Entries.Load(); gotEntries > 2*MaxMoveCandidates {
		t.Fatalf("trace.Entries = %d, want <= %d", gotEntries, 2*MaxMoveCandidates)
	}

	// 2. Exact content-hash rename resolves with 0 blob reads.
	exactTrace := NewTrace()
	exactEntry := putFile(trueNewPath, origBody)
	gotExact, _, err := engine.MovedFrom(WithTrace(ctx, exactTrace), commit, trueNewPath, Version{
		Hash:  exactEntry.ContentHash,
		Lines: SplitLines([]byte(origBody)),
	}, nil)
	if err != nil {
		t.Fatalf("MovedFrom exact hash: %v", err)
	}
	if gotExact != trueOldPath {
		t.Fatalf("MovedFrom exact hash = %q, want %q", gotExact, trueOldPath)
	}
	if blobs := exactTrace.Blobs.Load(); blobs != 0 {
		t.Fatalf("exact-hash MovedFrom read %d blobs, want 0", blobs)
	}
}

type trackingHistoryRepo struct {
	storage.RepositoryStore
	commits               []*corev1.Commit
	listLimits            []int
	fileChangesCalls      atomic.Int64
	entityFileChangeCalls atomic.Int64
	entityPathsCalls      atomic.Int64
	entityChanges         []storage.FileChange
	entityPaths           []string
}

func (r *trackingHistoryRepo) ListCommitPageByPathPrefixes(_ context.Context, _ string, _ []string, limit int, pageToken string) (*storage.CommitListPage, error) {
	r.listLimits = append(r.listLimits, limit)
	offset := 0
	if pageToken != "" {
		var err error
		offset, err = strconv.Atoi(pageToken)
		if err != nil {
			return nil, err
		}
	}
	if offset >= len(r.commits) {
		return &storage.CommitListPage{}, nil
	}
	end := min(offset+limit, len(r.commits))
	next := ""
	if end < len(r.commits) {
		next = strconv.Itoa(end)
	}
	return &storage.CommitListPage{Commits: r.commits[offset:end], NextPageToken: next}, nil
}

func (r *trackingHistoryRepo) ListCommitPageByHistoryEntities(ctx context.Context, refName string, _ []storage.HistoryEntityRef, limit int, pageToken string) (*storage.CommitListPage, error) {
	return r.ListCommitPageByPathPrefixes(ctx, refName, nil, limit, pageToken)
}

func (r *trackingHistoryRepo) FileChanges(ctx context.Context, refName string, commitIDs []string) ([]storage.FileChange, error) {
	r.fileChangesCalls.Add(1)
	return r.RepositoryStore.FileChanges(ctx, refName, commitIDs)
}

func (r *trackingHistoryRepo) FileChangesForEntities(_ context.Context, _ string, commitIDs []string, _ []storage.HistoryEntityRef) ([]storage.FileChange, error) {
	r.entityFileChangeCalls.Add(1)
	want := make(map[string]struct{}, len(commitIDs))
	for _, id := range commitIDs {
		want[id] = struct{}{}
	}
	var out []storage.FileChange
	for _, ch := range r.entityChanges {
		if _, ok := want[ch.CommitID]; ok {
			out = append(out, ch)
		}
	}
	return out, nil
}

func (r *trackingHistoryRepo) EntityPathsForEntities(_ context.Context, _ string, _ []storage.HistoryEntityRef) ([]string, error) {
	r.entityPathsCalls.Add(1)
	return r.entityPaths, nil
}

type trackingBlameStore struct {
	storage.PathBlameStore
	unfilteredCalls atomic.Int64
	pathCalls       atomic.Int64
	singleCalls     atomic.Int64
	putGate         chan struct{}
	putDone         chan struct{}
}

func (b *trackingBlameStore) BlameSnapshots(ctx context.Context, commitIDs []string) (map[string]map[string]*storage.BlameSnapshot, error) {
	b.unfilteredCalls.Add(1)
	return b.PathBlameStore.BlameSnapshots(ctx, commitIDs)
}

func (b *trackingBlameStore) BlameSnapshotsForPaths(ctx context.Context, commitIDs, paths []string) (map[string]map[string]*storage.BlameSnapshot, error) {
	b.pathCalls.Add(1)
	return b.PathBlameStore.BlameSnapshotsForPaths(ctx, commitIDs, paths)
}

func (b *trackingBlameStore) BlameSnapshot(ctx context.Context, commitID, path string) (*storage.BlameSnapshot, error) {
	b.singleCalls.Add(1)
	return b.PathBlameStore.BlameSnapshot(ctx, commitID, path)
}

func (b *trackingBlameStore) PutBlameSnapshot(ctx context.Context, snapshot storage.BlameSnapshot) error {
	if b.putGate != nil {
		<-b.putGate
	}
	err := b.PathBlameStore.PutBlameSnapshot(ctx, snapshot)
	if b.putDone != nil {
		select {
		case b.putDone <- struct{}{}:
		default:
		}
	}
	return err
}

func TestWalkFastPathSnapshotAndRevertSafety(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	const filePath = "/acme/app/main.go"

	v1 := []byte("a\nb\n")
	v2 := []byte("a\nb-edited\n")
	h1 := objectid.RawContentHash(v1)
	h2 := objectid.RawContentHash(v2)
	mem.PutObject(objectstore.BlobKey(h1), v1)
	mem.PutObject(objectstore.BlobKey(h2), v2)

	makeEntry := func(data []byte, hash string) storage.FileEntry {
		return storage.FileEntry{
			Path:        filePath,
			BlobID:      objectid.BlobID(data),
			ContentHash: hash,
			Mode:        0o100644,
			Size:        int64(len(data)),
		}
	}
	mem.PutCommitWithFiles("c1", []storage.FileEntry{makeEntry(v1, h1)}, nil)
	mem.PutCommitWithFiles("c2", []storage.FileEntry{makeEntry(v2, h2)}, []string{"c1"})
	// c3 reverts filePath back to v1 (same ContentHash h1 as c1!).
	mem.PutCommitWithFiles("c3", []storage.FileEntry{makeEntry(v1, h1)}, []string{"c2"})
	// c4 touches an unrelated file; filePath stays at v1.
	mem.PutCommitWithFiles("c4", []storage.FileEntry{makeEntry(v1, h1)}, []string{"c3"})

	c1, _ := mem.Repository.GetCommit(ctx, "c1")
	c2, _ := mem.Repository.GetCommit(ctx, "c2")
	c3, _ := mem.Repository.GetCommit(ctx, "c3")

	// 1. Direct HEAD snapshot hit: zero ListCommitPage and zero FileChanges calls.
	if err := mem.Blames.PutBlameSnapshot(ctx, storage.BlameSnapshot{
		CommitID:    "c4",
		Path:        filePath,
		ContentHash: h1,
		Owners:      []string{"c1", "c3"},
	}); err != nil {
		t.Fatal(err)
	}
	repo1 := &trackingHistoryRepo{RepositoryStore: mem.Repository, commits: []*corev1.Commit{c3, c2, c1}}
	blames1 := &trackingBlameStore{PathBlameStore: mem.Blames}
	eng1 := &Engine{Repository: repo1, Blames: blames1, Objects: mem.Objects}
	headEntry, found, err := eng1.Entry(ctx, "c4", filePath)
	if err != nil || !found {
		t.Fatalf("Entry(c4) = (%v, %v, %v)", headEntry, found, err)
	}
	res1, err := eng1.WalkWithState(ctx, &WalkState{
		RefName:      storage.DefaultTargetRef,
		Filters:      CommitFilters{Prefixes: []string{filePath}},
		HeadCommitID: "c4",
		HeadPath:     filePath,
		HeadEntry:    headEntry,
	})
	if err != nil {
		t.Fatalf("HEAD fast-path WalkWithState: %v", err)
	}
	if fmt.Sprint(res1.Owners) != "[c1 c3]" {
		t.Fatalf("HEAD fast-path owners = %v, want [c1 c3]", res1.Owners)
	}
	if len(repo1.listLimits) != 0 || repo1.fileChangesCalls.Load() != 0 {
		t.Fatalf("HEAD fast-path should not list commits or file changes: limits=%v fileChanges=%d", repo1.listLimits, repo1.fileChangesCalls.Load())
	}

	// 2. Latest-touching-commit fast-path hit (HEAD=c4 has no snapshot, c3 does).
	mem2 := memory.New()
	mem2.PutObject(objectstore.BlobKey(h1), v1)
	mem2.PutObject(objectstore.BlobKey(h2), v2)
	mem2.PutCommitWithFiles("c1", []storage.FileEntry{makeEntry(v1, h1)}, nil)
	mem2.PutCommitWithFiles("c2", []storage.FileEntry{makeEntry(v2, h2)}, []string{"c1"})
	mem2.PutCommitWithFiles("c3", []storage.FileEntry{makeEntry(v1, h1)}, []string{"c2"})
	mem2.PutCommitWithFiles("c4", []storage.FileEntry{makeEntry(v1, h1)}, []string{"c3"})
	if err := mem2.Blames.PutBlameSnapshot(ctx, storage.BlameSnapshot{
		CommitID:    "c3",
		Path:        filePath,
		ContentHash: h1,
		Owners:      []string{"c1", "c3"},
	}); err != nil {
		t.Fatal(err)
	}
	repo2 := &trackingHistoryRepo{RepositoryStore: mem2.Repository, commits: []*corev1.Commit{c3, c2, c1}}
	blames2 := &trackingBlameStore{PathBlameStore: mem2.Blames}
	eng2 := &Engine{Repository: repo2, Blames: blames2, Objects: mem2.Objects}
	res2, err := eng2.WalkWithState(ctx, &WalkState{
		RefName:      storage.DefaultTargetRef,
		Filters:      CommitFilters{Prefixes: []string{filePath}},
		HeadCommitID: "c4",
		HeadPath:     filePath,
		HeadEntry:    headEntry,
	})
	if err != nil {
		t.Fatalf("latest-commit fast-path WalkWithState: %v", err)
	}
	if fmt.Sprint(res2.Owners) != "[c1 c3]" {
		t.Fatalf("latest-commit fast-path owners = %v, want [c1 c3]", res2.Owners)
	}
	if fmt.Sprint(repo2.listLimits) != "[1]" || repo2.fileChangesCalls.Load() != 0 {
		t.Fatalf("latest-commit fast-path expected single limit=1 list and 0 FileChanges, got limits=%v fileChanges=%d", repo2.listLimits, repo2.fileChangesCalls.Load())
	}

	// 3. Revert safety: c1 has snapshot with hash h1, c2 edited to h2, c3 reverted
	// back to h1 without a snapshot. Fast path must NOT reuse c1's snapshot;
	// line 2 must be attributed to c3, not c1.
	mem3 := memory.New()
	mem3.PutObject(objectstore.BlobKey(h1), v1)
	mem3.PutObject(objectstore.BlobKey(h2), v2)
	mem3.PutCommitWithFiles("c1", []storage.FileEntry{makeEntry(v1, h1)}, nil)
	mem3.PutCommitWithFiles("c2", []storage.FileEntry{makeEntry(v2, h2)}, []string{"c1"})
	mem3.PutCommitWithFiles("c3", []storage.FileEntry{makeEntry(v1, h1)}, []string{"c2"})
	if err := mem3.Blames.PutBlameSnapshot(ctx, storage.BlameSnapshot{
		CommitID:    "c1",
		Path:        filePath,
		ContentHash: h1,
		Owners:      []string{"c1", "c1"},
	}); err != nil {
		t.Fatal(err)
	}
	repo3 := &trackingHistoryRepo{RepositoryStore: mem3.Repository, commits: []*corev1.Commit{c3, c2, c1}}
	eng3 := &Engine{Repository: repo3, Blames: mem3.Blames, Objects: mem3.Objects}
	res3, err := eng3.WalkWithState(ctx, &WalkState{
		RefName:      storage.DefaultTargetRef,
		Filters:      CommitFilters{Prefixes: []string{filePath}},
		HeadCommitID: "c3",
		HeadPath:     filePath,
		HeadEntry:    headEntry,
	})
	if err != nil {
		t.Fatalf("revert WalkWithState: %v", err)
	}
	if fmt.Sprint(res3.Owners) != "[c1 c3]" {
		t.Fatalf("revert owners = %v, want [c1 c3] (must not falsely reuse c1 snapshot)", res3.Owners)
	}
}

func TestWalkUsesEntityScopedQueriesPathFilteredSnapshotsAndAsyncPut(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	const filePath = "/acme/app/service.go"

	v1 := []byte("one\ntwo\n")
	v2 := []byte("one\ntwo-v2\n")
	h1 := objectid.RawContentHash(v1)
	h2 := objectid.RawContentHash(v2)
	mem.PutObject(objectstore.BlobKey(h1), v1)
	mem.PutObject(objectstore.BlobKey(h2), v2)

	makeEntry := func(data []byte, hash string) storage.FileEntry {
		return storage.FileEntry{
			Path:        filePath,
			BlobID:      objectid.BlobID(data),
			ContentHash: hash,
			Mode:        0o100644,
			Size:        int64(len(data)),
		}
	}
	mem.PutCommitWithFiles("c1", []storage.FileEntry{makeEntry(v1, h1)}, nil)
	mem.PutCommitWithFiles("c2", []storage.FileEntry{makeEntry(v2, h2)}, []string{"c1"})
	c1, _ := mem.Repository.GetCommit(ctx, "c1")
	c2, _ := mem.Repository.GetCommit(ctx, "c2")

	repo := &trackingHistoryRepo{
		RepositoryStore: mem.Repository,
		commits:         []*corev1.Commit{c2, c1},
		entityPaths:     []string{filePath},
		entityChanges: []storage.FileChange{
			{CommitID: "c2", Path: filePath, ChangeKind: "modified", ContentHash: h2},
			{CommitID: "c1", Path: filePath, ChangeKind: "added", ContentHash: h1},
		},
	}
	putGate := make(chan struct{})
	putDone := make(chan struct{}, 1)
	blames := &trackingBlameStore{
		PathBlameStore: mem.Blames,
		putGate:        putGate,
		putDone:        putDone,
	}
	eng := &Engine{
		Repository:       repo,
		Blames:           blames,
		Objects:          mem.Objects,
		AsyncSnapshotPut: true,
	}
	headEntry, found, err := eng.Entry(ctx, "c2", filePath)
	if err != nil || !found {
		t.Fatalf("Entry(c2) = (%v, %v, %v)", headEntry, found, err)
	}

	res, err := eng.WalkWithState(ctx, &WalkState{
		RefName:      storage.DefaultTargetRef,
		Filters:      CommitFilters{EntityRefs: []storage.HistoryEntityRef{{EntityID: "ent-1"}}},
		HeadCommitID: "c2",
		HeadPath:     filePath,
		HeadEntry:    headEntry,
	})
	if err != nil {
		t.Fatalf("WalkWithState: %v", err)
	}
	if fmt.Sprint(res.Owners) != "[c1 c2]" {
		t.Fatalf("owners = %v, want [c1 c2]", res.Owners)
	}
	// Verify entity-scoped FileChanges and path-filtered BlameSnapshots were used.
	if repo.entityFileChangeCalls.Load() == 0 || repo.fileChangesCalls.Load() != 0 {
		t.Fatalf("expected FileChangesForEntities (>0) and FileChanges (0), got entity=%d full=%d",
			repo.entityFileChangeCalls.Load(), repo.fileChangesCalls.Load())
	}
	if blames.pathCalls.Load() == 0 || blames.unfilteredCalls.Load() != 0 {
		t.Fatalf("expected BlameSnapshotsForPaths (>0) and BlameSnapshots (0), got path=%d unfiltered=%d",
			blames.pathCalls.Load(), blames.unfilteredCalls.Load())
	}

	// WalkWithState returned BEFORE putGate was released, proving async persistence.
	close(putGate)
	select {
	case <-putDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async PutBlameSnapshot")
	}
	saved, err := mem.Blames.BlameSnapshot(ctx, "c2", filePath)
	if err != nil || saved == nil || fmt.Sprint(saved.Owners) != "[c1 c2]" {
		t.Fatalf("async saved snapshot = (%+v, %v), want owners [c1 c2]", saved, err)
	}
}

func TestWalkNeverFallsBackToUnfilteredBlameSnapshots(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	filePath := "/acme/app/legacy.txt"
	v1 := []byte("alpha\n")
	v2 := []byte("alpha\nbeta\n")
	h1 := objectid.RawContentHash(v1)
	h2 := objectid.RawContentHash(v2)
	mem.PutObject(objectstore.BlobKey(h1), v1)
	mem.PutObject(objectstore.BlobKey(h2), v2)
	makeEntry := func(data []byte, hash string) storage.FileEntry {
		return storage.FileEntry{
			Path:        filePath,
			BlobID:      objectid.BlobID(data),
			ContentHash: hash,
			Mode:        0o100644,
			Size:        int64(len(data)),
		}
	}
	mem.PutCommitWithFiles("c1", []storage.FileEntry{makeEntry(v1, h1)}, nil)
	mem.PutCommitWithFiles("c2", []storage.FileEntry{makeEntry(v2, h2)}, []string{"c1"})
	c1, _ := mem.Repository.GetCommit(ctx, "c1")
	c2, _ := mem.Repository.GetCommit(ctx, "c2")

	repo := &trackingHistoryRepo{
		RepositoryStore: mem.Repository,
		commits:         []*corev1.Commit{c2, c1},
	}
	blames := &trackingBlameStore{PathBlameStore: mem.Blames}
	eng := &Engine{
		Repository: repo,
		Blames:     blames,
		Objects:    mem.Objects,
	}
	headEntry, found, err := eng.Entry(ctx, "c2", filePath)
	if err != nil || !found {
		t.Fatalf("Entry(c2) = (%v, %v, %v)", headEntry, found, err)
	}

	// Simulate pre-index / prefix-only filter (EntityRefs empty, IncludePrefixesWithEntities true).
	res, err := eng.WalkWithState(ctx, &WalkState{
		RefName: storage.DefaultTargetRef,
		Filters: CommitFilters{
			Prefixes:                    []string{filePath},
			IncludePrefixesWithEntities: true,
			Filtered:                    true,
		},
		HeadCommitID: "c2",
		HeadPath:     filePath,
		HeadEntry:    headEntry,
	})
	if err != nil {
		t.Fatalf("WalkWithState: %v", err)
	}
	if fmt.Sprint(res.Owners) != "[c1 c2]" {
		t.Fatalf("owners = %v, want [c1 c2]", res.Owners)
	}
	if blames.pathCalls.Load() == 0 || blames.unfilteredCalls.Load() != 0 {
		t.Fatalf("expected BlameSnapshotsForPaths (>0) and unfiltered BlameSnapshots (0), got path=%d unfiltered=%d",
			blames.pathCalls.Load(), blames.unfilteredCalls.Load())
	}
}
