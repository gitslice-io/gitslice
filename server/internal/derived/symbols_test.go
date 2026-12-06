package derived

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
)

// upsertFileWithBlob writes the file's blob content into repo.objects AND
// returns the treestore.FileEdit so SymbolsDeriver can read and parse the blob.
func (r *testRepo) upsertBlob(ctx context.Context, p, content string) treestore.FileEdit {
	data := []byte(content)
	hash := objectid.RawContentHash(data)
	if err := r.objects.Put(ctx, objectstore.BlobKey(hash), bytes.NewReader(data)); err != nil {
		panic(err)
	}
	return upsertFile(p, content, 0o100644)
}

func TestSymbolsIncrementalReuseAndColdCacheHits(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	c1 := repo.commit(ctx, "",
		repo.upsertBlob(ctx, "/acme/app/auth/auth.go", `package auth
type Verifier struct { Issuer string }
func CheckAuth(v *Verifier) bool { return v.Issuer != "" }
`),
		repo.upsertBlob(ctx, "/acme/app/billing/invoice.go", `package billing
type Invoice struct { Total int }
func ComputeTotal(inv *Invoice) int { return inv.Total }
`),
		repo.upsertBlob(ctx, "/acme/app/web/ui.ts", `export function renderBanner(title: string) { return title; }
`),
	)

	mgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}

	// Derive c1 symbols across /acme/app.
	res1, err := mgr.QuerySymbols(ctx, SymbolQueryOptions{
		CommitID:     c1.Id,
		PathPrefixes: []string{"/acme/app"},
	})
	if err != nil {
		t.Fatalf("QuerySymbols c1: %v", err)
	}
	if len(res1.Symbols) != 5 {
		t.Fatalf("c1 symbols = %+v, want 5", res1.Symbols)
	}
	statsAfterC1 := mgr.Stats()
	if statsAfterC1.TreeDerivations != 4 {
		// /acme/app, /acme/app/auth, /acme/app/billing, /acme/app/web
		t.Fatalf("c1 TreeDerivations = %d, want 4", statsAfterC1.TreeDerivations)
	}

	// Commit 2 modifies ONLY /acme/app/auth/auth.go.
	// /acme/app/billing and /acme/app/web are untouched and must be reused in O(1)!
	c2 := repo.commit(ctx, c1.Id,
		repo.upsertBlob(ctx, "/acme/app/auth/auth.go", `package auth
type Verifier struct { Issuer string }
func CheckAuth(v *Verifier) bool { return v.Issuer != "" }
func RotateKey() error { return nil }
`),
	)

	repo.objects.resetCounts()
	res2, err := mgr.QuerySymbols(ctx, SymbolQueryOptions{
		CommitID:     c2.Id,
		PathPrefixes: []string{"/acme/app"},
		Query:        "RotateKey",
	})
	if err != nil {
		t.Fatalf("QuerySymbols c2: %v", err)
	}
	if len(res2.Symbols) != 1 || res2.Symbols[0].Name != "RotateKey" {
		t.Fatalf("c2 RotateKey = %+v, want 1 match", res2.Symbols)
	}
	statsAfterC2 := mgr.Stats()
	deltaDerivations := statsAfterC2.TreeDerivations - statsAfterC1.TreeDerivations
	if deltaDerivations != 2 {
		// Only /acme/app and /acme/app/auth have new tree_ids!
		t.Fatalf("c2 incremental TreeDerivations delta = %d, want 2 (auth + app)", deltaDerivations)
	}
	// Verify billing and web blobs were NOT re-read when deriving c2.
	billingHash := objectid.RawContentHash([]byte(`package billing
type Invoice struct { Total int }
func ComputeTotal(inv *Invoice) int { return inv.Total }
`))
	if got := repo.objects.getCountKey(objectstore.BlobKey(billingHash)); got != 0 {
		t.Fatalf("unchanged billing blob was re-read %d times on c2", got)
	}

	// Commit-exactness: c1 still does not see RotateKey.
	c1Rotate, err := mgr.QuerySymbols(ctx, SymbolQueryOptions{
		CommitID:     c1.Id,
		PathPrefixes: []string{"/acme/app"},
		Query:        "RotateKey",
	})
	if err != nil {
		t.Fatalf("QuerySymbols c1 RotateKey: %v", err)
	}
	if len(c1Rotate.Symbols) != 0 {
		t.Fatalf("c1 should not see RotateKey: %+v", c1Rotate.Symbols)
	}

	// Cold Manager over the same ObjectStore must read cached tree artifacts with 0 derivations.
	coldMgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}
	coldRes, err := coldMgr.QuerySymbols(ctx, SymbolQueryOptions{
		CommitID:     c2.Id,
		PathPrefixes: []string{"/acme/app"},
		Query:        "ComputeTotal",
	})
	if err != nil {
		t.Fatalf("cold QuerySymbols: %v", err)
	}
	if len(coldRes.Symbols) != 1 || coldRes.Symbols[0].Name != "ComputeTotal" {
		t.Fatalf("cold ComputeTotal = %+v", coldRes.Symbols)
	}
	if coldMgr.Stats().TreeDerivations != 0 || coldMgr.Stats().TreeObjectHits == 0 {
		t.Fatalf("expected 0 derivations and >0 object hits on cold manager, got %+v", coldMgr.Stats())
	}
}

