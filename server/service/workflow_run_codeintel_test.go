package service

import (
	"bytes"
	"context"
	"testing"

	"gitslice.io/gitslice/codeintel"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestPromoteStagedCodeIntelDeletesStagedObjectOnlyAfterSuccess(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	objs, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatalf("filesystem.New: %v", err)
	}

	sl := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")
	ciSvc := &CodeIntelService{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: objs,
	}
	wfRunSvc := &WorkflowRunService{
		Slices:    mem.Slices,
		CodeIntel: ciSvc,
		Tree:      TreeFiles{Objects: objs},
	}
	run := storage.WorkflowRunRecord{
		ID:     "run_123",
		Folder: "/acme/app",
	}

	// 1. Valid SCIP payload: promotion succeeds AND staged object is deleted.
	validSCIP := codeintel.EncodeSCIPIndex(&codeintel.SCIPIndex{
		Metadata: codeintel.SCIPMetadata{
			ToolName:    "scip-go",
			ToolVersion: "0.1.26",
		},
		Documents: []codeintel.SCIPDocument{
			{
				RelativePath: "main.go",
				Language:     "go",
				Symbols: []codeintel.SCIPSymbolInfo{
					{Symbol: "scip-go gomod acme 0.1.0 main/Run().", DisplayName: "Run"},
				},
				Occurrences: []codeintel.SCIPOccurrence{
					{StartLine: 1, StartCol: 5, EndLine: 1, EndCol: 8, Symbol: "scip-go gomod acme 0.1.0 main/Run().", SymbolRoles: codeintel.RoleDefinition},
				},
			},
		},
	})
	stagedKey := "staged-codeintel/acme/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := objs.Put(ctx, stagedKey, bytes.NewReader(validSCIP)); err != nil {
		t.Fatalf("Put valid staged SCIP: %v", err)
	}

	wfRunSvc.promoteStagedCodeIntel(ctx, run, storage.StagedCodeIntelRecord{
		SliceID:   sl.GetId(),
		CommitID:  "commit_ok",
		Indexer:   "scip-go",
		ObjectKey: stagedKey,
	})

	if _, err := objs.Get(ctx, stagedKey, 0, 0); err == nil {
		t.Fatalf("expected staged object %s to be deleted after successful promotion", stagedKey)
	}
	idxs, err := mem.CodeIntel.ListCodeIntelIndexes(ctx, sl.GetId(), "", 10)
	if err != nil || len(idxs) != 1 {
		t.Fatalf("expected 1 promoted codeintel index, got len=%d err=%v", len(idxs), err)
	}

	// 2. Empty/invalid SCIP payload: IngestSCIPIndex fails -> staged object MUST NOT be deleted!
	badKey := "staged-codeintel/acme/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := objs.Put(ctx, badKey, bytes.NewReader([]byte{})); err != nil {
		t.Fatalf("Put invalid staged SCIP: %v", err)
	}
	wfRunSvc.promoteStagedCodeIntel(ctx, run, storage.StagedCodeIntelRecord{
		SliceID:   sl.GetId(),
		CommitID:  "commit_bad",
		Indexer:   "scip-go",
		ObjectKey: badKey,
	})
	rc, err := objs.Get(ctx, badKey, 0, 0)
	if err != nil {
		t.Fatalf("expected staged object %s to remain when promotion fails, err=%v", badKey, err)
	}
	_ = rc.Close()
}
