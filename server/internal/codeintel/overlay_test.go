package codeintel

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestMergeHybridOccurrences(t *testing.T) {
	ancestor := strings.Join([]string{
		"package demo",
		"",
		"func Alpha(x int) int {",
		"    return x + 1",
		"}",
		"",
		"func Beta() int {",
		"    return Alpha(2)",
		"}",
	}, "\n")

	// Insert a new helper above Beta, edit line 4 inside Alpha, leave Beta untouched (shifted down).
	current := strings.Join([]string{
		"package demo",
		"",
		"func Alpha(x int) int {",
		"    return x + 99", // modified line (line 4)
		"}",
		"",
		"func NewlyAdded() int {", // added line (line 7)
		"    return Alpha(42)",    // added line (line 8)
		"}",                       // added line (line 9)
		"",                        // added line (line 10)
		"func Beta() int {",       // unchanged, shifted from line 7 -> 11
		"    return Alpha(2)",     // unchanged, shifted from line 8 -> 12
		"}",                       // unchanged, shifted from line 9 -> 13
	}, "\n")

	lm := ComputeLineMap([]byte(ancestor), []byte(current))

	// Ancestor SCIP occurrences for Alpha def (line 3), Beta def (line 7), Alpha call (line 8).
	ancSCIP := []FileOccurrence{
		{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 11, Symbol: "scip-go demo Alpha().", SymbolRoles: RoleDefinition},
		{StartLine: 7, StartCol: 6, EndLine: 7, EndCol: 10, Symbol: "scip-go demo Beta().", SymbolRoles: RoleDefinition},
		{StartLine: 8, StartCol: 12, EndLine: 8, EndCol: 17, Symbol: "scip-go demo Alpha().", SymbolRoles: RoleReadAccess},
	}
	mappedSCIP := MapOccurrencesForward(ancSCIP, lm)
	if len(mappedSCIP) != 3 {
		t.Fatalf("expected 3 mapped SCIP occurrences, got %d: %+v", len(mappedSCIP), mappedSCIP)
	}

	heuristic := ExtractHeuristicOccurrences("/org/repo/demo.go", []byte(current))
	if len(heuristic) == 0 {
		t.Fatalf("expected non-empty heuristic occurrences")
	}

	merged, preciseCnt, heurCnt := MergeHybridOccurrences(mappedSCIP, heuristic, lm)
	if preciseCnt != 3 {
		t.Fatalf("preciseCount = %d, want 3", preciseCnt)
	}
	if heurCnt == 0 {
		t.Fatalf("expected heuristic occurrences on edited/added lines, got 0")
	}
	if len(merged) != preciseCnt+heurCnt {
		t.Fatalf("len(merged) = %d, want %d", len(merged), preciseCnt+heurCnt)
	}

	// Verify NO heuristic occurrence appears on unchanged mapped lines (3, 11, 12).
	for _, occ := range merged {
		if strings.HasPrefix(occ.Symbol, "heuristic:") {
			if occ.StartLine == 3 || occ.StartLine == 11 || occ.StartLine == 12 {
				t.Fatalf("unexpected heuristic occurrence on mapped line %d: %+v", occ.StartLine, occ)
			}
		}
	}

	// Verify precise SCIP symbol survives on shifted line 12 (`Alpha`).
	shard := &FileShard{Path: "/org/repo/demo.go", Occurrences: merged}
	gotPrecise, ok := FindOccurrenceAt(shard, 12, 13)
	if !ok || gotPrecise.Symbol != "scip-go demo Alpha()." {
		t.Fatalf("FindOccurrenceAt(12, 13) = (%+v, %v), want precise Alpha symbol", gotPrecise, ok)
	}

	// Verify newly added line 7 (`NewlyAdded`) is clickable via Tier-1 heuristic.
	gotAdded, ok := FindOccurrenceAt(shard, 7, 8)
	if !ok || gotAdded.Symbol != "heuristic:NewlyAdded" {
		t.Fatalf("FindOccurrenceAt(7, 8) = (%+v, %v), want heuristic:NewlyAdded", gotAdded, ok)
	}

	// When lm == nil, overlapping heuristic spans on the same line must be dropped.
	noMapMerged, p2, h2 := MergeHybridOccurrences(
		[]FileOccurrence{{StartLine: 5, StartCol: 10, EndLine: 5, EndCol: 15, Symbol: "scip:Foo"}},
		[]FileOccurrence{
			{StartLine: 5, StartCol: 12, EndLine: 5, EndCol: 16, Symbol: "heuristic:Overlap"},
			{StartLine: 5, StartCol: 20, EndLine: 5, EndCol: 24, Symbol: "heuristic:Disjoint"},
		},
		nil,
	)
	if p2 != 1 || h2 != 1 || len(noMapMerged) != 2 {
		t.Fatalf("overlap filter failed: p=%d h=%d merged=%+v", p2, h2, noMapMerged)
	}
	if noMapMerged[0].Symbol != "scip:Foo" || noMapMerged[1].Symbol != "heuristic:Disjoint" {
		t.Fatalf("unexpected overlap-filtered order: %+v", noMapMerged)
	}
}

