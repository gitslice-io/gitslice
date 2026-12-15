package codeintel

import (
	"context"
	"errors"
	"io/fs"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	internalcodeintel "gitslice.io/gitslice/server/internal/codeintel"
	"gitslice.io/gitslice/server/storage"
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

func TestDeleteCodeIntelIndexDeletesR2Objects(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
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

	sym := "scip-go gomod example.com/app v0.1.0 pkg/Run()."
	scipBytes := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "pkg/run.go",
				Language:     "go",
				Symbols: []internalcodeintel.SCIPSymbolInfo{
					{Symbol: sym, Kind: 17, DisplayName: "Run"},
				},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 9, Symbol: sym, SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
		},
	})

	idx1, err := svc.IngestSCIPIndex(ctx, slice, "commit_1", "", "", "", scipBytes, "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex idx1: %v", err)
	}
	idx2, err := svc.IngestSCIPIndex(ctx, slice, "commit_2", "", "", "", scipBytes, "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex idx2: %v", err)
	}

	root1 := internalcodeintel.RootObjectKey(slice.GetId(), idx1.GetId())
	root2 := internalcodeintel.RootObjectKey(slice.GetId(), idx2.GetId())

	assertObjectExists := func(key string, wantExists bool) {
		t.Helper()
		rc, err := mem.Objects.Get(ctx, key, 0, 0)
		if wantExists {
			if err != nil {
				t.Fatalf("expected object %s to exist, got err=%v", key, err)
			}
			_ = rc.Close()
			return
		}
		if err == nil {
			_ = rc.Close()
			t.Fatalf("expected object %s to be deleted, but it still exists", key)
		}
		if !errors.Is(err, storage.ErrNotFound) && !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected not-found for %s, got %v", key, err)
		}
	}

	assertObjectExists(root1+"/index.pack", true)
	assertObjectExists(root1+"/manifest.json.gz", true)
	assertObjectExists(root2+"/index.pack", true)
	assertObjectExists(root2+"/manifest.json.gz", true)

	if _, err := svc.DeleteCodeIntelIndex(ctx, &corev1.DeleteCodeIntelIndexRequest{Id: idx1.GetId()}); err != nil {
		t.Fatalf("DeleteCodeIntelIndex: %v", err)
	}

	assertObjectExists(root1+"/index.pack", false)
	assertObjectExists(root1+"/manifest.json.gz", false)
	assertObjectExists(root2+"/index.pack", true)
	assertObjectExists(root2+"/manifest.json.gz", true)
}

func TestIngestSCIPIndexPrunesSupersededPerIndexer(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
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

	makeSCIP := func(tool, file string) []byte {
		sym := tool + " pkg/Run()."
		return internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
			Metadata: internalcodeintel.SCIPMetadata{ToolName: tool, ToolVersion: "0.1.0"},
			Documents: []internalcodeintel.SCIPDocument{{
				RelativePath: file,
				Language:     "go",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: sym, Kind: 17, DisplayName: "Run"}},
				Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 4, Symbol: sym, SymbolRoles: internalcodeintel.RoleDefinition}},
			}},
		})
	}

	// Upload 1 TypeScript index and 5 Go indexes; only the newest 3 Go indexes +
	// the 1 TypeScript index should remain.
	tsIdx, err := svc.IngestSCIPIndex(ctx, slice, "commit_ts", "", "", "", makeSCIP("scip-typescript", "web/app.ts"), "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex ts: %v", err)
	}
	goIDs := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		idx, err := svc.IngestSCIPIndex(ctx, slice, "commit_go_"+string(rune('a'+i)), "", "", "", makeSCIP("scip-go", "pkg/run.go"), "user_alice", nil)
		if err != nil {
			t.Fatalf("IngestSCIPIndex go[%d]: %v", i, err)
		}
		goIDs = append(goIDs, idx.GetId())
	}

	listed, err := svc.ListCodeIntelIndexes(ctx, &corev1.ListCodeIntelIndexesRequest{Slice: slice.GetRef()})
	if err != nil {
		t.Fatalf("ListCodeIntelIndexes: %v", err)
	}
	gotIDs := map[string]bool{}
	for _, idx := range listed.GetIndexes() {
		gotIDs[idx.GetId()] = true
	}
	if len(gotIDs) != maxRetainedIndexesPerSliceIndexer+1 {
		t.Fatalf("retained index count = %d, want %d (%v)", len(gotIDs), maxRetainedIndexesPerSliceIndexer+1, gotIDs)
	}
	if !gotIDs[tsIdx.GetId()] {
		t.Fatalf("expected scip-typescript index %s to be preserved", tsIdx.GetId())
	}
	for i, id := range goIDs {
		root := internalcodeintel.RootObjectKey(slice.GetId(), id)
		rc, getErr := mem.Objects.Get(ctx, root+"/index.pack", 0, 0)
		if getErr == nil {
			_ = rc.Close()
		}
		shouldKeep := i >= len(goIDs)-maxRetainedIndexesPerSliceIndexer
		if shouldKeep {
			if !gotIDs[id] || getErr != nil {
				t.Fatalf("expected recent go index[%d] %s to be retained (listed=%v, getErr=%v)", i, id, gotIDs[id], getErr)
			}
		} else {
			if gotIDs[id] || getErr == nil {
				t.Fatalf("expected superseded go index[%d] %s to be pruned (listed=%v, getErr=%v)", i, id, gotIDs[id], getErr)
			}
		}
	}
}
