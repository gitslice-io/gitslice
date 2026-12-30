package mcpserver

import (
	"context"
	"encoding/json"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type fakeCodeIntelClient struct {
	lastReq       *corev1.ResolveSymbolRequest
	resp          *corev1.ResolveSymbolResponse
	lastSearchReq *corev1.SearchSymbolsRequest
	searchResp    *corev1.SearchSymbolsResponse
}

func (f *fakeCodeIntelClient) GetFileCodeIntel(_ context.Context, _ *corev1.GetFileCodeIntelRequest) (*corev1.GetFileCodeIntelResponse, error) {
	return &corev1.GetFileCodeIntelResponse{}, nil
}

func (f *fakeCodeIntelClient) ResolveSymbol(_ context.Context, req *corev1.ResolveSymbolRequest) (*corev1.ResolveSymbolResponse, error) {
	f.lastReq = req
	return f.resp, nil
}

func (f *fakeCodeIntelClient) SearchSymbols(_ context.Context, req *corev1.SearchSymbolsRequest) (*corev1.SearchSymbolsResponse, error) {
	f.lastSearchReq = req
	if f.searchResp != nil {
		return f.searchResp, nil
	}
	return &corev1.SearchSymbolsResponse{}, nil
}

func (f *fakeCodeIntelClient) AnalyzeChangesetImpact(_ context.Context, req *corev1.AnalyzeChangesetImpactRequest) (*corev1.AnalyzeChangesetImpactResponse, error) {
	return &corev1.AnalyzeChangesetImpactResponse{
		ChangesetId:           req.GetChangesetId(),
		PublicApiChangedFiles: 1,
		PublicApiChangeCount:  1,
		Coverage: &corev1.ImpactCoverage{
			AnalysisState: "complete",
			Precision:     "precise",
		},
	}, nil
}

func (f *fakeCodeIntelClient) GetCodeMap(_ context.Context, req *corev1.GetCodeMapRequest) (*corev1.GetCodeMapResponse, error) {
	return &corev1.GetCodeMapResponse{
		CommitId:      "sha256:abc123",
		PathPrefix:    req.GetPathPrefix(),
		Precision:     "precise",
		FilesReturned: 1,
		Files: []*corev1.CodeMapFile{
			{
				Path:      "/acme/app/pkg/work.go",
				Language:  "Go",
				Precision: "precise",
				Symbols: []*corev1.CodeMapSymbol{
					{Name: "DoWork", Kind: "function", Line: 10, Visibility: "public", Signature: "func DoWork() error"},
				},
			},
		},
	}, nil
}

type fakeCodeIntelSliceClient struct{}

func (fakeCodeIntelSliceClient) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	return &corev1.Slice{
		Id:  "sl_1",
		Ref: req.GetRef(),
		Definition: &corev1.SliceDefinition{
			IncludedPaths: []string{"/acme/app"},
		},
	}, nil
}

