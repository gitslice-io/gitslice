package worktree

import (
	"context"
	"io"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeCheckoutStream struct {
	grpc.ClientStream
	msgs []*corev1.CheckoutResponse
	idx  int
	err  error
}

func (s *fakeCheckoutStream) Recv() (*corev1.CheckoutResponse, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.idx >= len(s.msgs) {
		return nil, io.EOF
	}
	m := s.msgs[s.idx]
	s.idx++
	return m, nil
}

type fakeRemoteRepoClient struct {
	corev1.RepositoryServiceClient
	checkoutMsgs       []*corev1.CheckoutResponse
	checkoutErr        error
	checkoutRecvErr    error
	listEntries        []*corev1.TreeEntry
	checkoutCalls      atomic.Int32
	listDirectoryCalls atomic.Int32
	lastCheckoutReq    *corev1.CheckoutRequest
}

func (c *fakeRemoteRepoClient) Checkout(_ context.Context, req *corev1.CheckoutRequest, _ ...grpc.CallOption) (corev1.RepositoryService_CheckoutClient, error) {
	c.checkoutCalls.Add(1)
	c.lastCheckoutReq = req
	if c.checkoutErr != nil {
		return nil, c.checkoutErr
	}
	return &fakeCheckoutStream{msgs: c.checkoutMsgs, err: c.checkoutRecvErr}, nil
}

func (c *fakeRemoteRepoClient) ListDirectory(_ context.Context, _ *corev1.ListDirectoryRequest, _ ...grpc.CallOption) (*corev1.ListDirectoryResponse, error) {
	c.listDirectoryCalls.Add(1)
	return &corev1.ListDirectoryResponse{
		Entries:   c.listEntries,
		Recursive: true,
	}, nil
}

func TestRemoteWorkspaceFilesUsesStreamingCheckout(t *testing.T) {
	repo := &fakeRemoteRepoClient{
		checkoutMsgs: []*corev1.CheckoutResponse{
			{Part: &corev1.CheckoutResponse_Header{Header: &corev1.CheckoutHeader{CommitId: "c1"}}},
			{Part: &corev1.CheckoutResponse_Entries{Entries: &corev1.CheckoutEntries{
				Entries: []*corev1.TreeEntry{
					{Path: "/acme/app/a.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, ContentHash: "sha256:aaa", Mode: 0o100644, Size: 10},
					{Path: "/acme/app/dir", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY, Mode: 0o040000},
				},
			}}},
		},
	}
	ws := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
	}
	files, err := RemoteWorkspaceFiles(context.Background(), repo, ws, "c1")
	if err != nil {
		t.Fatalf("RemoteWorkspaceFiles: %v", err)
	}
	if repo.checkoutCalls.Load() != 1 {
		t.Fatalf("Checkout calls = %d, want 1", repo.checkoutCalls.Load())
	}
	if repo.listDirectoryCalls.Load() != 0 {
		t.Fatalf("ListDirectory calls = %d, want 0 when Checkout succeeds", repo.listDirectoryCalls.Load())
	}
	if repo.lastCheckoutReq == nil || repo.lastCheckoutReq.GetIncludeContent() {
		t.Fatalf("Checkout request must set IncludeContent=false, got %+v", repo.lastCheckoutReq)
	}
	if len(files) != 1 || files["/acme/app/a.go"].ContentHash != "sha256:aaa" {
		t.Fatalf("unexpected files: %+v", files)
	}
}

func TestRemoteWorkspaceFilesFallsBackToListDirectoryOnUnimplemented(t *testing.T) {
	repo := &fakeRemoteRepoClient{
		checkoutRecvErr: grpcstatus.Error(codes.Unimplemented, "no checkout"),
		listEntries: []*corev1.TreeEntry{
			{Path: "/acme/app/b.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, ContentHash: "sha256:bbb", Mode: 0o100644, Size: 20},
		},
	}
	ws := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
	}
	files, err := RemoteWorkspaceFiles(context.Background(), repo, ws, "c1")
	if err != nil {
		t.Fatalf("RemoteWorkspaceFiles fallback: %v", err)
	}
	if repo.checkoutCalls.Load() != 1 {
		t.Fatalf("Checkout calls = %d, want 1", repo.checkoutCalls.Load())
	}
	if repo.listDirectoryCalls.Load() != 1 {
		t.Fatalf("ListDirectory calls = %d, want 1", repo.listDirectoryCalls.Load())
	}
	if len(files) != 1 || files["/acme/app/b.go"].ContentHash != "sha256:bbb" {
		t.Fatalf("unexpected files: %+v", files)
	}
}