func TestSymbolsAndReferencesPruningAndIgnoredDirs(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	c1 := repo.commit(ctx, "",
		repo.upsertBlob(ctx, "/acme/app/auth/auth.go", `package auth
type Authenticator interface { Verify(tok string) bool }
func CheckToken(a Authenticator, tok string) bool { return a.Verify(tok) }
`),
		repo.upsertBlob(ctx, "/acme/app/caller/main.go", `package caller
import "example.com/acme/auth"
func Run(a auth.Authenticator) bool {
	return auth.CheckToken(a, "abc")
}
`),
		repo.upsertBlob(ctx, "/acme/app/unrelated/math.go", `package unrelated
func AddNumbers(a, b int) int { return a + b }
`),
		repo.upsertBlob(ctx, "/acme/app/vendor/lib/vendored.go", `package lib
func CheckToken() bool { return false }
`),
		repo.upsertBlob(ctx, "/acme/app/docs/readme.md", "# Docs only\n"),
	)

	mgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}

	// 1. QuerySymbols with kind="interface" prunes unrelated, caller, docs, and vendor.
	ifaceRes, err := mgr.QuerySymbols(ctx, SymbolQueryOptions{
		CommitID:     c1.Id,
		PathPrefixes: []string{"/acme/app"},
		Kind:         codesearch.KindInterface,
	})
	if err != nil {
		t.Fatalf("QuerySymbols interface: %v", err)
	}
	if len(ifaceRes.Symbols) != 1 || ifaceRes.Symbols[0].Name != "Authenticator" {
		t.Fatalf("interface symbols = %+v, want [Authenticator]", ifaceRes.Symbols)
	}
	if ifaceRes.TreesPruned < 3 {
		t.Fatalf("expected >= 3 pruned subtrees (caller, unrelated, vendor, docs), got %d", ifaceRes.TreesPruned)
	}

	// 2. QuerySymbols skips vendor by default, but explicit path_prefix into vendor works.
	tokRes, err := mgr.QuerySymbols(ctx, SymbolQueryOptions{
		CommitID:     c1.Id,
		PathPrefixes: []string{"/acme/app"},
		Query:        "CheckToken",
	})
	if err != nil {
		t.Fatalf("QuerySymbols CheckToken: %v", err)
	}
	if len(tokRes.Symbols) != 1 || tokRes.Symbols[0].Path != "/acme/app/auth/auth.go" {
		t.Fatalf("default CheckToken = %+v, want only auth.go (vendor skipped)", tokRes.Symbols)
	}
	vendorRes, err := mgr.QuerySymbols(ctx, SymbolQueryOptions{
		CommitID:     c1.Id,
		PathPrefixes: []string{"/acme/app/vendor"},
		Query:        "CheckToken",
	})
	if err != nil {
		t.Fatalf("QuerySymbols vendor: %v", err)
	}
	if len(vendorRes.Symbols) != 1 || vendorRes.Symbols[0].Path != "/acme/app/vendor/lib/vendored.go" {
		t.Fatalf("explicit vendor CheckToken = %+v, want vendored.go", vendorRes.Symbols)
	}

	// 3. FindReferences for CheckToken finds declaration in auth.go + call site in caller/main.go,
	//    and prunes unrelated/, docs/, and vendor/.
	refRes, err := mgr.FindReferences(ctx, ReferenceQueryOptions{
		CommitID:      c1.Id,
		PathPrefixes:  []string{"/acme/app"},
		Symbol:        "CheckToken",
		CaseSensitive: true,
	})
	if err != nil {
		t.Fatalf("FindReferences CheckToken: %v", err)
	}
	if len(refRes.References) != 2 {
		t.Fatalf("CheckToken refs = %+v, want 2 (1 decl + 1 call)", refRes.References)
	}
	if refRes.References[0].Kind != codesearch.RefKindDeclaration || refRes.References[0].Path != "/acme/app/auth/auth.go" {
		t.Fatalf("ref[0] = %+v, want declaration in auth.go", refRes.References[0])
	}
	if refRes.References[1].Kind != codesearch.RefKindReference || refRes.References[1].Path != "/acme/app/caller/main.go" {
		t.Fatalf("ref[1] = %+v, want reference in caller/main.go", refRes.References[1])
	}
	if refRes.TreesPruned == 0 {
		t.Fatalf("expected Bloom/empty pruning during FindReferences, got TreesPruned=0")
	}

	// 4. FindReferences with kind="import" finds the import of "auth" in caller/main.go.
	impRes, err := mgr.FindReferences(ctx, ReferenceQueryOptions{
		CommitID:      c1.Id,
		PathPrefixes:  []string{"/acme/app"},
		Symbol:        "auth",
		Kind:          codesearch.RefKindImport,
		CaseSensitive: true,
	})
	if err != nil {
		t.Fatalf("FindReferences import auth: %v", err)
	}
	if len(impRes.References) != 1 || impRes.References[0].Target != "example.com/acme/auth" {
		t.Fatalf("import auth refs = %+v", impRes.References)
	}

	// 5. Single-file PathPrefixes works for both QuerySymbols and FindReferences.
	sfSyms, err := mgr.QuerySymbols(ctx, SymbolQueryOptions{
		CommitID:     c1.Id,
		PathPrefixes: []string{"/acme/app/auth/auth.go"},
	})
	if err != nil || len(sfSyms.Symbols) != 2 {
		t.Fatalf("single-file QuerySymbols = %+v, err=%v", sfSyms, err)
	}
	sfRefs, err := mgr.FindReferences(ctx, ReferenceQueryOptions{
		CommitID:      c1.Id,
		PathPrefixes:  []string{"/acme/app/caller/main.go"},
		Symbol:        "CheckToken",
		CaseSensitive: true,
	})
	if err != nil || len(sfRefs.References) != 1 {
		t.Fatalf("single-file FindReferences = %+v, err=%v", sfRefs, err)
	}
}

