package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func seedReadTreesFixture(t *testing.T) (*memory.Stores, *Handlers, string, *corev1.Slice, *corev1.Slice) {
	t.Helper()
	mem, handlers := newMemoryHandlers()
	files := []storage.FileEntry{
		{Path: "/acme/public/README.md", Mode: 0o100644},
		{Path: "/acme/public/pkg/a.go", Mode: 0o100644},
		{Path: "/acme/public/pkg/sub/b.go", Mode: 0o100644},
		{Path: "/acme/public/pkg/sub/deep/c.go", Mode: 0o100644},
		{Path: "/acme/private/secret.txt", Mode: 0o100644},
		{Path: "/acme/private/nested/key.pem", Mode: 0o100644},
		{Path: "/other/repo/main.go", Mode: 0o100644},
	}
	changed := make([]string, len(files))
	for i := range files {
		data := []byte(fmt.Sprintf("content-%d\n", i))
		h := objectid.RawContentHash(data)
		mem.PutObject(objectstore.BlobKey(h), data)
		files[i].BlobID = objectid.BlobID(data)
		files[i].ContentHash = h
		files[i].Size = int64(len(data))
		changed[i] = files[i].Path
	}
	commitID := "commit_read_trees_1"
	mem.PutCommitWithFiles(commitID, files, changed)
	publicSlice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "public"}, []string{"/acme/public"}, "public")
	privateSlice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "private"}, []string{"/acme/private"}, "private")
	return mem, handlers, commitID, publicSlice, privateSlice
}