func TestProjectLocationsAcrossFiles(t *testing.T) {
	oldMod := "line1\nline2\nkeepMe()\ndeleteMe()\nline5\n"
	newMod := "added1\nadded2\nline1\nline2\nkeepMe()\nline5\n"
	modLM := ComputeLineMap([]byte(oldMod), []byte(newMod))

	locs := []SymbolLocation{
		{Path: "/repo/unchanged.go", StartLine: 10, StartCol: 2, EndLine: 10, EndCol: 8},
		{Path: "/repo/deleted.go", StartLine: 4, StartCol: 1, EndLine: 4, EndCol: 5},
		{Path: "/repo/modified.go", StartLine: 3, StartCol: 1, EndLine: 3, EndCol: 7}, // keepMe() -> shifts 3 -> 5
		{Path: "/repo/modified.go", StartLine: 4, StartCol: 1, EndLine: 4, EndCol: 9}, // deleteMe() -> dropped
	}

	calls := make(map[string]int)
	projected := ProjectLocationsAcrossFiles(locs, func(p string) (*LineMap, bool, bool) {
		calls[p]++
		switch p {
		case "/repo/unchanged.go":
			return nil, false, true
		case "/repo/deleted.go":
			return nil, true, false
		case "/repo/modified.go":
			return modLM, false, false
		default:
			return nil, false, true
		}
	})

	if calls["/repo/modified.go"] != 1 {
		t.Fatalf("expected loader memoization (1 call for modified.go), got %d", calls["/repo/modified.go"])
	}
	if len(projected) != 2 {
		t.Fatalf("expected 2 projected locations, got %d: %+v", len(projected), projected)
	}
	if projected[0].Path != "/repo/modified.go" || projected[0].StartLine != 5 || projected[0].EndLine != 5 {
		t.Fatalf("expected /repo/modified.go shifted to line 5, got %+v", projected[0])
	}
	if projected[1].Path != "/repo/unchanged.go" || projected[1].StartLine != 10 {
		t.Fatalf("expected /repo/unchanged.go untouched at line 10, got %+v", projected[1])
	}
}

