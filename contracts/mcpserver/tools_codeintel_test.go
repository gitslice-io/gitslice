package mcpserver

import (
	"context"
	"encoding/json"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type fakeCodeIntelClient struct {
	lastReq *corev1.ResolveSymbolRequest
	resp    *corev1.ResolveSymbolResponse
}

func (f *fakeCodeIntelClient) GetFileCodeIntel(_ context.Context, _ *corev1.GetFileCodeIntelRequest) (*corev1.GetFileCodeIntelResponse, error) {
	return &corev1.GetFileCodeIntelResponse{}, nil
}

func (f *fakeCodeIntelClient) ResolveSymbol(_ context.Context, req *corev1.ResolveSymbolRequest) (*corev1.ResolveSymbolResponse, error) {
	f.lastReq = req
	return f.resp, nil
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
}