func TestCodeIntelMCPTools(t *testing.T) {
	fakeCI := &fakeCodeIntelClient{
		resp: &corev1.ResolveSymbolResponse{
			Precision:       "precise",
			IndexedCommitId: "sha256:abc123",
			IndexerName:     "scip-go",
			IndexerVersion:  "0.1.25",
			Symbol:          "scip-go gomod acme v0.1.0 pkg/DoWork().",
			DisplayName:     "DoWork",
			Kind:            "function",
			HoverMarkdown:   "```go\nfunc DoWork() error\n```",
			Definitions: []*corev1.CodeIntelLocation{
				{Path: "/acme/app/pkg/work.go", StartLine: 10, StartCol: 6, EndLine: 10, EndCol: 12, LinePreview: "func DoWork() error {"},
			},
			Implementations: []*corev1.CodeIntelLocation{},
			References: []*corev1.CodeIntelLocation{
				{Path: "/acme/app/main.go", StartLine: 4, StartCol: 2, EndLine: 4, EndCol: 8, LinePreview: "pkg.DoWork()"},
			},
			TotalReferences: 1,
		},
		searchResp: &corev1.SearchSymbolsResponse{
			CommitId:        "sha256:abc123",
			Precision:       "precise",
			IndexesSearched: 1,
			Symbols: []*corev1.CodeIntelSymbolHit{
				{
					Symbol:          "scip-go gomod acme v0.1.0 pkg/DoWork().",
					Name:            "DoWork",
					Kind:            "function",
					Path:            "/acme/app/pkg/work.go",
					StartLine:       10,
					StartCol:        6,
					EndLine:         10,
					EndCol:          12,
					Signature:       "func DoWork() error",
					TotalReferences: 1,
					Precision:       "precise",
					IndexerName:     "scip-go",
					IndexerVersion:  "0.1.25",
					IndexedCommitId: "sha256:abc123",
				},
			},
		},
	}

	b := NewBackend(BackendDeps{
		Slices:       fakeCodeIntelSliceClient{},
		CodeIntel:    fakeCI,
		DefaultSlice: "acme/app",
		ResolveSliceRef: func(_ context.Context, value string) (*corev1.SliceRef, error) {
			return &corev1.SliceRef{Account: "acme", Slice: "app"}, nil
		},
	})

	// 1. go_to_definition
	defRes, err := b.goToDefinition(context.Background(), json.RawMessage(`{"path":"main.go","line":4,"col":6}`))
	if err != nil {
		t.Fatalf("goToDefinition: %v", err)
	}
	if fakeCI.lastReq.GetPath() != "/acme/app/main.go" || fakeCI.lastReq.GetLine() != 4 || fakeCI.lastReq.GetCol() != 6 {
		t.Fatalf("unexpected ResolveSymbolRequest: %+v", fakeCI.lastReq)
	}
	defMap := defRes.(map[string]any)
	if defMap["precision"] != "precise" || defMap["display_name"] != "DoWork" {
		t.Fatalf("unexpected go_to_definition result: %+v", defMap)
	}

	// 2. symbol_hover
	hoverRes, err := b.symbolHover(context.Background(), json.RawMessage(`{"path":"/acme/app/main.go","line":4,"col":6}`))
	if err != nil {
		t.Fatalf("symbolHover: %v", err)
	}
	hoverMap := hoverRes.(map[string]any)
	if hoverMap["hover_markdown"] != "```go\nfunc DoWork() error\n```" || hoverMap["total_references"] != int32(1) {
		t.Fatalf("unexpected symbol_hover result: %+v", hoverMap)
	}

	// 3. Position-based find_references routes through CodeIntelService
	refRes, err := b.findReferences(context.Background(), json.RawMessage(`{"path":"main.go","line":4,"col":6,"max_results":25}`))
	if err != nil {
		t.Fatalf("findReferences(semantic): %v", err)
	}
	refMap := refRes.(map[string]any)
	if refMap["precision"] != "precise" || refMap["total_references"] != int32(1) {
		t.Fatalf("unexpected semantic find_references result: %+v", refMap)
	}

	// 4. find_symbols routes through CodeIntelService.SearchSymbols first
	symRes, err := b.findSymbols(context.Background(), json.RawMessage(`{"commit":"sha256:abc123","query":"DoWork","kind":"function"}`))
	if err != nil {
		t.Fatalf("findSymbols(codeintel): %v", err)
	}
	if fakeCI.lastSearchReq.GetQuery() != "DoWork" || fakeCI.lastSearchReq.GetKind() != "function" {
		t.Fatalf("unexpected SearchSymbolsRequest: %+v", fakeCI.lastSearchReq)
	}

	// 5. changeset_impact routes through CodeIntelService.AnalyzeChangesetImpact
	impRes, err := b.changesetImpact(context.Background(), json.RawMessage(`{"changeset_id":"cs_123"}`))
	if err != nil {
		t.Fatalf("changesetImpact: %v", err)
	}
	impProto := impRes.(*corev1.AnalyzeChangesetImpactResponse)
	if impProto.GetChangesetId() != "cs_123" || impProto.GetPublicApiChangeCount() != 1 {
		t.Fatalf("unexpected changeset_impact result: %+v", impProto)
	}

	// 6. code_map routes through CodeIntelService.GetCodeMap
	mapRes, err := b.codeMap(context.Background(), json.RawMessage(`{"path_prefix":"pkg","public_only":true}`))
	if err != nil {
		t.Fatalf("codeMap: %v", err)
	}
	mapProto := mapRes.(*corev1.GetCodeMapResponse)
	if mapProto.GetFilesReturned() != 1 || mapProto.GetPathPrefix() != "pkg" {
		t.Fatalf("unexpected code_map result: %+v", mapProto)
	}
	symMap := symRes.(map[string]any)
	stats := symMap["stats"].(map[string]any)
	if stats["index_source"] != "codeintel" || symMap["precision"] != "precise" {
		t.Fatalf("expected codeintel precise find_symbols result, got %+v", symMap)
	}
	syms := symMap["symbols"].([]map[string]any)
	if len(syms) != 1 || syms[0]["name"] != "DoWork" || syms[0]["col"] != int32(6) {
		t.Fatalf("unexpected find_symbols hits: %+v", syms)
	}

	// 5. Name-only find_references resolves unambiguous exact SCIP symbol precisely
	nameRefRes, err := b.findReferences(context.Background(), json.RawMessage(`{"commit":"sha256:abc123","symbol":"DoWork"}`))
	if err != nil {
		t.Fatalf("findReferences(name-only codeintel): %v", err)
	}
	nameRefMap := nameRefRes.(map[string]any)
	nameRefStats := nameRefMap["stats"].(map[string]any)
	if nameRefStats["index_source"] != "codeintel" || nameRefMap["precision"] != "precise" {
		t.Fatalf("expected codeintel precise name-only find_references result, got %+v", nameRefMap)
	}
	if fakeCI.lastReq.GetPath() != "/acme/app/pkg/work.go" || fakeCI.lastReq.GetLine() != 10 || fakeCI.lastReq.GetCol() != 6 {
		t.Fatalf("expected ResolveSymbol called at primary def, got %+v", fakeCI.lastReq)
	}
}