func TestReadTreesAuthAndSliceVisibility(t *testing.T) {
	mem, handlers, commitID, publicSlice, privateSlice := seedReadTreesFixture(t)
	anonCtx := context.Background()

	// 1. Anonymous caller can read public slice from "/" without leaking private siblings or other accounts.
	resp, err := handlers.Repository.ReadTrees(anonCtx, &corev1.ReadTreesRequest{
		Slice:    publicSlice.Ref,
		CommitId: commitID,
		Path:     "/",
		MaxDepth: 4,
	})
	if err != nil {
		t.Fatalf("anonymous public ReadTrees: %v", err)
	}
	if resp.GetCommitId() != commitID {
		t.Fatalf("commit_id = %q, want %q", resp.GetCommitId(), commitID)
	}
	if resp.GetTruncated() {
		t.Fatal("unexpected truncation on small public tree")
	}

	var gotPaths []string
	var rootTreeIDBefore, acmeTreeIDBefore string
	for _, snap := range resp.GetTrees() {
		gotPaths = append(gotPaths, snap.GetPath())
		if snap.GetPath() == "/" {
			rootTreeIDBefore = snap.GetTreeId()
		}
		if snap.GetPath() == "/acme" {
			acmeTreeIDBefore = snap.GetTreeId()
		}
		if strings.HasPrefix(snap.GetPath(), "/acme/private") || strings.HasPrefix(snap.GetPath(), "/other") {
			t.Fatalf("disallowed snapshot leaked: %q", snap.GetPath())
		}
		for _, e := range snap.GetEntries() {
			if strings.HasPrefix(e.GetPath(), "/acme/private") || strings.HasPrefix(e.GetPath(), "/other") {
				t.Fatalf("disallowed entry leaked in %q: %+v", snap.GetPath(), e)
			}
		}
	}
	wantPaths := []string{"/", "/acme", "/acme/public", "/acme/public/pkg", "/acme/public/pkg/sub"}
	if strings.Join(gotPaths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("public slice ReadTrees paths = %v, want %v", gotPaths, wantPaths)
	}

	// 2. Mutating /acme/private in a new commit MUST NOT change projected ancestor
	// TreeIds ("/" or "/acme") visible through /acme/public!
	secretV2 := []byte("mutated-secret\n")
	secretV2Hash := objectid.RawContentHash(secretV2)
	mem.PutObject(objectstore.BlobKey(secretV2Hash), secretV2)
	mem.PutCommitWithFiles("commit_read_trees_2", []storage.FileEntry{
		{Path: "/acme/public/README.md", BlobID: objectid.BlobID([]byte("content-0\n")), ContentHash: objectid.RawContentHash([]byte("content-0\n")), Mode: 0o100644, Size: 10},
		{Path: "/acme/public/pkg/a.go", BlobID: objectid.BlobID([]byte("content-1\n")), ContentHash: objectid.RawContentHash([]byte("content-1\n")), Mode: 0o100644, Size: 10},
		{Path: "/acme/public/pkg/sub/b.go", BlobID: objectid.BlobID([]byte("content-2\n")), ContentHash: objectid.RawContentHash([]byte("content-2\n")), Mode: 0o100644, Size: 10},
		{Path: "/acme/public/pkg/sub/deep/c.go", BlobID: objectid.BlobID([]byte("content-3\n")), ContentHash: objectid.RawContentHash([]byte("content-3\n")), Mode: 0o100644, Size: 10},
		{Path: "/acme/private/secret.txt", BlobID: objectid.BlobID(secretV2), ContentHash: secretV2Hash, Mode: 0o100644, Size: int64(len(secretV2))},
		{Path: "/acme/private/new_secret.txt", BlobID: objectid.BlobID(secretV2), ContentHash: secretV2Hash, Mode: 0o100644, Size: int64(len(secretV2))},
	}, []string{"/acme/private/secret.txt", "/acme/private/new_secret.txt"})

	resp2, err := handlers.Repository.ReadTrees(anonCtx, &corev1.ReadTreesRequest{
		Slice:    publicSlice.Ref,
		CommitId: "commit_read_trees_2",
		Path:     "/",
		MaxDepth: 4,
	})
	if err != nil {
		t.Fatalf("second public ReadTrees: %v", err)
	}
	var rootTreeIDAfter, acmeTreeIDAfter string
	for _, snap := range resp2.GetTrees() {
		if snap.GetPath() == "/" {
			rootTreeIDAfter = snap.GetTreeId()
		}
		if snap.GetPath() == "/acme" {
			acmeTreeIDAfter = snap.GetTreeId()
		}
	}
	if rootTreeIDAfter != rootTreeIDBefore || acmeTreeIDAfter != acmeTreeIDBefore {
		t.Fatalf("hidden private sibling change altered projected TreeIds: root %q->%q acme %q->%q",
			rootTreeIDBefore, rootTreeIDAfter, acmeTreeIDBefore, acmeTreeIDAfter)
	}

	// 3. Requesting a path outside the public slice returns PermissionDenied.
	if _, err := handlers.Repository.ReadTrees(anonCtx, &corev1.ReadTreesRequest{
		Slice:    publicSlice.Ref,
		CommitId: commitID,
		Path:     "/acme/private",
		MaxDepth: 1,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outside slice path err = %v, want PermissionDenied", err)
	}

	// 4. Anonymous request to private slice returns Unauthenticated.
	if _, err := handlers.Repository.ReadTrees(anonCtx, &corev1.ReadTreesRequest{
		Slice:    privateSlice.Ref,
		CommitId: commitID,
		Path:     "/acme/private",
		MaxDepth: 1,
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("anonymous private slice err = %v, want Unauthenticated", err)
	}

	// 5. Authenticated outsider (no role in acme) gets PermissionDenied on private slice.
	outsiderID, err := mem.Auth.EnsureExternalSubject(anonCtx, storage.ProviderClerk, "clerk_outsider", "outsider@example.com")
	if err != nil {
		t.Fatal(err)
	}
	outsiderCtx := authctx.WithSubjectID(anonCtx, outsiderID)
	if _, err := handlers.Repository.ReadTrees(outsiderCtx, &corev1.ReadTreesRequest{
		Slice:    privateSlice.Ref,
		CommitId: commitID,
		Path:     "/acme/private",
		MaxDepth: 1,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider private slice err = %v, want PermissionDenied", err)
	}

	// 6. Outsider requesting global "/" without a slice sees no unreadable accounts.
	globalRoot, err := handlers.Repository.ReadTrees(outsiderCtx, &corev1.ReadTreesRequest{
		CommitId: commitID,
		Path:     "/",
		MaxDepth: 2,
	})
	if err != nil {
		t.Fatalf("outsider global root ReadTrees: %v", err)
	}
	if len(globalRoot.GetTrees()) != 1 || len(globalRoot.GetTrees()[0].GetEntries()) != 0 {
		t.Fatalf("outsider global root leaked entries: %+v", globalRoot.GetTrees())
	}

	// 7. Member of acme can read private slice and global /acme.
	memberID, err := mem.Auth.EnsureExternalSubject(anonCtx, storage.ProviderClerk, "clerk_member", "member@example.com")
	if err != nil {
		t.Fatal(err)
	}
	mem.AddAccountRole(memberID, "acme", "reader")
	memberCtx := authctx.WithSubjectID(anonCtx, memberID)
	privResp, err := handlers.Repository.ReadTrees(memberCtx, &corev1.ReadTreesRequest{
		Slice:    privateSlice.Ref,
		CommitId: commitID,
		Path:     "/acme/private",
		MaxDepth: 2,
	})
	if err != nil {
		t.Fatalf("member private slice ReadTrees: %v", err)
	}
	if len(privResp.GetTrees()) != 2 {
		t.Fatalf("member private trees = %+v, want 2 (/acme/private and /acme/private/nested)", privResp.GetTrees())
	}
}

func TestReadTreesDepthLimitsExcludeIDsAndValidation(t *testing.T) {
	_, handlers, commitID, publicSlice, _ := seedReadTreesFixture(t)
	ctx := context.Background()

	// Empty commit_id resolves refs/global/main.
	headResp, err := handlers.Repository.ReadTrees(ctx, &corev1.ReadTreesRequest{
		Slice:    publicSlice.Ref,
		Path:     "/acme/public",
		MaxDepth: 2,
	})
	if err != nil {
		t.Fatalf("default commit ReadTrees: %v", err)
	}
	if headResp.GetCommitId() != commitID {
		t.Fatalf("resolved commit_id = %q, want %q", headResp.GetCommitId(), commitID)
	}
	if len(headResp.GetTrees()) != 3 {
		t.Fatalf("max_depth=2 got %d trees, want 3 (/acme/public, /pkg, /pkg/sub)", len(headResp.GetTrees()))
	}

	// Exclude /acme/public/pkg by tree_id -> skips /pkg and /pkg/sub.
	var pkgTreeID string
	for _, snap := range headResp.GetTrees() {
		if snap.GetPath() == "/acme/public/pkg" {
			pkgTreeID = snap.GetTreeId()
		}
	}
	if pkgTreeID == "" {
		t.Fatal("expected non-empty tree_id for /acme/public/pkg")
	}
	exclResp, err := handlers.Repository.ReadTrees(ctx, &corev1.ReadTreesRequest{
		Slice:          publicSlice.Ref,
		CommitId:       commitID,
		Path:           "/acme/public",
		MaxDepth:       3,
		ExcludeTreeIds: []string{pkgTreeID},
	})
	if err != nil {
		t.Fatalf("exclude_tree_ids ReadTrees: %v", err)
	}
	if len(exclResp.GetTrees()) != 1 || exclResp.GetTrees()[0].GetPath() != "/acme/public" {
		t.Fatalf("excluded ReadTrees returned %+v, want only /acme/public", exclResp.GetTrees())
	}
	if exclResp.GetTruncated() {
		t.Fatal("exclude_tree_ids should not mark response Truncated")
	}

	// MaxNodes caps returned trees and sets Truncated=true.
	capped, err := handlers.Repository.ReadTrees(ctx, &corev1.ReadTreesRequest{
		Slice:    publicSlice.Ref,
		CommitId: commitID,
		Path:     "/acme/public",
		MaxDepth: 3,
		MaxNodes: 2,
	})
	if err != nil {
		t.Fatalf("max_nodes ReadTrees: %v", err)
	}
	if len(capped.GetTrees()) != 2 || !capped.GetTruncated() {
		t.Fatalf("max_nodes=2 got len=%d truncated=%v, want 2 and true", len(capped.GetTrees()), capped.GetTruncated())
	}

	// Validation errors.
	if _, err := handlers.Repository.ReadTrees(ctx, &corev1.ReadTreesRequest{
		Slice:    publicSlice.Ref,
		CommitId: commitID,
		Path:     "/acme/public",
		MaxDepth: -1,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("negative max_depth err = %v, want InvalidArgument", err)
	}
	if _, err := handlers.Repository.ReadTrees(ctx, &corev1.ReadTreesRequest{
		Slice:    publicSlice.Ref,
		CommitId: commitID,
		Path:     "/acme/public",
		MaxNodes: -1,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("negative max_nodes err = %v, want InvalidArgument", err)
	}
	if _, err := handlers.Repository.ReadTrees(ctx, &corev1.ReadTreesRequest{
		Slice:    publicSlice.Ref,
		CommitId: commitID,
		Path:     "relative",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("relative path err = %v, want InvalidArgument", err)
	}
	tooMany := make([]string, readTreesMaxExcludeIDs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("sha256:%d", i)
	}
	if _, err := handlers.Repository.ReadTrees(ctx, &corev1.ReadTreesRequest{
		Slice:          publicSlice.Ref,
		CommitId:       commitID,
		Path:           "/acme/public",
		ExcludeTreeIds: tooMany,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("too many exclude_tree_ids err = %v, want InvalidArgument", err)
	}
	// Non-existent path -> NotFound.
	if _, err := handlers.Repository.ReadTrees(ctx, &corev1.ReadTreesRequest{
		Slice:    publicSlice.Ref,
		CommitId: commitID,
		Path:     "/acme/public/missing",
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing path err = %v, want NotFound", err)
	}
	// File path -> InvalidArgument.
	if _, err := handlers.Repository.ReadTrees(ctx, &corev1.ReadTreesRequest{
		Slice:    publicSlice.Ref,
		CommitId: commitID,
		Path:     "/acme/public/README.md",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("file path err = %v, want InvalidArgument", err)
	}
	// Unauthorized root_tree_id -> NotFound.
	if _, err := handlers.Repository.ReadTrees(ctx, &corev1.ReadTreesRequest{
		Slice:      publicSlice.Ref,
		RootTreeId: "sha256:nonexistent",
		Path:       "/acme/public",
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("unknown root_tree_id err = %v, want NotFound", err)
	}
}

func TestReadTreesScopedAPIKeyEnforcement(t *testing.T) {
	mem, handlers, commitID, publicSlice, privateSlice := seedReadTreesFixture(t)
	ctx := context.Background()

	memberID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_scoped", "scoped@example.com")
	if err != nil {
		t.Fatal(err)
	}
	mem.AddAccountRole(memberID, "acme", "admin")

	// Scope key strictly to publicSlice.
	scopedCtx := authctx.WithPrincipal(ctx, authctx.Principal{
		SubjectID:     memberID,
		KeyID:         "key_scoped_1",
		HasSliceScope: true,
		SliceIDs:      []string{publicSlice.GetId()},
	})

	// Global "/" read with scoped key must only expose /acme and /acme/public (not /acme/private).
	rootResp, err := handlers.Repository.ReadTrees(scopedCtx, &corev1.ReadTreesRequest{
		CommitId: commitID,
		Path:     "/",
		MaxDepth: 3,
	})
	if err != nil {
		t.Fatalf("scoped global root ReadTrees: %v", err)
	}
	for _, snap := range rootResp.GetTrees() {
		if strings.HasPrefix(snap.GetPath(), "/acme/private") || strings.HasPrefix(snap.GetPath(), "/other") {
			t.Fatalf("scoped key leaked snapshot %q", snap.GetPath())
		}
		for _, e := range snap.GetEntries() {
			if strings.HasPrefix(e.GetPath(), "/acme/private") || strings.HasPrefix(e.GetPath(), "/other") {
				t.Fatalf("scoped key leaked entry %q", e.GetPath())
			}
		}
	}

	// Reading /acme/private directly with scoped key must be denied.
	if _, err := handlers.Repository.ReadTrees(scopedCtx, &corev1.ReadTreesRequest{
		Slice:    privateSlice.Ref,
		CommitId: commitID,
		Path:     "/acme/private",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("scoped key private slice err = %v, want PermissionDenied", err)
	}
}

type treestoreBackedRepo struct {
	storage.RepositoryStore
	trees       *treestore.Store
	commitTrees map[string]string
}

func (r *treestoreBackedRepo) RootTreeForCommit(ctx context.Context, commitID string) (string, error) {
	if id, ok := r.commitTrees[commitID]; ok {
		return id, nil
	}
	return r.RepositoryStore.RootTreeForCommit(ctx, commitID)
}

func (r *treestoreBackedRepo) ReadSubtreeAtTree(ctx context.Context, rootTreeID, p string, opts storage.SubtreeOptions) (*storage.SubtreeResult, error) {
	res, err := r.trees.ReadSubtree(ctx, rootTreeID, p, treestore.SubtreeOptions{
		MaxDepth:       opts.MaxDepth,
		MaxNodes:       opts.MaxNodes,
		MaxEntries:     opts.MaxEntries,
		ExcludeTreeIDs: opts.ExcludeTreeIDs,
		PathFilter:     opts.PathFilter,
	})
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, storage.ErrNotFound
	}
	if errors.Is(err, treestore.ErrNotDirectory) {
		return nil, fmt.Errorf("%w: %s is not a directory", storage.ErrInvalid, p)
	}
	if err != nil {
		return nil, err
	}
	out := &storage.SubtreeResult{
		Nodes:     make([]storage.SubtreeNode, len(res.Nodes)),
		Truncated: res.Truncated,
	}
	for i, n := range res.Nodes {
		entries := make([]storage.TreeEntry, len(n.Entries))
		for j, e := range n.Entries {
			entries[j] = storage.TreeEntry{
				Path:        e.Path,
				Name:        e.Name,
				Kind:        e.Kind,
				Mode:        e.Mode,
				TreeID:      e.TreeID,
				BlobID:      e.BlobID,
				ContentHash: e.ContentHash,
				Size:        e.Size,
			}
		}
		out.Nodes[i] = storage.SubtreeNode{
			Path:      n.Path,
			TreeID:    n.TreeID,
			Entries:   entries,
			Truncated: n.Truncated,
		}
	}
	return out, nil
}

func TestReadTreesWithRealTreeStore(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newMemoryHandlers()
	ts := treestore.New(mem.Objects)
	if err := ts.EnsureEmptyRoot(ctx); err != nil {
		t.Fatal(err)
	}

	root1, err := ts.ApplyEdits(ctx, treestore.EmptyRootID(), []treestore.FileEdit{
		{Op: "upsert", Path: "/acme/public/pkg/a.go", File: &treestore.FileEntry{Path: "/acme/public/pkg/a.go", BlobID: "b1", ContentHash: "sha256:11", Mode: 0o100644, Size: 5}},
		{Op: "upsert", Path: "/acme/public/pkg/sub/b.go", File: &treestore.FileEntry{Path: "/acme/public/pkg/sub/b.go", BlobID: "b2", ContentHash: "sha256:22", Mode: 0o100644, Size: 6}},
		{Op: "upsert", Path: "/acme/private/secret.txt", File: &treestore.FileEntry{Path: "/acme/private/secret.txt", BlobID: "b3", ContentHash: "sha256:33", Mode: 0o100644, Size: 7}},
	})
	if err != nil {
		t.Fatal(err)
	}
	root2, err := ts.ApplyEdits(ctx, root1, []treestore.FileEdit{
		{Op: "upsert", Path: "/acme/private/secret.txt", File: &treestore.FileEntry{Path: "/acme/private/secret.txt", BlobID: "b4", ContentHash: "sha256:44", Mode: 0o100644, Size: 9}},
	})
	if err != nil {
		t.Fatal(err)
	}

	publicSlice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "public"}, []string{"/acme/public"}, "public")
	handlers.Repository.Repository = &treestoreBackedRepo{
		RepositoryStore: mem.Repository,
		trees:           ts,
		commitTrees: map[string]string{
			"c1": root1,
			"c2": root2,
		},
	}

	r1, err := handlers.Repository.ReadTrees(ctx, &corev1.ReadTreesRequest{
		Slice:    publicSlice.Ref,
		CommitId: "c1",
		Path:     "/",
		MaxDepth: 4,
	})
	if err != nil {
		t.Fatalf("ReadTrees c1: %v", err)
	}
	r2, err := handlers.Repository.ReadTrees(ctx, &corev1.ReadTreesRequest{
		Slice:    publicSlice.Ref,
		CommitId: "c2",
		Path:     "/",
		MaxDepth: 4,
	})
	if err != nil {
		t.Fatalf("ReadTrees c2: %v", err)
	}
	if len(r1.GetTrees()) != 5 || len(r2.GetTrees()) != 5 {
		t.Fatalf("expected 5 public trees, got %d and %d", len(r1.GetTrees()), len(r2.GetTrees()))
	}
	for i := range r1.GetTrees() {
		if r1.GetTrees()[i].GetTreeId() != r2.GetTrees()[i].GetTreeId() {
			t.Fatalf("tree %q changed TreeId across hidden private edit: %q vs %q",
				r1.GetTrees()[i].GetPath(), r1.GetTrees()[i].GetTreeId(), r2.GetTrees()[i].GetTreeId())
		}
	}
}