func TestSymbolsLargeFilesBinaryAndTruncatedRefsFallback(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	// Build a file with 25 calls to RepeatedCall (> DefaultMaxRefsPerSymbol=16) so
	// RefsTruncated=true in the cached manifest, and verify FindReferences still
	// returns all 25 call sites via on-demand blob fallback.
	var sb strings.Builder
	sb.WriteString("package big\nfunc RunAll() {\n")
	for i := 0; i < 25; i++ {
		sb.WriteString("\tRepeatedCall()\n")
	}
	sb.WriteString("}\n")

	// Also build a >1 MiB source file to verify large-file skipping.
	huge := "package huge\n// " + strings.Repeat("a", maxSymbolFileBytes+128) + "\nfunc NeverIndexed() {}\n"
	bin := "package bin\x00\xff\xfe\nfunc BinaryIgnored() {}\n"

	c1 := repo.commit(ctx, "",
		repo.upsertBlob(ctx, "/acme/app/many.go", sb.String()),
		repo.upsertBlob(ctx, "/acme/app/huge.go", huge),
		repo.upsertBlob(ctx, "/acme/app/bin.go", bin),
	)

	mgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}

	manifest, err := mgr.GetSymbolManifest(ctx, c1.Id, "/acme/app")
	if err != nil {
		t.Fatalf("GetSymbolManifest: %v", err)
	}
	if manifest.FilesSkippedLarge != 1 {
		t.Fatalf("FilesSkippedLarge = %d, want 1", manifest.FilesSkippedLarge)
	}
	if len(manifest.Files) != 1 || manifest.Files[0].Name != "many.go" || !manifest.Files[0].RefsTruncated || !manifest.HasTruncatedRefs {
		t.Fatalf("unexpected manifest files/truncation: %+v", manifest)
	}

	// FindReferences must recover all 25 call sites despite RefsTruncated=true.
	refs, err := mgr.FindReferences(ctx, ReferenceQueryOptions{
		CommitID:      c1.Id,
		PathPrefixes:  []string{"/acme/app"},
		Symbol:        "RepeatedCall",
		CaseSensitive: true,
	})
	if err != nil {
		t.Fatalf("FindReferences RepeatedCall: %v", err)
	}
	if len(refs.References) != 25 {
		t.Fatalf("RepeatedCall refs = %d, want 25", len(refs.References))
	}
	if refs.FilesSkippedLarge != 1 {
		t.Fatalf("refs.FilesSkippedLarge = %d, want 1", refs.FilesSkippedLarge)
	}
}

