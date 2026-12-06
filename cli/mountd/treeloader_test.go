package mountd

import (
	"context"
	"errors"
	"io/fs"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
)

// Compile-time check that corev1.RepositoryServiceClient satisfies both
// DirectoryLister and SubtreeReader.
var (
	_ DirectoryLister = (corev1.RepositoryServiceClient)(nil)
	_ SubtreeReader   = (corev1.RepositoryServiceClient)(nil)
)

// Compile-time check that RPCTreeLoader matches the lazyfs.TreeLoader contract.
var _ interface {
	ListDir(ctx context.Context, commitID, dirPath string) ([]lazyfs.BaseEntry, error)
} = (*RPCTreeLoader)(nil)

type fakeDirectoryLister struct {
	mu       sync.Mutex
	requests []*corev1.ListDirectoryRequest
	authVals []string
	handler  func(ctx context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error)
}

func (f *fakeDirectoryLister) ListDirectory(ctx context.Context, req *corev1.ListDirectoryRequest, _ ...grpc.CallOption) (*corev1.ListDirectoryResponse, error) {
	f.mu.Lock()
	f.requests = append(f.requests, &corev1.ListDirectoryRequest{
		CommitId:  req.GetCommitId(),
		Path:      req.GetPath(),
		Cursor:    req.GetCursor(),
		PageSize:  req.GetPageSize(),
		Slice:     req.GetSlice(),
		Recursive: req.GetRecursive(),
	})
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			f.authVals = append(f.authVals, vals[0])
		}
	}
	handler := f.handler
	f.mu.Unlock()
	return handler(ctx, req)
}

