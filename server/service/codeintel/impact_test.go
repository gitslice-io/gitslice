package codeintel

import (
	"context"
	"strings"
	"testing"

	internalcodeintel "gitslice.io/gitslice/codeintel"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAnalyzeChangesetImpactSCIPAndCrossAgentConflict(t *testing.T) {
	ctxAlice := authctx.WithSubjectID(context.Background(), "user_alice")
	ctxBob := authctx.WithSubjectID(context.Background(), "user_bob")
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")

	apiV1 := "package api\n\nfunc Charge(id string) error {\n\treturn nil\n}\n\nfunc helper() {}\n"
	apiV2 := "package api\n\nfunc Charge(id string, cents int64) error {\n\treturn nil\n}\n\nfunc helper() {}\n"
	callerA := "package web\n\nimport \"api\"\n\nfunc Checkout() { _ = api.Charge(\"x\") }\n"
	callerB := "package cli\n\nimport \"api\"\n\nfunc RunCharge() { _ = api.Charge(\"y\") }\n"
	callerBUpdated := "package cli\n\nimport \"api\"\n\nfunc RunCharge() { _ = api.Charge(\"y\", 100) }\n"
	tsV1 := "export function formatTotal(v: number): string {\n  return String(v);\n}\n"
	tsV2 := "export function formatTotal(v: number): string {\n  return `$${v}`;\n}\n"

	mem.PutCommitWithFiles("commit_1", []storage.FileEntry{
		putTestFile(mem, "/acme/app/api/charge.go", apiV1),
		putTestFile(mem, "/acme/app/web/checkout.go", callerA),
		putTestFile(mem, "/acme/app/cli/run.go", callerB),
		putTestFile(mem, "/acme/app/ui/format.ts", tsV1),
	}, []string{"/acme/app/api/charge.go", "/acme/app/web/checkout.go", "/acme/app/cli/run.go", "/acme/app/ui/format.ts"})

	// Alice creates CS1 changing api.Charge signature, updating cli/run.go (in-changeset),
	// NOT updating web/checkout.go (external), plus a body-only edit in ui/format.ts.
	cs1, err := mem.Changesets.Create(ctxAlice, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.GetRef(),
		BaseCommitId:   "commit_1",
		Title:          "Add cents parameter to Charge",
	})
	if err != nil {
		t.Fatalf("Create cs1: %v", err)
	}
	if _, err := mem.Changesets.AddPatchset(ctxAlice, cs1.GetId(), "", &corev1.Patchset{
		BaseCommitId: "commit_1",
		ChangedPaths: []string{"/acme/app/api/charge.go", "/acme/app/cli/run.go", "/acme/app/ui/format.ts"},
		FileEdits: []*corev1.FileEdit{
			putTestFileEdit(mem, "/acme/app/api/charge.go", apiV2),
			putTestFileEdit(mem, "/acme/app/cli/run.go", callerBUpdated),
			putTestFileEdit(mem, "/acme/app/ui/format.ts", tsV2),
		},
	}); err != nil {
		t.Fatalf("AddPatchset cs1: %v", err)
	}

	// Bob opens CS2 touching DISJOINT file /acme/app/web/checkout.go (which calls api.Charge!).
	cs2, err := mem.Changesets.Create(ctxBob, "user_bob", &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.GetRef(),
		BaseCommitId:   "commit_1",
		Title:          "Refactor checkout handler",
	})
	if err != nil {
		t.Fatalf("Create cs2: %v", err)
	}
	ps2, err := mem.Changesets.AddPatchset(ctxBob, cs2.GetId(), "", &corev1.Patchset{
		BaseCommitId: "commit_1",
		ChangedPaths: []string{"/acme/app/web/checkout.go"},
		FileEdits: []*corev1.FileEdit{
			putTestFileEdit(mem, "/acme/app/web/checkout.go", callerA+"// bob edit\n"),
		},
	})
	if err != nil {
		t.Fatalf("AddPatchset cs2: %v", err)
	}

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	// Upload exact SCIP index for commit_1 covering api/charge.go, web/checkout.go, cli/run.go.
	symCharge := "scip-go gomod example.com/app v0.1.0 api/Charge()."
	scip := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "api/charge.go",
				Language:     "go",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: symCharge, Kind: 17, DisplayName: "Charge"}},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 12, Symbol: symCharge, SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
			{
				RelativePath: "web/checkout.go",
				Language:     "go",
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 5, StartCol: 27, EndLine: 5, EndCol: 33, Symbol: symCharge},
				},
			},
			{
				RelativePath: "cli/run.go",
				Language:     "go",
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 5, StartCol: 28, EndLine: 5, EndCol: 34, Symbol: symCharge},
				},
			},
		},
	})
	if _, err := svc.IngestSCIPIndex(ctxAlice, slice, "commit_1", "", "", "", scip, "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex: %v", err)
	}

	// 1. Default request (include_open_conflicts = false): no peer conflicts, exact SCIP refs!
	resp, err := svc.AnalyzeChangesetImpact(ctxAlice, &corev1.AnalyzeChangesetImpactRequest{
		ChangesetId: cs1.GetId(),
	})
	if err != nil {
		t.Fatalf("AnalyzeChangesetImpact: %v", err)
	}
	if resp.GetPublicApiChangedFiles() != 1 || resp.GetImplementationOnlyFiles() != 2 {
		t.Fatalf("unexpected file counts: pub=%d impl=%d files=%+v", resp.GetPublicApiChangedFiles(), resp.GetImplementationOnlyFiles(), resp.GetFiles())
	}
	if len(resp.GetSemanticConflicts()) != 0 {
		t.Fatalf("expected 0 semantic conflicts when include_open_conflicts=false, got %+v", resp.GetSemanticConflicts())
	}
	var chargeSym *corev1.ImpactChangedSymbol
	for _, s := range resp.GetChangedSymbols() {
		if s.GetName() == "Charge" {
			chargeSym = s
			break
		}
	}
	if chargeSym == nil {
		t.Fatalf("Charge not found in changed_symbols: %+v", resp.GetChangedSymbols())
	}
	if chargeSym.GetChangeKind() != internalcodeintel.ChangeSignatureChanged || chargeSym.GetScipSymbol() != symCharge {
		t.Fatalf("unexpected Charge symbol: %+v", chargeSym)
	}
	if chargeSym.GetObservedReferenceCount() != 2 || chargeSym.GetExternalReferenceCount() != 1 || chargeSym.GetInChangedFileReferenceCount() != 1 {
		t.Fatalf("expected 2 observed refs (1 external web/checkout.go, 1 in_changed_file cli/run.go), got %+v", chargeSym)
	}
	if len(resp.GetDownstreamDirectories()) != 1 || resp.GetDownstreamDirectories()[0].GetPath() != "/acme/app/web" {
		t.Fatalf("expected downstream dir /acme/app/web, got %+v", resp.GetDownstreamDirectories())
	}

	// 2. Authenticated request with include_open_conflicts = true detects Bob's disjoint-file conflict!
	respWithConflicts, err := svc.AnalyzeChangesetImpact(ctxAlice, &corev1.AnalyzeChangesetImpactRequest{
		ChangesetId:          cs1.GetId(),
		IncludeOpenConflicts: true,
		IncludePreviews:      true,
	})
	if err != nil {
		t.Fatalf("AnalyzeChangesetImpact(conflicts): %v", err)
	}
	if len(respWithConflicts.GetSemanticConflicts()) != 1 {
		t.Fatalf("expected 1 semantic conflict with Bob's CS2, got %+v", respWithConflicts.GetSemanticConflicts())
	}
	c := respWithConflicts.GetSemanticConflicts()[0]
	if c.GetPeerChangesetId() != cs2.GetId() || c.GetPeerPatchsetId() != ps2.GetId() || c.GetReferencePath() != "/acme/app/web/checkout.go" || c.GetSymbolName() != "Charge" {
		t.Fatalf("unexpected semantic conflict: %+v", c)
	}
	// Verify opt-in preview hydration populated line_preview.
	foundPreview := false
	for _, s := range respWithConflicts.GetChangedSymbols() {
		for _, r := range s.GetReferences() {
			if strings.Contains(r.GetLocation().GetLinePreview(), "api.Charge") {
				foundPreview = true
			}
		}
	}
	if !foundPreview {
		t.Fatalf("expected opt-in line_preview to be hydrated")
	}

	// 3. Anonymous request with include_open_conflicts = true on public slice returns static impact
	//    but suppresses peer conflicts and records auth limitation!
	anonResp, err := svc.AnalyzeChangesetImpact(context.Background(), &corev1.AnalyzeChangesetImpactRequest{
		ChangesetId:          cs1.GetId(),
		IncludeOpenConflicts: true,
	})
	if err != nil {
		t.Fatalf("anonymous AnalyzeChangesetImpact on public slice failed: %v", err)
	}
	if len(anonResp.GetSemanticConflicts()) != 0 {
		t.Fatalf("anonymous caller must not receive peer conflicts, got %+v", anonResp.GetSemanticConflicts())
	}
	hasAuthLim := false
	for _, lim := range anonResp.GetCoverage().GetLimitations() {
		if strings.Contains(lim, "requires authentication") {
			hasAuthLim = true
		}
	}
	if !hasAuthLim {
		t.Fatalf("expected auth limitation for anonymous peer conflict request, got %+v", anonResp.GetCoverage().GetLimitations())
	}
}

