package service

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// treeBackedRepoStore wraps memory.RepositoryStore so commits and tree reads
// operate on real content-addressed treestore trees persisted in mem.Objects.
type treeBackedRepoStore struct {
	storage.RepositoryStore
	trees *treestore.Store

	mu      sync.RWMutex
	head    string
	commits map[string]*corev1.Commit
}

func newTreeBackedRepoStore(base storage.RepositoryStore, objects ObjectStore) *treeBackedRepoStore {
	return &treeBackedRepoStore{
		RepositoryStore: base,
		trees:           treestore.New(objects),
		commits:         make(map[string]*corev1.Commit),
	}
}

func (r *treeBackedRepoStore) applyCommit(t *testing.T, ctx context.Context, edits ...treestore.FileEdit) *corev1.Commit {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	baseTree := treestore.EmptyRootID()
	var parents []string
	if r.head != "" {
		baseTree = r.commits[r.head].RootTreeId
		parents = []string{r.head}
	}
	rootID, err := r.trees.ApplyEdits(ctx, baseTree, edits)
	if err != nil {
		t.Fatal(err)
	}
	commitID := objectid.CommitID(objectid.CommitObject{
		ParentIDs:  parents,
		RootTreeID: rootID,
		Author:     "user_alice",
		Message:    "test commit",
		CreatedAt:  time.Now().UTC(),
	})
	c := &corev1.Commit{
		Id:         commitID,
		ParentIds:  parents,
		RootTreeId: rootID,
	}
	r.commits[commitID] = c
	r.head = commitID
	return c
}

func (r *treeBackedRepoStore) GetRef(_ context.Context, name string) (*corev1.Ref, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if name == "" {
		name = storage.DefaultTargetRef
	}
	if r.head == "" {
		return nil, storage.ErrNotFound
	}
	return &corev1.Ref{Name: name, CommitId: r.head}, nil
}