func TestSymbolsDeterministicEncodingAndDefensiveCloning(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	c1 := repo.commit(ctx, "",
		repo.upsertBlob(ctx, "/acme/app/a.go", "package app\nfunc Alpha() { Beta() }\n"),
		repo.upsertBlob(ctx, "/acme/app/b.go", "package app\nfunc Beta() {}\n"),
	)

	mgr1, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}
	m1, err := mgr1.GetSymbolManifest(ctx, c1.Id, "/acme/app")
	if err != nil {
		t.Fatalf("GetSymbolManifest 1: %v", err)
	}

	// Mutate returned manifest and verify LRU cache was defensively cloned.
	m1.Files[0].Name = "MUTATED.go"
	m1.Files[0].Symbols[0].Name = "MUTATED"
	if len(m1.DeclBloom) > 0 {
		m1.DeclBloom[0] ^= 0xff
	}

	m2, err := mgr1.GetSymbolManifest(ctx, c1.Id, "/acme/app")
	if err != nil {
		t.Fatalf("GetSymbolManifest 2: %v", err)
	}
	if m2.Files[0].Name != "a.go" || m2.Files[0].Symbols[0].Name != "Alpha" {
		t.Fatalf("LRU cache corrupted by caller mutation: %+v", m2.Files[0])
	}

	// Verify deterministic JSON encoding across two independent derivations.
	d := NewSymbolsDeriver()
	enc1, err := d.EncodeTree(m2)
	if err != nil {
		t.Fatalf("EncodeTree 1: %v", err)
	}
	dec, err := d.DecodeTree(enc1)
	if err != nil {
		t.Fatalf("DecodeTree: %v", err)
	}
	enc2, err := d.EncodeTree(dec)
	if err != nil {
		t.Fatalf("EncodeTree 2: %v", err)
	}
	if !bytes.Equal(enc1, enc2) {
		t.Fatalf("non-deterministic EncodeTree output:\n%s\nvs\n%s", enc1, enc2)
	}

	// Also verify Commit-level DeriveOrGet works and reuses identical root tree across commits.
	val1, err := mgr1.DeriveOrGet(ctx, c1.Id, SymbolsName)
	if err != nil {
		t.Fatalf("DeriveOrGet c1: %v", err)
	}
	sc1 := val1.(*SymbolCommit)
	c2SameTree := repo.recordCommit([]string{c1.Id}, c1.RootTreeId, "empty commit")
	val2, err := mgr1.DeriveOrGet(ctx, c2SameTree.Id, SymbolsName)
	if err != nil {
		t.Fatalf("DeriveOrGet c2SameTree: %v", err)
	}
	sc2 := val2.(*SymbolCommit)
	if !reflect.DeepEqual(sc1.Root, sc2.Root) {
		t.Fatalf("same-tree commit summaries differ: %+v vs %+v", sc1.Root, sc2.Root)
	}
	if sc1.Root.TotalSymbols != 2 || sc1.Root.TotalFiles != 2 {
		t.Fatalf("unexpected SymbolCommit root summary: %+v", sc1.Root)
	}
	// Verify defensive clone of SymbolCommit.
	sc2.Root.TotalSymbols = 999
	val2Again, err := mgr1.DeriveOrGet(ctx, c2SameTree.Id, SymbolsName)
	if err != nil {
		t.Fatal(err)
	}
	if val2Again.(*SymbolCommit).Root.TotalSymbols != 2 {
		t.Fatalf("SymbolCommit LRU cache mutated: %+v", val2Again)
	}
}