func TestOverlayCompileFindAndMultiIndexerCoexistence(t *testing.T) {
	ctx := context.Background()
	store := NewShardStore(newMemObjectStore())

	// OverlayObjectKey must be deterministic and sanitize traversal segments.
	k1 := OverlayObjectKey("slice_1", "tree_abc", "server/", "scip-go")
	k2 := OverlayObjectKey("slice_1", "tree_abc", "/server", "SCIP-GO")
	if k1 != k2 {
		t.Fatalf("OverlayObjectKey not normalized: %q != %q", k1, k2)
	}
	if !strings.HasPrefix(k1, "codeintel/overlays/slice_1/tree_abc/") || !strings.HasSuffix(k1, ".zst") {
		t.Fatalf("unexpected OverlayObjectKey format: %q", k1)
	}
	evilKey := OverlayObjectKey("../escape", "tree/../../bad", "", "scip-go")
	if strings.Contains(evilKey, "..") {
		t.Fatalf("OverlayObjectKey failed to neutralize traversal: %q", evilKey)
	}

	const (
		symGoFoo = "scip-go gomod example.com/repo v0.1.0 Foo()."
		symTSBar = "scip-typescript npm web 1.0.0 src/`app.ts`/bar()."
	)

	goSCIP := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.2.0"},
		Documents: []SCIPDocument{
			{
				RelativePath: "a.go",
				Language:     "go",
				Occurrences: []SCIPOccurrence{
					{StartLine: 12, StartCol: 6, EndLine: 12, EndCol: 9, Symbol: symGoFoo, SymbolRoles: RoleDefinition},
				},
				Symbols: []SCIPSymbolInfo{
					{Symbol: symGoFoo, DisplayName: "Foo", Kind: 17, Documentation: []string{"Draft Foo docs"}},
				},
			},
			{
				// Out-of-slice path must be stripped cleanly.
				RelativePath: "../outside.go",
				Language:     "go",
				Occurrences: []SCIPOccurrence{
					{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 5, Symbol: symGoFoo},
				},
			},
		},
	})

	tsSCIP := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-typescript", ToolVersion: "0.6.2"},
		Documents: []SCIPDocument{
			{
				RelativePath: "src/app.ts",
				Language:     "typescript",
				Occurrences: []SCIPOccurrence{
					{StartLine: 4, StartCol: 17, EndLine: 4, EndCol: 20, Symbol: symTSBar, SymbolRoles: RoleDefinition},
				},
				Symbols: []SCIPSymbolInfo{
					{Symbol: symTSBar, DisplayName: "bar", Kind: 17, Documentation: []string{"Draft TS bar"}},
				},
			},
		},
	})

	// Store Go overlay under pathPrefix="server" with a deleted file and a recreated file.
	goOverlay, goSize, err := store.CompileAndStoreOverlay(
		ctx,
		"slice_1", "tree_draft_42", "base_idx_1", "commit_base",
		goSCIP,
		DeltaCompileOptions{
			CompileOptions: CompileOptions{
				SliceIncludedPaths: []string{"/org/repo"},
				PathPrefix:         "server",
			},
			DeletedPaths: []string{"deleted.go", "a.go"}, // a.go is in SCIP so recreated supersedes delete
		},
	)
	if err != nil {
		t.Fatalf("CompileAndStoreOverlay(go): %v", err)
	}
	if goSize <= 0 || goOverlay.DocumentCount != 1 || goOverlay.OccurrenceCount != 1 {
		t.Fatalf("unexpected go overlay stats: size=%d ov=%+v", goSize, goOverlay)
	}
	if len(goOverlay.DeletedPaths) != 1 || goOverlay.DeletedPaths[0] != "/org/repo/server/deleted.go" {
		t.Fatalf("unexpected DeletedPaths: %v", goOverlay.DeletedPaths)
	}

	// Store TypeScript overlay under pathPrefix="web" on the SAME (slice_1, tree_draft_42).
	tsOverlay, tsSize, err := store.CompileAndStoreOverlay(
		ctx,
		"slice_1", "tree_draft_42", "base_idx_2", "commit_base",
		gzipSCIPBytes(t, tsSCIP),
		DeltaCompileOptions{
			CompileOptions: CompileOptions{
				SliceIncludedPaths: []string{"/org/repo"},
				PathPrefix:         "web",
			},
		},
	)
	if err != nil {
		t.Fatalf("CompileAndStoreOverlay(ts): %v", err)
	}
	if tsSize <= 0 || tsOverlay.DocumentCount != 1 {
		t.Fatalf("unexpected ts overlay stats: size=%d ov=%+v", tsSize, tsOverlay)
	}

	// Verify both overlays coexist on the same tree.
	allOverlays, err := store.ListOverlays(ctx, "slice_1", "tree_draft_42")
	if err != nil {
		t.Fatalf("ListOverlays: %v", err)
	}
	if len(allOverlays) != 2 {
		t.Fatalf("ListOverlays returned %d overlays, want 2", len(allOverlays))
	}

	// FindOverlayForPath: exact file in Go overlay.
	foundGo, err := store.FindOverlayForPath(ctx, "slice_1", "tree_draft_42", "/org/repo/server/a.go")
	if err != nil || foundGo == nil || foundGo.IndexerName != "scip-go" {
		t.Fatalf("FindOverlayForPath(a.go) = (%+v, %v), want scip-go overlay", foundGo, err)
	}
	if foundGo.Files["/org/repo/server/a.go"] == nil {
		t.Fatalf("expected FileShard for /org/repo/server/a.go in overlay")
	}

	// FindOverlayForPath: deleted file in Go overlay.
	foundDel, err := store.FindOverlayForPath(ctx, "slice_1", "tree_draft_42", "/org/repo/server/deleted.go")
	if err != nil || foundDel == nil || foundDel.IndexerName != "scip-go" {
		t.Fatalf("FindOverlayForPath(deleted.go) = (%+v, %v), want scip-go overlay", foundDel, err)
	}

	// FindOverlayForPath: untouched sibling matching PathPrefix="server".
	foundPrefix, err := store.FindOverlayForPath(ctx, "slice_1", "tree_draft_42", "/org/repo/server/other.go")
	if err != nil || foundPrefix == nil || foundPrefix.IndexerName != "scip-go" {
		t.Fatalf("FindOverlayForPath(other.go) = (%+v, %v), want scip-go overlay via prefix", foundPrefix, err)
	}

	// FindOverlayForPath: exact file in TS overlay.
	foundTS, err := store.FindOverlayForPath(ctx, "slice_1", "tree_draft_42", "/org/repo/web/src/app.ts")
	if err != nil || foundTS == nil || foundTS.IndexerName != "scip-typescript" {
		t.Fatalf("FindOverlayForPath(app.ts) = (%+v, %v), want scip-typescript overlay", foundTS, err)
	}

	// FindOverlayForPath: unrelated path outside both prefixes -> (nil, nil).
	foundNone, err := store.FindOverlayForPath(ctx, "slice_1", "tree_draft_42", "/org/repo/docs/README.md")
	if err != nil || foundNone != nil {
		t.Fatalf("FindOverlayForPath(README.md) = (%+v, %v), want (nil, nil)", foundNone, err)
	}

	// Reject path traversal in DeletedPaths.
	_, _, err = store.CompileAndStoreOverlay(
		ctx,
		"slice_1", "tree_draft_42", "", "",
		nil,
		DeltaCompileOptions{
			CompileOptions: CompileOptions{SliceIncludedPaths: []string{"/org/repo"}},
			DeletedPaths:   []string{"../../etc/passwd"},
		},
	)
	if !errors.Is(err, ErrInvalidSCIP) {
		t.Fatalf("expected ErrInvalidSCIP for traversal delete_path, got %v", err)
	}
}