func TestRPCTreeLoaderPaginationConversionAndAuth(t *testing.T) {
	var calls int
	fake := &fakeDirectoryLister{
		handler: func(ctx context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
			calls++
			if req.GetRecursive() {
				t.Errorf("ListDirectory requested recursive=true, want false")
			}
			switch req.GetCursor() {
			case "":
				return &corev1.ListDirectoryResponse{
					Entries: []*corev1.TreeEntry{
						{Path: "/acme/app/sub", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY, Mode: 0o040000},
						{Path: "/acme/app/main.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: 128, ContentHash: "sha256:aaa"},
						// Reserved .gs entries must be filtered out defensively.
						{Path: "/acme/app/.gs/secret", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: 10, ContentHash: "sha256:bad"},
					},
					NextCursor: "page-2",
				}, nil
			case "page-2":
				return &corev1.ListDirectoryResponse{
					Entries: []*corev1.TreeEntry{
						{Path: "/acme/app/run.sh", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100755, Size: 64, ContentHash: "sha256:bbb"},
						{Path: "/acme/app/link", Kind: corev1.EntryKind_ENTRY_KIND_SYMLINK, Mode: 0o120000, Size: 7, ContentHash: "sha256:ccc", SymlinkTarget: "main.go"},
					},
					NextCursor: "",
				}, nil
			default:
				return nil, grpcstatus.Errorf(codes.InvalidArgument, "unexpected cursor %q", req.GetCursor())
			}
		},
	}

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	loader := NewRPCTreeLoader(
		fake,
		sliceRef,
		WithTreeLoaderPageSize(2),
		WithTreeLoaderAuth(func(ctx context.Context) (context.Context, error) {
			return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer test-token")), nil
		}),
	)

	entries, err := loader.ListDir(context.Background(), "commit-123", "/acme/app/")
	if err != nil {
		t.Fatalf("ListDir failed: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 paginated RPC calls, got %d", calls)
	}
	if len(entries) != 4 {
		t.Fatalf("got %d entries, want 4: %+v", len(entries), entries)
	}
	if entries[0].Path != "/acme/app/sub" || entries[0].Kind != lazyfs.KindDir {
		t.Fatalf("entry[0] = %+v, want dir /acme/app/sub", entries[0])
	}
	if entries[1].Path != "/acme/app/main.go" || entries[1].Kind != lazyfs.KindFile || entries[1].ContentHash != "sha256:aaa" || entries[1].Size != 128 {
		t.Fatalf("entry[1] = %+v", entries[1])
	}
	if entries[2].Path != "/acme/app/run.sh" || entries[2].Mode != 0o100755 {
		t.Fatalf("entry[2] = %+v", entries[2])
	}
	if entries[3].Path != "/acme/app/link" || entries[3].Kind != lazyfs.KindSymlink || entries[3].Target != "main.go" {
		t.Fatalf("entry[3] = %+v", entries[3])
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.requests) != 2 || fake.requests[0].GetPath() != "/acme/app" || fake.requests[0].GetCommitId() != "commit-123" || fake.requests[0].GetSlice().GetSlice() != "app" || fake.requests[0].GetPageSize() != 2 {
		t.Fatalf("unexpected RPC requests: %+v", fake.requests)
	}
	if len(fake.authVals) != 2 || fake.authVals[0] != "Bearer test-token" {
		t.Fatalf("auth metadata = %v, want Bearer test-token on every page", fake.authVals)
	}
}

func TestRPCTreeLoaderRetriesUnavailableMapsNotFoundAndRejectsBadInputs(t *testing.T) {
	// 1. Retries transient Unavailable.
	attempts := 0
	fakeRetry := &fakeDirectoryLister{
		handler: func(ctx context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
			attempts++
			if attempts == 1 {
				return nil, grpcstatus.Error(codes.Unavailable, "transient blip")
			}
			return &corev1.ListDirectoryResponse{
				Entries: []*corev1.TreeEntry{{Path: "/a.txt", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, ContentHash: "sha256:1"}},
			}, nil
		},
	}
	loader := NewRPCTreeLoader(fakeRetry, nil, WithTreeLoaderRetryBackoff([]time.Duration{time.Millisecond}))
	got, err := loader.ListDir(context.Background(), "c1", "/")
	if err != nil || len(got) != 1 || attempts != 2 {
		t.Fatalf("retry result = (%+v, %v), attempts=%d", got, err, attempts)
	}

	// 2. Maps gRPC NotFound to fs.ErrNotExist.
	fakeNotFound := &fakeDirectoryLister{
		handler: func(ctx context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
			return nil, grpcstatus.Error(codes.NotFound, "no such dir")
		},
	}
	if _, err := NewRPCTreeLoader(fakeNotFound, nil).ListDir(context.Background(), "c1", "/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("NotFound err = %v, want fs.ErrNotExist", err)
	}

	// 3. Detects stalled pagination cursor.
	fakeStalled := &fakeDirectoryLister{
		handler: func(ctx context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
			return &corev1.ListDirectoryResponse{NextCursor: "stuck"}, nil
		},
	}
	if _, err := NewRPCTreeLoader(fakeStalled, nil).ListDir(context.Background(), "c1", "/"); err == nil {
		t.Fatal("expected error for stalled pagination cursor")
	}

	// 4. Rejects invalid / traversal / .gs paths without calling RPC.
	rpcCalled := false
	fakeGuard := &fakeDirectoryLister{
		handler: func(ctx context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
			rpcCalled = true
			return &corev1.ListDirectoryResponse{}, nil
		},
	}
	guardLoader := NewRPCTreeLoader(fakeGuard, nil)
	for _, bad := range []string{"", "relative", "/a/../b", "/.gs", "/acme/.gs/state", "/a\x00b"} {
		if _, err := guardLoader.ListDir(context.Background(), "c1", bad); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("ListDir(%q) = %v, want fs.ErrInvalid", bad, err)
		}
	}
	if rpcCalled {
		t.Fatal("RPC must not be called for invalid directory paths")
	}
}

type fakeSubtreeClient struct {
	mu               sync.Mutex
	readTreesReqs    []*corev1.ReadTreesRequest
	listDirReqs      []*corev1.ListDirectoryRequest
	authVals         []string
	readTreesHandler func(ctx context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error)
	listDirHandler   func(ctx context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error)
}

func (f *fakeSubtreeClient) ReadTrees(ctx context.Context, req *corev1.ReadTreesRequest, _ ...grpc.CallOption) (*corev1.ReadTreesResponse, error) {
	f.mu.Lock()
	f.readTreesReqs = append(f.readTreesReqs, &corev1.ReadTreesRequest{
		Slice:          req.GetSlice(),
		CommitId:       req.GetCommitId(),
		Path:           req.GetPath(),
		MaxDepth:       req.GetMaxDepth(),
		MaxNodes:       req.GetMaxNodes(),
		ExcludeTreeIds: append([]string(nil), req.GetExcludeTreeIds()...),
	})
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			f.authVals = append(f.authVals, vals[0])
		}
	}
	handler := f.readTreesHandler
	f.mu.Unlock()
	return handler(ctx, req)
}

