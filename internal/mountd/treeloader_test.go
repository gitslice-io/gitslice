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

// Compile-time check that corev1.RepositoryServiceClient satisfies DirectoryLister.
var _ DirectoryLister = (corev1.RepositoryServiceClient)(nil)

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