func TestSymbolsPerSymbolTruncationSkipsUnrelatedBlobReads(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	var sb strings.Builder
	sb.WriteString("package big\nfunc RunAll() {\n")
	for i := 0; i < 25; i++ {
		sb.WriteString("\tRepeatedCall()\n")
	}
	sb.WriteString("\tRareTarget()\n}\n")
	manyContent := sb.String()

	c1 := repo.commit(ctx, "", repo.upsertBlob(ctx, "/acme/app/many.go", manyContent))
	mgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}

	// Warm manifest once.
	manifest, err := mgr.GetSymbolManifest(ctx, c1.Id, "/acme/app")
	if err != nil {
		t.Fatalf("GetSymbolManifest: %v", err)
	}
	if manifest.HasFileCappedRefs || !manifest.BloomComplete {
		t.Fatalf("expected BloomComplete=true and HasFileCappedRefs=false, got %+v", manifest)
	}
	if len(manifest.Files) != 1 || len(manifest.Files[0].TruncatedSymbols) != 1 || manifest.Files[0].TruncatedSymbols[0] != "repeatedcall" {
		t.Fatalf("expected TruncatedSymbols=[repeatedcall], got %+v", manifest.Files)
	}

	manyHash := objectid.RawContentHash([]byte(manyContent))
	manyBlobKey := objectstore.BlobKey(manyHash)

	// Querying an unrelated symbol that IS present must not re-read the raw blob.
	repo.objects.resetCounts()
	rareRes, err := mgr.FindReferences(ctx, ReferenceQueryOptions{
		CommitID:      c1.Id,
		PathPrefixes:  []string{"/acme/app"},
		Symbol:        "RareTarget",
		CaseSensitive: true,
	})
	if err != nil {
		t.Fatalf("FindReferences RareTarget: %v", err)
	}
	if len(rareRes.References) != 1 {
		t.Fatalf("RareTarget refs = %d, want 1", len(rareRes.References))
	}
	if got := repo.objects.getCountKey(manyBlobKey); got != 0 {
		t.Fatalf("expected 0 raw blob reads for non-truncated symbol, got %d", got)
	}

	// Querying a nonexistent symbol must prune via RefBloom with 0 raw blob reads.
	repo.objects.resetCounts()
	missingRes, err := mgr.FindReferences(ctx, ReferenceQueryOptions{
		CommitID:      c1.Id,
		PathPrefixes:  []string{"/acme/app"},
		Symbol:        "DefinitelyAbsentIdentifierXYZ",
		CaseSensitive: true,
	})
	if err != nil {
		t.Fatalf("FindReferences absent: %v", err)
	}
	if len(missingRes.References) != 0 || missingRes.TreesPruned == 0 {
		t.Fatalf("expected Bloom pruning for absent symbol, got %+v", missingRes)
	}
	if got := repo.objects.getCountKey(manyBlobKey); got != 0 {
		t.Fatalf("expected 0 raw blob reads for absent symbol, got %d", got)
	}
}

func TestSymbolsPerBlobMemoizationReusesUnchangedSiblings(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	siblingContent := "package app\nfunc StableSibling() int { return 42 }\n"
	c1 := repo.commit(ctx, "",
		repo.upsertBlob(ctx, "/acme/app/stable.go", siblingContent),
		repo.upsertBlob(ctx, "/acme/app/changing.go", "package app\nfunc V1() {}\n"),
	)
	mgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := mgr.GetSymbolManifest(ctx, c1.Id, "/acme/app"); err != nil {
		t.Fatalf("GetSymbolManifest c1: %v", err)
	}

	// Modify only changing.go in the SAME directory; stable.go must hit symbolFileCache.
	c2 := repo.commit(ctx, c1.Id,
		repo.upsertBlob(ctx, "/acme/app/changing.go", "package app\nfunc V2() {}\n"),
	)
	repo.objects.resetCounts()
	m2, err := mgr.GetSymbolManifest(ctx, c2.Id, "/acme/app")
	if err != nil {
		t.Fatalf("GetSymbolManifest c2: %v", err)
	}
	if m2.TotalSymbols != 2 {
		t.Fatalf("c2 TotalSymbols = %d, want 2", m2.TotalSymbols)
	}
	siblingKey := objectstore.BlobKey(objectid.RawContentHash([]byte(siblingContent)))
	if got := repo.objects.getCountKey(siblingKey); got != 0 {
		t.Fatalf("unchanged sibling blob was re-read %d times on sibling edit", got)
	}
}