func (f *fakeSubtreeClient) ListDirectory(ctx context.Context, req *corev1.ListDirectoryRequest, _ ...grpc.CallOption) (*corev1.ListDirectoryResponse, error) {
	f.mu.Lock()
	f.listDirReqs = append(f.listDirReqs, &corev1.ListDirectoryRequest{
		CommitId:  req.GetCommitId(),
		Path:      req.GetPath(),
		Cursor:    req.GetCursor(),
		PageSize:  req.GetPageSize(),
		Slice:     req.GetSlice(),
		Recursive: req.GetRecursive(),
	})
	handler := f.listDirHandler
	f.mu.Unlock()
	if handler == nil {
		return nil, grpcstatus.Error(codes.Internal, "unexpected ListDirectory call")
	}
	return handler(ctx, req)
}

func TestRPCTreeLoaderPrefetchesSubtreeInSingleRoundTrip(t *testing.T) {
	fake := &fakeSubtreeClient{
		readTreesHandler: func(ctx context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
			if req.GetMaxDepth() != DefaultTreeLoaderPrefetchDepth {
				t.Errorf("ReadTrees max_depth = %d, want %d", req.GetMaxDepth(), DefaultTreeLoaderPrefetchDepth)
			}
			return &corev1.ReadTreesResponse{
				CommitId: req.GetCommitId(),
				Trees: []*corev1.TreeSnapshot{
					{
						Path:   "/pkg",
						TreeId: "sha256:pkg",
						Entries: []*corev1.TreeEntry{
							{Path: "/pkg/sub", Name: "sub", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY, Mode: lazyfs.ModeDir, TreeId: "sha256:sub"},
							{Path: "/pkg/root.go", Name: "root.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: lazyfs.ModeFile, Size: 10, ContentHash: "sha256:1"},
							// Reserved .gs path must be stripped.
							{Path: "/pkg/.gs/hidden", Name: ".gs", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: lazyfs.ModeFile, Size: 1},
						},
					},
					{
						Path:   "/pkg/sub",
						TreeId: "sha256:sub",
						Entries: []*corev1.TreeEntry{
							{Path: "/pkg/sub/leaf", Name: "leaf", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY, Mode: lazyfs.ModeDir, TreeId: "sha256:leaf"},
							{Path: "/pkg/sub/a.go", Name: "a.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: lazyfs.ModeFile, Size: 20, ContentHash: "sha256:2"},
						},
					},
					{
						Path:   "/pkg/sub/leaf",
						TreeId: "sha256:leaf",
						Entries: []*corev1.TreeEntry{
							{Path: "/pkg/sub/leaf/b.go", Name: "b.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: lazyfs.ModeFile, Size: 30, ContentHash: "sha256:3"},
						},
					},
				},
			}, nil
		},
	}

	loader := NewRPCTreeLoader(
		fake,
		&corev1.SliceRef{Account: "acme", Slice: "repo"},
		WithTreeLoaderAuth(func(ctx context.Context) (context.Context, error) {
			return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer pref-tok")), nil
		}),
	)

	// Opening /pkg fetches /pkg, /pkg/sub, and /pkg/sub/leaf in ONE RPC!
	pkgEntries, err := loader.ListDir(context.Background(), "c1", "/pkg")
	if err != nil {
		t.Fatalf("ListDir(/pkg): %v", err)
	}
	if len(pkgEntries) != 2 {
		t.Fatalf("got %d entries for /pkg, want 2: %+v", len(pkgEntries), pkgEntries)
	}

	// Subsequent calls for /pkg/sub and /pkg/sub/leaf hit local cache with ZERO extra RPCs!
	subEntries, err := loader.ListDir(context.Background(), "c1", "/pkg/sub")
	if err != nil {
		t.Fatalf("ListDir(/pkg/sub): %v", err)
	}
	if len(subEntries) != 2 {
		t.Fatalf("got %d entries for /pkg/sub, want 2: %+v", len(subEntries), subEntries)
	}
	leafEntries, err := loader.ListDir(context.Background(), "c1", "/pkg/sub/leaf")
	if err != nil {
		t.Fatalf("ListDir(/pkg/sub/leaf): %v", err)
	}
	if len(leafEntries) != 1 || leafEntries[0].Path != "/pkg/sub/leaf/b.go" {
		t.Fatalf("got leaf entries %+v, want [/pkg/sub/leaf/b.go]", leafEntries)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.readTreesReqs) != 1 {
		t.Fatalf("expected exactly 1 ReadTrees RPC, got %d", len(fake.readTreesReqs))
	}
	if len(fake.listDirReqs) != 0 {
		t.Fatalf("expected 0 ListDirectory RPCs, got %d", len(fake.listDirReqs))
	}
	if len(fake.authVals) != 1 || fake.authVals[0] != "Bearer pref-tok" {
		t.Fatalf("auth metadata = %v, want Bearer pref-tok", fake.authVals)
	}
}

func TestRPCTreeLoaderFallsBackToListDirectoryOnUnimplemented(t *testing.T) {
	fake := &fakeSubtreeClient{
		readTreesHandler: func(ctx context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
			return nil, grpcstatus.Error(codes.Unimplemented, "ReadTrees not implemented on older server")
		},
		listDirHandler: func(ctx context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
			return &corev1.ListDirectoryResponse{
				Entries: []*corev1.TreeEntry{
					{Path: req.GetPath() + "/file.txt", Name: "file.txt", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: lazyfs.ModeFile, Size: 5, ContentHash: "sha256:abc"},
				},
			}, nil
		},
	}

	loader := NewRPCTreeLoader(fake, &corev1.SliceRef{Account: "acme", Slice: "repo"})

	// First call attempts ReadTrees, gets Unimplemented, falls back cleanly to ListDirectory.
	entries1, err := loader.ListDir(context.Background(), "c1", "/pkg")
	if err != nil || len(entries1) != 1 || entries1[0].Path != "/pkg/file.txt" {
		t.Fatalf("first ListDir fallback = (%+v, %v)", entries1, err)
	}
	// Second call remembers Unimplemented and skips ReadTrees completely.
	entries2, err := loader.ListDir(context.Background(), "c1", "/other")
	if err != nil || len(entries2) != 1 || entries2[0].Path != "/other/file.txt" {
		t.Fatalf("second ListDir fallback = (%+v, %v)", entries2, err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.readTreesReqs) != 1 {
		t.Fatalf("expected ReadTrees attempted once before sticky fallback, got %d", len(fake.readTreesReqs))
	}
	if len(fake.listDirReqs) != 2 {
		t.Fatalf("expected 2 ListDirectory calls, got %d", len(fake.listDirReqs))
	}
}

func TestRPCTreeLoaderTruncatedTargetFallsBackAndBoundedCacheEvicts(t *testing.T) {
	// 1. If ReadTrees returns a truncated snapshot for the target dir, fall back
	// to paginated ListDirectory so we never return partial entries or cache them.
	fakeTrunc := &fakeSubtreeClient{
		readTreesHandler: func(ctx context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
			return &corev1.ReadTreesResponse{
				CommitId:  req.GetCommitId(),
				Truncated: true,
				Trees: []*corev1.TreeSnapshot{
					{
						Path:      "/huge",
						Truncated: true,
						Entries:   []*corev1.TreeEntry{{Path: "/huge/a.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: lazyfs.ModeFile}},
					},
				},
			}, nil
		},
		listDirHandler: func(ctx context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
			return &corev1.ListDirectoryResponse{
				Entries: []*corev1.TreeEntry{
					{Path: "/huge/a.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: lazyfs.ModeFile},
					{Path: "/huge/b.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: lazyfs.ModeFile},
				},
			}, nil
		},
	}
	truncLoader := NewRPCTreeLoader(fakeTrunc, nil)
	got, err := truncLoader.ListDir(context.Background(), "c1", "/huge")
	if err != nil || len(got) != 2 {
		t.Fatalf("truncated fallback got (%+v, %v), want 2 entries", got, err)
	}
	if truncLoader.CachedDirCount() != 0 {
		t.Fatalf("truncated snapshot must not be cached, cached=%d", truncLoader.CachedDirCount())
	}

	// 2. Bounded cache evicts oldest dirs and sends cached descendant tree IDs
	// in exclude_tree_ids on subsequent parent ReadTrees calls.
	fakeCache := &fakeSubtreeClient{
		readTreesHandler: func(ctx context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
			switch req.GetPath() {
			case "/a/child":
				return &corev1.ReadTreesResponse{
					CommitId: req.GetCommitId(),
					Trees: []*corev1.TreeSnapshot{
						{Path: "/a/child", TreeId: "sha256:child", Entries: []*corev1.TreeEntry{{Path: "/a/child/f.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: lazyfs.ModeFile}}},
					},
				}, nil
			case "/a":
				return &corev1.ReadTreesResponse{
					CommitId: req.GetCommitId(),
					Trees: []*corev1.TreeSnapshot{
						{Path: "/a", TreeId: "sha256:a", Entries: []*corev1.TreeEntry{{Path: "/a/child", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY, Mode: lazyfs.ModeDir, TreeId: "sha256:child"}}},
					},
				}, nil
			default:
				return &corev1.ReadTreesResponse{
					CommitId: req.GetCommitId(),
					Trees: []*corev1.TreeSnapshot{
						{Path: req.GetPath(), TreeId: "sha256:" + req.GetPath()},
					},
				}, nil
			}
		},
	}
	bounded := NewRPCTreeLoader(fakeCache, nil, WithTreeLoaderCacheCapacity(2), WithTreeLoaderPrefetchDepth(1))
	if _, err := bounded.ListDir(context.Background(), "c1", "/a/child"); err != nil {
		t.Fatal(err)
	}
	if _, err := bounded.ListDir(context.Background(), "c1", "/a"); err != nil {
		t.Fatal(err)
	}
	// Second request (/a) should have passed sha256:child in exclude_tree_ids!
	fakeCache.mu.Lock()
	if len(fakeCache.readTreesReqs) != 2 || len(fakeCache.readTreesReqs[1].GetExcludeTreeIds()) != 1 || fakeCache.readTreesReqs[1].GetExcludeTreeIds()[0] != "sha256:child" {
		t.Fatalf("expected exclude_tree_ids=[sha256:child], got %+v", fakeCache.readTreesReqs)
	}
	fakeCache.mu.Unlock()

	// Adding a 3rd dir must keep cache size bounded at 2.
	if _, err := bounded.ListDir(context.Background(), "c1", "/b"); err != nil {
		t.Fatal(err)
	}
	if bounded.CachedDirCount() != 2 {
		t.Fatalf("CachedDirCount = %d, want 2 (bounded LRU)", bounded.CachedDirCount())
	}

	// Different commitID must NOT return cached entries from c1.
	if _, err := bounded.ListDir(context.Background(), "c2", "/b"); err != nil {
		t.Fatal(err)
	}
	fakeCache.mu.Lock()
	if len(fakeCache.readTreesReqs) != 4 {
		t.Fatalf("expected separate RPC for commit c2, got %d total reqs", len(fakeCache.readTreesReqs))
	}
	fakeCache.mu.Unlock()
}

func TestRPCTreeLoaderReadTreesRetriesUnavailableAndMapsNotFound(t *testing.T) {
	attempts := 0
	fakeRetry := &fakeSubtreeClient{
		readTreesHandler: func(ctx context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
			attempts++
			if attempts == 1 {
				return nil, grpcstatus.Error(codes.Unavailable, "transient blip")
			}
			return &corev1.ReadTreesResponse{
				CommitId: req.GetCommitId(),
				Trees: []*corev1.TreeSnapshot{
					{Path: "/ok", TreeId: "sha256:ok"},
				},
			}, nil
		},
	}
	loader := NewRPCTreeLoader(fakeRetry, nil, WithTreeLoaderRetryBackoff([]time.Duration{time.Millisecond}))
	if _, err := loader.ListDir(context.Background(), "c1", "/ok"); err != nil || attempts != 2 {
		t.Fatalf("ReadTrees retry: err=%v attempts=%d, want nil/2", err, attempts)
	}

	fakeNF := &fakeSubtreeClient{
		readTreesHandler: func(ctx context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
			return nil, grpcstatus.Error(codes.NotFound, "missing")
		},
	}
	if _, err := NewRPCTreeLoader(fakeNF, nil).ListDir(context.Background(), "c1", "/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadTrees NotFound err = %v, want fs.ErrNotExist", err)
	}
}
