package cli

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type fakeCheckoutRepoServer struct {
	corev1.UnimplementedRepositoryServiceServer

	mu      sync.Mutex
	handler func(req *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error
	reqs    []*corev1.CheckoutRequest
}

func (s *fakeCheckoutRepoServer) Checkout(req *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	h := s.handler
	s.mu.Unlock()
	return h(req, stream)
}

func startFakeCheckoutConn(t *testing.T, srv *fakeCheckoutRepoServer) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestReceiveCheckoutListingCacheHitDecodesOnce(t *testing.T) {
	t.Setenv("GS_LISTING_CACHE", "")
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	slice := &corev1.Slice{
		Id:             "slice-hit-1",
		Ref:            ref,
		DefinitionHash: "defhash-a",
		Definition:     &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
	}
	commit1 := "sha256:1111111111111111"
	commit2 := "sha256:2222222222222222"
	cachedEntries := []*corev1.TreeEntry{
		{Path: "/acme/app/a.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: 10, ContentHash: "sha256:aaa"},
		{Path: "/acme/app/b.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: 20, ContentHash: "sha256:bbb"},
	}

	// Populate cache with commit1.
	workspace.RememberListingRef(cache, ref, slice)
	workspace.WriteCachedListing(cache, slice, commit1, cachedEntries)

	var decodes atomic.Int32
	restore := workspace.SetListingCacheUnmarshalHookForTest(func() { decodes.Add(1) })
	defer restore()

	// 1. Exact cache hit: server sends header with commit1; client must read and
	// decode the cached listing AT MOST ONCE.
	srv := &fakeCheckoutRepoServer{
		handler: func(req *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error {
			if err := stream.Send(&corev1.CheckoutResponse{
				Part: &corev1.CheckoutResponse_Header{
					Header: &corev1.CheckoutHeader{
						Slice:    slice,
						CommitId: commit1,
						Delta:    req.GetSinceCommitId() == commit1 && req.GetSinceDefinitionHash() == slice.GetDefinitionHash(),
					},
				},
			}); err != nil {
				return err
			}
			// Wait for client cancel (cache hit) or return.
			<-stream.Context().Done()
			return nil
		},
	}
	conn := startFakeCheckoutConn(t, srv)

	got, err := receiveCheckoutListing(context.Background(), conn, ref, cache)
	if err != nil {
		t.Fatalf("receiveCheckoutListing cache hit: %v", err)
	}
	if !got.FromListingCache {
		t.Fatal("expected fromListingCache=true on cache hit")
	}
	if len(got.Entries) != 2 {
		t.Fatalf("entries len = %d, want 2", len(got.Entries))
	}
	if n := decodes.Load(); n != 1 {
		t.Fatalf("listing cache decoded %d times on cache hit, want exactly 1", n)
	}

	// 2. Delta update: server sends delta from commit1 -> commit2; client must
	// decode commit1 base AT MOST ONCE and apply the delta.
	decodes.Store(0)
	srv.mu.Lock()
	srv.handler = func(req *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error {
		if req.GetSinceCommitId() != commit1 {
			t.Errorf("delta req.SinceCommitId = %q, want %q", req.GetSinceCommitId(), commit1)
		}
		if err := stream.Send(&corev1.CheckoutResponse{
			Part: &corev1.CheckoutResponse_Header{
				Header: &corev1.CheckoutHeader{Slice: slice, CommitId: commit2, Delta: true},
			},
		}); err != nil {
			return err
		}
		if err := stream.Send(&corev1.CheckoutResponse{
			Part: &corev1.CheckoutResponse_Removed{
				Removed: &corev1.CheckoutRemoved{Paths: []string{"/acme/app/b.go"}},
			},
		}); err != nil {
			return err
		}
		return stream.Send(&corev1.CheckoutResponse{
			Part: &corev1.CheckoutResponse_Entries{
				Entries: &corev1.CheckoutEntries{
					Entries: []*corev1.TreeEntry{
						{Path: "/acme/app/c.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: 30, ContentHash: "sha256:ccc"},
					},
				},
			},
		})
	}
	srv.mu.Unlock()

	gotDelta, err := receiveCheckoutListing(context.Background(), conn, ref, cache)
	if err != nil {
		t.Fatalf("receiveCheckoutListing delta: %v", err)
	}
	if gotDelta.FromListingCache {
		t.Fatal("expected fromListingCache=false on delta")
	}
	if n := decodes.Load(); n != 1 {
		t.Fatalf("listing cache decoded %d times on delta, want exactly 1", n)
	}
	if len(gotDelta.Entries) != 2 || gotDelta.Entries[0].GetPath() != "/acme/app/a.go" || gotDelta.Entries[1].GetPath() != "/acme/app/c.go" {
		t.Fatalf("unexpected delta entries: %v", gotDelta.Entries)
	}

	// 3. Full listing miss (definition changed, server sends Delta=false):
	// client must NOT decode the stale cached listing at all (0 decodes).
	decodes.Store(0)
	sliceV2 := &corev1.Slice{
		Id:             slice.GetId(),
		Ref:            ref,
		DefinitionHash: "defhash-b",
		Definition:     &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
	}
	srv.mu.Lock()
	srv.handler = func(req *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error {
		if err := stream.Send(&corev1.CheckoutResponse{
			Part: &corev1.CheckoutResponse_Header{
				Header: &corev1.CheckoutHeader{Slice: sliceV2, CommitId: commit2, Delta: false},
			},
		}); err != nil {
			return err
		}
		return stream.Send(&corev1.CheckoutResponse{
			Part: &corev1.CheckoutResponse_Entries{
				Entries: &corev1.CheckoutEntries{Entries: cachedEntries[:1]},
			},
		})
	}
	srv.mu.Unlock()

	gotFull, err := receiveCheckoutListing(context.Background(), conn, ref, cache)
	if err != nil {
		t.Fatalf("receiveCheckoutListing full fallback: %v", err)
	}
	if n := decodes.Load(); n != 0 {
		t.Fatalf("listing cache decoded %d times on full fallback, want 0", n)
	}
	if len(gotFull.Entries) != 1 {
		t.Fatalf("full fallback entries len = %d, want 1", len(gotFull.Entries))
	}

	// 4. Corrupt cached listing with Delta=true: client drops the corrupt file
	// and retries without SinceCommitId to recover cleanly.
	corruptFiles, _ := filepath.Glob(filepath.Join(cache.Root(), "listings", slice.GetId(), "*.pb"))
	for _, f := range corruptFiles {
		if err := os.WriteFile(f, []byte("not-valid-protobuf-or-json\xff\xff\xff"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var attempts atomic.Int32
	srv.mu.Lock()
	srv.handler = func(req *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error {
		n := attempts.Add(1)
		if n == 1 && req.GetSinceCommitId() != "" {
			if err := stream.Send(&corev1.CheckoutResponse{
				Part: &corev1.CheckoutResponse_Header{
					Header: &corev1.CheckoutHeader{Slice: sliceV2, CommitId: "sha256:3333333333333333", Delta: true},
				},
			}); err != nil {
				return err
			}
			<-stream.Context().Done()
			return nil
		}
		if req.GetSinceCommitId() != "" {
			t.Errorf("retry after corrupt cache should omit SinceCommitId, got %q", req.GetSinceCommitId())
		}
		if err := stream.Send(&corev1.CheckoutResponse{
			Part: &corev1.CheckoutResponse_Header{
				Header: &corev1.CheckoutHeader{Slice: sliceV2, CommitId: "sha256:3333333333333333", Delta: false},
			},
		}); err != nil {
			return err
		}
		return stream.Send(&corev1.CheckoutResponse{
			Part: &corev1.CheckoutResponse_Entries{
				Entries: &corev1.CheckoutEntries{Entries: cachedEntries},
			},
		})
	}
	srv.mu.Unlock()

	gotRecovered, err := receiveCheckoutListing(context.Background(), conn, ref, cache)
	if err != nil {
		t.Fatalf("receiveCheckoutListing corrupt recovery: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2 (delta attempt + full retry)", attempts.Load())
	}
	if len(gotRecovered.Entries) != 2 {
		t.Fatalf("recovered entries len = %d, want 2", len(gotRecovered.Entries))
	}
}