func TestOverlayMergeSymbol(t *testing.T) {
	const symFoo = "scip-go gomod example.com/repo v0.1.0 Foo()."

	base := &SymbolRecord{
		Symbol:        symFoo,
		DisplayName:   "Foo",
		Kind:          "function",
		HoverMarkdown: "Old hover docs",
		Definitions: []SymbolLocation{
			{Path: "/org/repo/a.go", StartLine: 5, StartCol: 6, EndLine: 5, EndCol: 9},
		},
		Implementations: []SymbolLocation{
			{Path: "/org/repo/b.go", StartLine: 10, StartCol: 6, EndLine: 10, EndCol: 12},
			{Path: "/org/repo/c.go", StartLine: 11, StartCol: 6, EndLine: 11, EndCol: 12},
		},
		References: []SymbolLocation{
			{Path: "/org/repo/a.go", StartLine: 15, StartCol: 2, EndLine: 15, EndCol: 5},
			{Path: "/org/repo/b.go", StartLine: 20, StartCol: 2, EndLine: 20, EndCol: 5},
			{Path: "/org/repo/c.go", StartLine: 25, StartCol: 2, EndLine: 25, EndCol: 5},
		},
		TotalReferences: 3,
	}

	overlay := &SCIPOverlay{
		Version: 1,
		Files: map[string]*FileShard{
			"/org/repo/a.go": {Path: "/org/repo/a.go"},
			"/org/repo/d.go": {Path: "/org/repo/d.go"},
		},
		DeletedPaths: []string{"/org/repo/c.go"},
		Symbols: map[string]*SymbolRecord{
			symFoo: {
				Symbol:        symFoo,
				DisplayName:   "Foo",
				Kind:          "function",
				HoverMarkdown: "Updated draft hover docs",
				Definitions: []SymbolLocation{
					{Path: "/org/repo/a.go", StartLine: 22, StartCol: 6, EndLine: 22, EndCol: 9},
				},
				Implementations: []SymbolLocation{
					{Path: "/org/repo/d.go", StartLine: 30, StartCol: 6, EndLine: 30, EndCol: 12},
				},
				References: []SymbolLocation{
					{Path: "/org/repo/d.go", StartLine: 40, StartCol: 2, EndLine: 40, EndCol: 5},
				},
				TotalReferences: 1,
			},
		},
	}

	merged := MergeOverlaySymbol(base, overlay, symFoo)
	if merged == nil {
		t.Fatalf("MergeOverlaySymbol returned nil")
	}

	// Base must NOT be mutated.
	if base.HoverMarkdown != "Old hover docs" || len(base.References) != 3 || base.Definitions[0].StartLine != 5 {
		t.Fatalf("MergeOverlaySymbol mutated base record: %+v", base)
	}

	// Updated hover and definition from overlay a.go line 22.
	if merged.HoverMarkdown != "Updated draft hover docs" {
		t.Fatalf("HoverMarkdown = %q, want updated draft hover", merged.HoverMarkdown)
	}
	if len(merged.Definitions) != 1 || merged.Definitions[0].Path != "/org/repo/a.go" || merged.Definitions[0].StartLine != 22 {
		t.Fatalf("Definitions = %+v, want [a.go:22]", merged.Definitions)
	}

	// Implementations: c.go pruned, b.go kept, d.go added.
	if len(merged.Implementations) != 2 || merged.Implementations[0].Path != "/org/repo/b.go" || merged.Implementations[1].Path != "/org/repo/d.go" {
		t.Fatalf("Implementations = %+v, want [b.go, d.go]", merged.Implementations)
	}

	// References: a.go & c.go pruned, b.go kept, d.go added -> TotalReferences == 2.
	if len(merged.References) != 2 || merged.References[0].Path != "/org/repo/b.go" || merged.References[1].Path != "/org/repo/d.go" {
		t.Fatalf("References = %+v, want [b.go, d.go]", merged.References)
	}
	if merged.TotalReferences != 2 {
		t.Fatalf("TotalReferences = %d, want 2", merged.TotalReferences)
	}

	// Symbol defined and referenced ONLY in deleted c.go should disappear (return nil).
	deletedOnly := &SymbolRecord{
		Symbol:          "scip-go gomod example.com/repo v0.1.0 Dead().",
		HoverMarkdown:   "Dead docs",
		Definitions:     []SymbolLocation{{Path: "/org/repo/c.go", StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 5}},
		References:      []SymbolLocation{{Path: "/org/repo/c.go", StartLine: 2, StartCol: 1, EndLine: 2, EndCol: 5}},
		TotalReferences: 1,
	}
	if got := MergeOverlaySymbol(deletedOnly, overlay, deletedOnly.Symbol); got != nil {
		t.Fatalf("expected deleted-only symbol to merge to nil, got %+v", got)
	}

	// Local symbol in replaced a.go is discarded when not present in overlay.
	oldLocal := &SymbolRecord{
		Symbol:      "local:/org/repo/a.go:0",
		Definitions: []SymbolLocation{{Path: "/org/repo/a.go", StartLine: 8, StartCol: 2, EndLine: 8, EndCol: 5}},
	}
	if got := MergeOverlaySymbol(oldLocal, overlay, oldLocal.Symbol); got != nil {
		t.Fatalf("expected replaced-file local symbol to merge to nil, got %+v", got)
	}
}