func TestAnalyzeChangesetImpactSecurityAndStrictPatchset(t *testing.T) {
	ctxAlice := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	privSlice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "secret"}, []string{"/acme/secret"}, "private")

	mem.PutCommitWithFiles("commit_sec", []storage.FileEntry{
		putTestFile(mem, "/acme/secret/a.go", "package sec\n\nfunc Key() string { return \"a\" }\n"),
	}, []string{"/acme/secret/a.go"})

	cs, err := mem.Changesets.Create(ctxAlice, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: privSlice.GetRef(),
		BaseCommitId:   "commit_sec",
		Title:          "Update secret key",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := mem.Changesets.AddPatchset(ctxAlice, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: "commit_sec",
		FileEdits: []*corev1.FileEdit{
			putTestFileEdit(mem, "/acme/secret/a.go", "package sec\n\nfunc Key() string { return \"b\" }\n"),
		},
	}); err != nil {
		t.Fatalf("AddPatchset: %v", err)
	}

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	// Anonymous caller denied on private slice.
	if _, err := svc.AnalyzeChangesetImpact(context.Background(), &corev1.AnalyzeChangesetImpactRequest{
		ChangesetId: cs.GetId(),
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated for anonymous on private slice, got %v", err)
	}

	// Explicit unknown patchset_id MUST return NOT_FOUND (never fall back to last patchset!).
	if _, err := svc.AnalyzeChangesetImpact(ctxAlice, &corev1.AnalyzeChangesetImpactRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  "ps_does_not_exist",
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for unknown explicit patchset_id, got %v", err)
	}

	// Valid caller succeeds and gets implementation_only.
	resp, err := svc.AnalyzeChangesetImpact(ctxAlice, &corev1.AnalyzeChangesetImpactRequest{
		ChangesetId: cs.GetId(),
	})
	if err != nil {
		t.Fatalf("AnalyzeChangesetImpact(alice): %v", err)
	}
	if resp.GetImplementationOnlyFiles() != 1 || resp.GetCoverage().GetAnalysisState() != "complete" {
		t.Fatalf("unexpected resp: %+v", resp)
	}
}