func (r *treeBackedRepoStore) GetCommit(_ context.Context, commitID string) (*corev1.Commit, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.commits[commitID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return c, nil
}

func (r *treeBackedRepoStore) RootTreeForCommit(_ context.Context, commitID string) (string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.commits[commitID]
	if !ok {
		return "", storage.ErrNotFound
	}
	return c.RootTreeId, nil
}

func (r *treeBackedRepoStore) GetEntryAtTree(ctx context.Context, rootTreeID, p string) (*storage.TreeEntry, error) {
	entry, err := r.trees.GetEntry(ctx, rootTreeID, p)
	if err != nil {
		if err == treestore.ErrNotFound {
			return nil, storage.ErrNotFound
		}
		return nil, err
	}
	return &storage.TreeEntry{
		Path:        entry.Path,
		Name:        entry.Name,
		Kind:        entry.Kind,
		Mode:        entry.Mode,
		TreeID:      entry.TreeID,
		BlobID:      entry.BlobID,
		ContentHash: entry.ContentHash,
		Size:        entry.Size,
	}, nil
}

func makeFileEdit(p, content string) treestore.FileEdit {
	data := []byte(content)
	return treestore.FileEdit{
		Op:   "upsert",
		Path: p,
		File: &treestore.FileEntry{
			Path:        p,
			BlobID:      objectid.BlobID(data),
			ContentHash: objectid.RawContentHash(data),
			Mode:        0o100644,
			Size:        int64(len(data)),
		},
	}
}

func TestRepositoryServiceDirectoryStatsAndSkeletonDiff(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	mem.AddAccount("user_bob", "other")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "public"}, []string{"/acme/public"}, "public")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "private"}, []string{"/acme/private"}, "private")

	repoStore := newTreeBackedRepoStore(mem.Repository, mem.Objects)
	c1 := repoStore.applyCommit(t, ctx,
		makeFileEdit("/acme/public/readme.md", "hello world\n"),
		makeFileEdit("/acme/public/src/app.go", "package app\n"),
		makeFileEdit("/acme/private/secret.txt", "top-secret-payload"),
	)
	c2 := repoStore.applyCommit(t, ctx,
		makeFileEdit("/acme/public/readme.md", "hello updated world!\n"), // content edit only
		makeFileEdit("/acme/public/src/new.go", "package app\nconst N = 1\n"),
		makeFileEdit("/acme/private/secret.txt", "changed-secret"),
	)

	derivedMgr, err := derived.NewDefaultManager(derived.Config{
		Objects: mem.Objects,
		Commits: repoStore,
		Trees:   repoStore.trees,
	})
	if err != nil {
		t.Fatal(err)
	}

	handlers := New(Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: repoStore,
		Slices:     mem.Slices,
		Runners:     mem.Runners,
		Workflows:     mem.Workflows,
	}, mem.Objects, nil, Options{Derived: derivedMgr})

	aliceCtx := authctx.WithSubjectID(ctx, "user_alice")
	bobCtx := authctx.WithSubjectID(ctx, "user_bob")

	// Account member reads stats at explicit commit and default head commit.
	statsC1, err := handlers.Repository.GetDirectoryStats(aliceCtx, nil, c1.Id, "/acme/public")
	if err != nil {
		t.Fatalf("alice GetDirectoryStats c1: %v", err)
	}
	wantC1Bytes := int64(len("hello world\n") + len("package app\n"))
	if statsC1.TotalFiles != 2 || statsC1.TotalDirs != 1 || statsC1.DirectFiles != 1 || statsC1.DirectDirs != 1 || statsC1.TotalBytes != wantC1Bytes {
		t.Fatalf("unexpected c1 stats: %+v", statsC1)
	}

	statsHead, err := handlers.Repository.GetDirectoryStats(aliceCtx, nil, "", "/acme/public")
	if err != nil {
		t.Fatalf("alice GetDirectoryStats head: %v", err)
	}
	if statsHead.CommitID != c2.Id || statsHead.TotalFiles != 3 {
		t.Fatalf("unexpected head stats: %+v", statsHead)
	}

	// Anonymous reader can read public slice path via sliceRef.
	pubSliceRef := &corev1.SliceRef{Account: "acme", Slice: "public"}
	pubStats, err := handlers.Repository.GetDirectoryStats(ctx, pubSliceRef, c2.Id, "/acme/public")
	if err != nil {
		t.Fatalf("anonymous public slice GetDirectoryStats: %v", err)
	}
	if pubStats.TotalFiles != 3 {
		t.Fatalf("public slice stats TotalFiles = %d, want 3", pubStats.TotalFiles)
	}

	// Slice path boundary enforcement: cannot query ancestor "/acme" or sibling "/acme/private" through public slice.
	for _, outside := range []string{"/", "/acme", "/acme/private"} {
		if _, err := handlers.Repository.GetDirectoryStats(ctx, pubSliceRef, c2.Id, outside); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("public slice query for %q err = %v, want PermissionDenied", outside, err)
		}
	}

	// Global "/" without slice is always denied so multi-account stats never leak.
	if _, err := handlers.Repository.GetDirectoryStats(aliceCtx, nil, c2.Id, "/"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("global root GetDirectoryStats err = %v, want PermissionDenied", err)
	}

	// Unauthorized user denied access to private account path.
	if _, err := handlers.Repository.GetDirectoryStats(bobCtx, nil, c2.Id, "/acme/private"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("bob private GetDirectoryStats err = %v, want PermissionDenied", err)
	}

	// File path returns InvalidArgument; missing path returns NotFound.
	if _, err := handlers.Repository.GetDirectoryStats(aliceCtx, nil, c2.Id, "/acme/public/readme.md"); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("file path GetDirectoryStats err = %v, want InvalidArgument", err)
	}
	if _, err := handlers.Repository.GetDirectoryStats(aliceCtx, nil, c2.Id, "/acme/public/nope"); status.Code(err) != codes.NotFound {
		t.Fatalf("missing path GetDirectoryStats err = %v, want NotFound", err)
	}

	// DiffDirectorySkeleton identifies structural change inside /acme/public while ignoring readme.md content edit.
	changes, err := handlers.Repository.DiffDirectorySkeleton(ctx, pubSliceRef, c1.Id, c2.Id, "/acme/public")
	if err != nil {
		t.Fatalf("DiffDirectorySkeleton: %v", err)
	}
	wantChanges := []derived.SkeletonChange{
		{Path: "/acme/public/src/new.go", Op: derived.SkeletonOpAdded, NewKind: "file"},
	}
	if !reflect.DeepEqual(changes, wantChanges) {
		t.Fatalf("DiffDirectorySkeleton = %+v, want %+v", changes, wantChanges)
	}

	// Content-only edit inside /acme/private reports zero structural changes.
	privChanges, err := handlers.Repository.DiffDirectorySkeleton(aliceCtx, nil, c1.Id, c2.Id, "/acme/private")
	if err != nil {
		t.Fatalf("DiffDirectorySkeleton private: %v", err)
	}
	if len(privChanges) != 0 {
		t.Fatalf("content-only DiffDirectorySkeleton = %+v, want empty", privChanges)
	}

	// Unconfigured Derived manager returns Unimplemented.
	_, bareHandlers := newMemoryHandlers()
	if _, err := bareHandlers.Repository.GetDirectoryStats(aliceCtx, nil, c1.Id, "/acme/public"); status.Code(err) != codes.Unimplemented {
		t.Fatalf("nil Derived GetDirectoryStats err = %v, want Unimplemented", err)
	}
}