func BenchmarkOverlayRoundTrip(b *testing.B) {
	ctx := context.Background()
	store := NewShardStore(newMemObjectStore())
	docs := make([]SCIPDocument, 0, 5)
	for i := 0; i < 5; i++ {
		var occs []SCIPOccurrence
		for j := 0; j < 20; j++ {
			occs = append(occs, SCIPOccurrence{
				StartLine:   int32(j + 1),
				StartCol:    1,
				EndLine:     int32(j + 1),
				EndCol:      10,
				Symbol:      "scip-go gomod example.com/repo v0.1.0 Sym().",
				SymbolRoles: RoleReadAccess,
			})
		}
		docs = append(docs, SCIPDocument{
			RelativePath: "pkg/file" + string(rune('a'+i)) + ".go",
			Language:     "go",
			Occurrences:  occs,
		})
	}
	scipBytes := EncodeSCIPIndex(&SCIPIndex{
		Metadata:  SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.2.0"},
		Documents: docs,
	})
	opts := DeltaCompileOptions{
		CompileOptions: CompileOptions{SliceIncludedPaths: []string{"/org/repo"}},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := store.CompileAndStoreOverlay(ctx, "slice_1", "tree_bench", "base", "commit", scipBytes, opts); err != nil {
			b.Fatal(err)
		}
		if _, err := store.FindOverlayForPath(ctx, "slice_1", "tree_bench", "/org/repo/pkg/filea.go"); err != nil {
			b.Fatal(err)
		}
	}
}
