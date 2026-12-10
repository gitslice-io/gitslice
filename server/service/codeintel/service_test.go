package codeintel

import (
	"context"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var _ Ingester = (*Service)(nil)

func TestServiceValidationAndListEmpty(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	if _, err := svc.ResolveSymbol(ctx, &corev1.ResolveSymbolRequest{
		Slice: slice.GetRef(),
		Path:  "/acme/app/main.go",
		Line:  0,
		Col:   1,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("ResolveSymbol invalid line = %v, want InvalidArgument", err)
	}

	listed, err := svc.ListCodeIntelIndexes(ctx, &corev1.ListCodeIntelIndexesRequest{
		Slice: slice.GetRef(),
	})
	if err != nil {
		t.Fatalf("ListCodeIntelIndexes: %v", err)
	}
	if len(listed.GetIndexes()) != 0 {
		t.Fatalf("expected 0 indexes, got %d", len(listed.GetIndexes()))
	}

	if _, err := svc.IngestSCIPIndex(ctx, slice, "commit_1", "", "", "", nil, "user_alice", nil); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("IngestSCIPIndex empty data = %v, want InvalidArgument", err)
	}
}