func TestGetCodeMapMultiLanguageAndBoundarySecurity(t *testing.T) {
	ctxAlice := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")

	mem.PutCommitWithFiles("commit_map", []storage.FileEntry{
		putTestFile(mem, "/acme/app/pkg/auth.go", "package pkg\n\n// Verify checks a token.\nfunc Verify(tok string) bool { return tok != \"\" }\nfunc internal() {}\n"),
		putTestFile(mem, "/acme/app/web/app.ts", "// RenderApp boots UI.\nexport function RenderApp(id: string): void {}\nfunction helper() {}\n"),
		putTestFile(mem, "/acme/app/py/calc.py", "def compute(x: int) -> int:\n    \"\"\"Compute square.\"\"\"\n    return x * x\ndef _priv():\n    pass\n"),
		putTestFile(mem, "/acme/secret/leak.go", "package secret\n\nfunc TopSecret() {}\n"),
	}, []string{"/acme/app/pkg/auth.go", "/acme/app/web/app.ts", "/acme/app/py/calc.py", "/acme/secret/leak.go"})

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	// Unauthorized absolute path_prefix MUST be rejected with PermissionDenied!
	if _, err := svc.GetCodeMap(ctxAlice, &corev1.GetCodeMapRequest{
		Slice:      slice.GetRef(),
		CommitId:   "commit_map",
		PathPrefix: "/acme/secret",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for out-of-slice path_prefix, got %v", err)
	}

	// Multi-language public_only + include_docs map inside /acme/app.
	resp, err := svc.GetCodeMap(ctxAlice, &corev1.GetCodeMapRequest{
		Slice:       slice.GetRef(),
		CommitId:    "commit_map",
		PublicOnly:  true,
		IncludeDocs: true,
	})
	if err != nil {
		t.Fatalf("GetCodeMap: %v", err)
	}
	if resp.GetFilesReturned() != 3 {
		t.Fatalf("expected 3 code files, got %d (%+v)", resp.GetFilesReturned(), resp.GetFiles())
	}
	for _, f := range resp.GetFiles() {
		if strings.HasPrefix(f.GetPath(), "/acme/secret") {
			t.Fatalf("out-of-slice file leaked into code map: %s", f.GetPath())
		}
		if len(f.GetSymbols()) != 1 {
			t.Fatalf("expected 1 public symbol in %s, got %+v", f.GetPath(), f.GetSymbols())
		}
		if f.GetSymbols()[0].GetDocSummary() == "" || f.GetSymbols()[0].GetSignature() == "" {
			t.Fatalf("expected doc summary and signature in %s, got %+v", f.GetPath(), f.GetSymbols()[0])
		}
	}
}
