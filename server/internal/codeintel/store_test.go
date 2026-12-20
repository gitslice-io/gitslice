package codeintel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/server/storage"
)

// countingObjectStore tracks exact doc, symbol-bucket, and manifest I/O counts
// and implements storage.ConditionalPutter for O(changed) and dedup verification.
type countingObjectStore struct {
	mu               sync.Mutex
	data             map[string][]byte
	getKeys          []string
	putKeys          []string
	putIfAbsentKeys  []string
	putIfAbsentSkips int
	deleteKeys       []string
	getBytes         int64
	putBytes         int64
}

var _ storage.ConditionalPutter = (*countingObjectStore)(nil)

func newCountingObjectStore() *countingObjectStore {
	return &countingObjectStore{data: make(map[string][]byte)}
}

func (c *countingObjectStore) Put(_ context.Context, key string, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.data[key] = b
	c.putKeys = append(c.putKeys, key)
	c.putBytes += int64(len(b))
	c.mu.Unlock()
	return nil
}

func (c *countingObjectStore) PutIfAbsent(_ context.Context, key string, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.putIfAbsentKeys = append(c.putIfAbsentKeys, key)
	if _, exists := c.data[key]; exists {
		c.putIfAbsentSkips++
		c.mu.Unlock()
		return nil
	}
	c.data[key] = b
	c.putKeys = append(c.putKeys, key)
	c.putBytes += int64(len(b))
	c.mu.Unlock()
	return nil
}

func (c *countingObjectStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	c.mu.Lock()
	c.getKeys = append(c.getKeys, key)
	b, ok := c.data[key]
	if ok {
		if offset > 0 {
			if int(offset) >= len(b) {
				b = nil
			} else {
				b = b[offset:]
			}
		}
		if length > 0 && int(length) < len(b) {
			b = b[:length]
		}
		c.getBytes += int64(len(b))
	}
	c.mu.Unlock()
	if !ok {
		return nil, fs.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (c *countingObjectStore) Delete(_ context.Context, key string) error {
	c.mu.Lock()
	c.deleteKeys = append(c.deleteKeys, key)
	delete(c.data, key)
	c.mu.Unlock()
	return nil
}

func (c *countingObjectStore) resetStats() {
	c.mu.Lock()
	c.getKeys = nil
	c.putKeys = nil
	c.putIfAbsentKeys = nil
	c.putIfAbsentSkips = 0
	c.deleteKeys = nil
	c.getBytes = 0
	c.putBytes = 0
	c.mu.Unlock()
}

func (c *countingObjectStore) countKeysMatching(keys []string, substr string) int {
	n := 0
	for _, k := range keys {
		if strings.Contains(k, substr) {
			n++
		}
	}
	return n
}

func (c *countingObjectStore) exists(key string) bool {
	c.mu.Lock()
	_, ok := c.data[key]
	c.mu.Unlock()
	return ok
}

func TestCASCodecRoundTripAndExportHash(t *testing.T) {
	const (
		symIface = "scip-go gomod example.com/app v1.0.0 pkg/Runner#"
		symImpl  = "scip-go gomod example.com/app v1.0.0 pkg/LocalRunner#"
		symFn    = "scip-go gomod example.com/app v1.0.0 pkg/Execute()."
		symLocal = "local:/org/repo/pkg/runner.go:0"
	)

	doc := &CASDocBlob{
		Path:     "/org/repo/pkg/runner.go",
		Language: "go",
		Occurrences: []FileOccurrence{
			{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 12, Symbol: symIface, SymbolRoles: RoleDefinition},
			{StartLine: 10, StartCol: 6, EndLine: 10, EndCol: 17, Symbol: symImpl, SymbolRoles: RoleDefinition, OverrideDoc: "日本語ドキュメント 🚀"},
			{StartLine: 25, StartCol: 6, EndLine: 27, EndCol: 15, Symbol: symFn, SymbolRoles: RoleDefinition},
			{StartLine: 26, StartCol: 2, EndLine: 26, EndCol: 5, Symbol: symLocal, SymbolRoles: RoleDefinition},
			{StartLine: 120, StartCol: 4, EndLine: 120, EndCol: 10, Symbol: symIface, SymbolRoles: RoleReadAccess},
		},
		Contributions: []CASFileSymbolContribution{
			{
				Symbol:          symIface,
				DisplayName:     "Runner",
				Kind:            "interface",
				HoverMarkdown:   "```go\ntype Runner interface\n```\n\nExecutes tasks — 日本語.",
				Definitions:     []SymbolLocation{{Path: "/org/repo/pkg/runner.go", StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 12}},
				References:      []SymbolLocation{{Path: "/org/repo/pkg/runner.go", StartLine: 120, StartCol: 4, EndLine: 120, EndCol: 10}},
				TotalReferences: 1,
			},
			{
				Symbol:        symImpl,
				DisplayName:   "LocalRunner",
				Kind:          "struct",
				HoverMarkdown: "```go\ntype LocalRunner struct\n```",
				Definitions:   []SymbolLocation{{Path: "/org/repo/pkg/runner.go", StartLine: 10, StartCol: 6, EndLine: 10, EndCol: 17}},
				ImplTargets:   []string{symIface},
			},
			{
				Symbol:      symLocal,
				DisplayName: "ctx",
				Kind:        "variable",
				Definitions: []SymbolLocation{{Path: "/org/repo/pkg/runner.go", StartLine: 26, StartCol: 2, EndLine: 26, EndCol: 5}},
			},
		},
	}
	doc.ExportHash = ComputeDocExportHash(doc)
	if len(doc.ExportHash) != 64 {
		t.Fatalf("ExportHash length = %d, want 64 hex chars", len(doc.ExportHash))
	}

	// Body-only edits (moving lines or changing local vars) must preserve ExportHash.
	docBodyEdit := *doc
	docBodyEdit.Contributions = append([]CASFileSymbolContribution(nil), doc.Contributions...)
	docBodyEdit.Contributions[0].Definitions = []SymbolLocation{{Path: "/org/repo/pkg/runner.go", StartLine: 99, StartCol: 6, EndLine: 99, EndCol: 12}}
	docBodyEdit.Contributions[2].DisplayName = "renamedLocalVar"
	if got := ComputeDocExportHash(&docBodyEdit); got != doc.ExportHash {
		t.Fatalf("body-only edit changed ExportHash: got %s, want %s", got, doc.ExportHash)
	}

	// Signature / hover change on an exported definition MUST change ExportHash.
	docSigEdit := *doc
	docSigEdit.Contributions = append([]CASFileSymbolContribution(nil), doc.Contributions...)
	docSigEdit.Contributions[0].HoverMarkdown = "```go\ntype Runner interface { Run() error }\n```"
	if got := ComputeDocExportHash(&docSigEdit); got == doc.ExportHash {
		t.Fatalf("exported signature change did not change ExportHash")
	}

	// Encode and decode CASDocBlob (and verify deterministic encoding).
	enc1, err := EncodeCASDocBlob(doc)
	if err != nil {
		t.Fatalf("EncodeCASDocBlob: %v", err)
	}
	enc2, err := EncodeCASDocBlob(doc)
	if err != nil {
		t.Fatalf("EncodeCASDocBlob(2): %v", err)
	}
	if !bytes.Equal(enc1, enc2) {
		t.Fatalf("EncodeCASDocBlob is not deterministic")
	}
	decodedDoc, err := DecodeCASDocBlob(enc1)
	if err != nil {
		t.Fatalf("DecodeCASDocBlob: %v", err)
	}
	if decodedDoc.Path != doc.Path || decodedDoc.Language != doc.Language || decodedDoc.ExportHash != doc.ExportHash {
		t.Fatalf("decoded header mismatch: got %+v", decodedDoc)
	}
	if !reflect.DeepEqual(decodedDoc.Occurrences, doc.Occurrences) {
		t.Fatalf("decoded occurrences mismatch:\ngot:  %+v\nwant: %+v", decodedDoc.Occurrences, doc.Occurrences)
	}
	if len(decodedDoc.Contributions) != len(doc.Contributions) {
		t.Fatalf("decoded contributions len = %d, want %d", len(decodedDoc.Contributions), len(doc.Contributions))
	}

	// Encode and decode SymbolBucket.
	bkt := &SymbolBucket{
		Symbols: map[string]*SymbolRecord{
			symIface: {
				Symbol:          symIface,
				DisplayName:     "Runner",
				Kind:            "interface",
				HoverMarkdown:   "```go\ntype Runner interface\n```",
				Definitions:     []SymbolLocation{{Path: "/org/repo/pkg/runner.go", StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 12}},
				Implementations: []SymbolLocation{{Path: "/org/repo/pkg/runner.go", StartLine: 10, StartCol: 6, EndLine: 10, EndCol: 17}},
				References: []SymbolLocation{
					{Path: "/org/repo/cmd/a.go", StartLine: 5, StartCol: 2, EndLine: 5, EndCol: 8, EnclosingSymbol: symFn},
					{Path: "/org/repo/cmd/a.go", StartLine: 12, StartCol: 2, EndLine: 12, EndCol: 8},
					{Path: "/org/repo/cmd/b.go", StartLine: 40, StartCol: 9, EndLine: 40, EndCol: 15},
				},
				TotalReferences: 42,
			},
		},
	}
	bEnc1, err := EncodeCASSymbolBucket(bkt)
	if err != nil {
		t.Fatalf("EncodeCASSymbolBucket: %v", err)
	}
	bEnc2, err := EncodeCASSymbolBucket(bkt)
	if err != nil {
		t.Fatalf("EncodeCASSymbolBucket(2): %v", err)
	}
	if !bytes.Equal(bEnc1, bEnc2) {
		t.Fatalf("EncodeCASSymbolBucket is not deterministic")
	}
	decodedBkt, err := DecodeCASSymbolBucket(bEnc1)
	if err != nil {
		t.Fatalf("DecodeCASSymbolBucket: %v", err)
	}
	if !reflect.DeepEqual(decodedBkt, bkt) {
		t.Fatalf("decoded bucket mismatch:\ngot:  %+v\nwant: %+v", decodedBkt, bkt)
	}
}

func TestCASCodecRejectsCorruptAndHostilePayloads(t *testing.T) {
	for name, payload := range map[string][]byte{
		"empty":     nil,
		"not-zstd":  []byte("GSCID003notcompressed"),
		"truncated": {0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x01},
	} {
		if _, err := DecodeCASDocBlob(payload); !errors.Is(err, ErrInvalidSCIP) {
			t.Fatalf("DecodeCASDocBlob(%s) err = %v, want ErrInvalidSCIP", name, err)
		}
		if _, err := DecodeCASSymbolBucket(payload); !errors.Is(err, ErrInvalidSCIP) {
			t.Fatalf("DecodeCASSymbolBucket(%s) err = %v, want ErrInvalidSCIP", name, err)
		}
	}

	// Wrong magic header inside valid Zstd frame.
	badMagic, err := compressZstd([]byte("BADMAGIC\x00\x00\x00"), maxCASShardBytes)
	if err != nil {
		t.Fatalf("compressZstd: %v", err)
	}
	if _, err := DecodeCASDocBlob(badMagic); !errors.Is(err, ErrInvalidSCIP) {
		t.Fatalf("DecodeCASDocBlob(badMagic) = %v, want ErrInvalidSCIP", err)
	}
	if _, err := DecodeCASSymbolBucket(badMagic); !errors.Is(err, ErrInvalidSCIP) {
		t.Fatalf("DecodeCASSymbolBucket(badMagic) = %v, want ErrInvalidSCIP", err)
	}

	// Hostile varint count claiming 1,000,000 string table entries in tiny buffer (OOM guard).
	var crafted binWriter
	crafted.writeRaw([]byte(casDocMagic))
	crafted.writeUvarint(1_000_000)
	zCrafted, err := compressZstd(crafted.buf, maxCASShardBytes)
	if err != nil {
		t.Fatalf("compressZstd(crafted): %v", err)
	}
	if _, err := DecodeCASDocBlob(zCrafted); !errors.Is(err, ErrInvalidSCIP) {
		t.Fatalf("DecodeCASDocBlob(OOM string count) = %v, want ErrInvalidSCIP", err)
	}

	// Hostile symbol count claiming 500,000 symbols in tiny bucket buffer.
	var craftedBkt binWriter
	craftedBkt.writeRaw([]byte(casBucketMagic))
	craftedBkt.writeUvarint(0)
	craftedBkt.writeUvarint(500_000)
	zCraftedBkt, err := compressZstd(craftedBkt.buf, maxCASShardBytes)
	if err != nil {
		t.Fatalf("compressZstd(craftedBkt): %v", err)
	}
	if _, err := DecodeCASSymbolBucket(zCraftedBkt); !errors.Is(err, ErrInvalidSCIP) {
		t.Fatalf("DecodeCASSymbolBucket(OOM sym count) = %v, want ErrInvalidSCIP", err)
	}

	// Trailing garbage bytes after valid frame must be rejected.
	var trailing binWriter
	trailing.writeRaw([]byte(casBucketMagic))
	trailing.writeUvarint(0)
	trailing.writeUvarint(0)
	trailing.writeRaw([]byte("extra"))
	zTrailing, err := compressZstd(trailing.buf, maxCASShardBytes)
	if err != nil {
		t.Fatalf("compressZstd(trailing): %v", err)
	}
	if _, err := DecodeCASSymbolBucket(zTrailing); !errors.Is(err, ErrInvalidSCIP) {
		t.Fatalf("DecodeCASSymbolBucket(trailing) = %v, want ErrInvalidSCIP", err)
	}
}

func buildSyntheticRepoSCIP(fileCount int) *SCIPIndex {
	const (
		sharedLogSym = "scip-go gomod example.com/monorepo v1.0.0 core/Log()."
		ifaceSym     = "scip-go gomod example.com/monorepo v1.0.0 core/Service#"
	)

	docs := make([]SCIPDocument, 0, fileCount)
	for i := 0; i < fileCount; i++ {
		fnSym := fmt.Sprintf("scip-go gomod example.com/monorepo v1.0.0 pkg%03d/Handle%03d().", i, i)
		typeSym := fmt.Sprintf("scip-go gomod example.com/monorepo v1.0.0 pkg%03d/Service%03d#", i, i)

		syms := []SCIPSymbolInfo{
			{
				Symbol:        fnSym,
				DisplayName:   fmt.Sprintf("Handle%03d", i),
				Kind:          17,
				SignatureText: fmt.Sprintf("func Handle%03d(ctx context.Context) error", i),
				SignatureLang: "go",
				Documentation: []string{fmt.Sprintf("Handle%03d processes request batch %d.", i, i)},
			},
			{
				Symbol:        typeSym,
				DisplayName:   fmt.Sprintf("Service%03d", i),
				Kind:          49,
				SignatureText: fmt.Sprintf("type Service%03d struct", i),
				SignatureLang: "go",
			},
			{
				Symbol:      "local 0",
				DisplayName: "req",
				Kind:        37,
			},
		}
		if i%20 == 0 {
			syms[1].Relationships = []SCIPRelationship{{Symbol: ifaceSym, IsImplementation: true}}
		}

		occs := []SCIPOccurrence{
			{StartLine: 5, StartCol: 6, EndLine: 5, EndCol: 16, Symbol: typeSym, SymbolRoles: RoleDefinition},
			{StartLine: 10, StartCol: 6, EndLine: 10, EndCol: 15, Symbol: fnSym, SymbolRoles: RoleDefinition},
			{StartLine: 10, StartCol: 16, EndLine: 10, EndCol: 19, Symbol: "local 0", SymbolRoles: RoleDefinition},
			{StartLine: 12, StartCol: 2, EndLine: 12, EndCol: 5, Symbol: "local 0", SymbolRoles: RoleReadAccess},
			{StartLine: 14, StartCol: 2, EndLine: 14, EndCol: 5, Symbol: sharedLogSym, SymbolRoles: RoleReadAccess},
		}
		if i == 0 {
			syms = append(syms,
				SCIPSymbolInfo{Symbol: sharedLogSym, DisplayName: "Log", Kind: 17, SignatureText: "func Log(msg string)", SignatureLang: "go"},
				SCIPSymbolInfo{Symbol: ifaceSym, DisplayName: "Service", Kind: 21, SignatureText: "type Service interface", SignatureLang: "go"},
			)
			occs = append(occs,
				SCIPOccurrence{StartLine: 2, StartCol: 6, EndLine: 2, EndCol: 9, Symbol: sharedLogSym, SymbolRoles: RoleDefinition},
				SCIPOccurrence{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 13, Symbol: ifaceSym, SymbolRoles: RoleDefinition},
			)
		}

		docs = append(docs, SCIPDocument{
			RelativePath: fmt.Sprintf("pkg%03d/file_%03d.go", i, i),
			Language:     "go",
			Symbols:      syms,
			Occurrences:  occs,
		})
	}

	return &SCIPIndex{
		Metadata:  SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.2.0"},
		Documents: docs,
	}
}

func TestCASOChangedDeltaAndCrossCommitCacheReuse(t *testing.T) {
	ctx := context.Background()
	const fileCount = 200

	objs := newCountingObjectStore()
	store := NewShardStore(objs)
	opts := CompileOptions{SliceIncludedPaths: []string{"/org/monorepo"}}

	baseSCIP := EncodeSCIPIndex(buildSyntheticRepoSCIP(fileCount))
	baseRoot := RootObjectKey("slice_mono", "ci_commit_1")

	baseRes, err := store.CompileAndStoreSCIP(ctx, baseRoot, baseSCIP, opts)
	if err != nil {
		t.Fatalf("CompileAndStoreSCIP(base): %v", err)
	}
	if baseRes.DocumentCount != fileCount {
		t.Fatalf("base DocumentCount = %d, want %d", baseRes.DocumentCount, fileCount)
	}

	baseManifest, err := store.GetManifest(ctx, baseRoot)
	if err != nil {
		t.Fatalf("GetManifest(base): %v", err)
	}
	if !baseManifest.IsSupported() || baseManifest.Version != ManifestFormatVersion {
		t.Fatalf("expected CAS manifest v%d, got v=%d supported=%v", ManifestFormatVersion, baseManifest.Version, baseManifest.IsSupported())
	}
	if baseManifest.BucketCount != SymbolBucketCount {
		t.Fatalf("BucketCount = %d, want %d", baseManifest.BucketCount, SymbolBucketCount)
	}
	if len(baseManifest.FileBlobs) != fileCount {
		t.Fatalf("len(FileBlobs) = %d, want %d", len(baseManifest.FileBlobs), fileCount)
	}
	if baseManifest.CASPrefix != "codeintel/cas/slice_mono" {
		t.Fatalf("CASPrefix = %q, want codeintel/cas/slice_mono", baseManifest.CASPrefix)
	}
	if len(baseManifest.AllFilePaths()) != fileCount {
		t.Fatalf("AllFilePaths() = %d, want %d", len(baseManifest.AllFilePaths()), fileCount)
	}

	// Warm ShardStore caches on commit 1 for an untouched file and untouched symbol.
	untouchedPath := "/org/monorepo/pkg007/file_007.go"
	untouchedSym := "scip-go gomod example.com/monorepo v1.0.0 pkg007/Handle007()."
	if fs, err := store.GetFileShard(ctx, baseRoot, untouchedPath); err != nil || fs == nil {
		t.Fatalf("warm GetFileShard(base, file_007): (%v, %v)", fs, err)
	}
	if rec, err := store.GetSymbol(ctx, baseRoot, untouchedSym); err != nil || rec == nil || rec.DisplayName != "Handle007" {
		t.Fatalf("warm GetSymbol(base, Handle007): (%+v, %v)", rec, err)
	}

	// Update ONLY 1 file out of 200 (pkg042/file_042.go) via O(changed) delta.
	updatedSym := "scip-go gomod example.com/monorepo v1.0.0 pkg042/Handle042()."
	updatedType := "scip-go gomod example.com/monorepo v1.0.0 pkg042/Service042#"
	sharedLogSym := "scip-go gomod example.com/monorepo v1.0.0 core/Log()."
	deltaSCIP := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.2.0"},
		Documents: []SCIPDocument{
			{
				RelativePath: "pkg042/file_042.go",
				Language:     "go",
				Symbols: []SCIPSymbolInfo{
					{
						Symbol:        updatedSym,
						DisplayName:   "Handle042",
						Kind:          17,
						SignatureText: "func Handle042(ctx context.Context, retries int) error",
						SignatureLang: "go",
						Documentation: []string{"Updated Handle042 docs."},
					},
					{
						Symbol:        updatedType,
						DisplayName:   "Service042",
						Kind:          49,
						SignatureText: "type Service042 struct",
						SignatureLang: "go",
					},
				},
				Occurrences: []SCIPOccurrence{
					{StartLine: 5, StartCol: 6, EndLine: 5, EndCol: 16, Symbol: updatedType, SymbolRoles: RoleDefinition},
					{StartLine: 20, StartCol: 6, EndLine: 20, EndCol: 15, Symbol: updatedSym, SymbolRoles: RoleDefinition},
					{StartLine: 24, StartCol: 2, EndLine: 24, EndCol: 5, Symbol: sharedLogSym, SymbolRoles: RoleReadAccess},
				},
			},
		},
	})

	objs.resetStats()
	deltaRoot := RootObjectKey("slice_mono", "ci_commit_2")
	deltaRes, err := store.CompileAndStoreSCIPDelta(ctx, deltaRoot, baseRoot, deltaSCIP, DeltaCompileOptions{
		CompileOptions: opts,
	})
	if err != nil {
		t.Fatalf("CompileAndStoreSCIPDelta: %v", err)
	}

	// Assert strict O(changed) ObjectStore I/O.
	docGets := objs.countKeysMatching(objs.getKeys, "/doc/")
	symGets := objs.countKeysMatching(objs.getKeys, "/sym/")
	docPuts := objs.countKeysMatching(objs.putKeys, "/doc/")
	symPuts := objs.countKeysMatching(objs.putKeys, "/sym/")
	manifestPuts := objs.countKeysMatching(objs.putKeys, "/manifest.json.gz")

	if docGets != 1 {
		t.Fatalf("O(changed) violation: delta read %d doc blobs, want exactly 1 (out of %d files)", docGets, fileCount)
	}
	if docPuts != 1 {
		t.Fatalf("O(changed) violation: delta wrote %d doc blobs, want exactly 1", docPuts)
	}
	if symGets == 0 || symGets > 4 {
		t.Fatalf("O(changed) violation: delta read %d symbol buckets, want 1..4 out of %d populated buckets", symGets, len(baseManifest.SymbolBucketKeys))
	}
	if symPuts == 0 || symPuts > 4 {
		t.Fatalf("O(changed) violation: delta wrote %d symbol buckets, want 1..4", symPuts)
	}
	if manifestPuts != 1 {
		t.Fatalf("expected 1 manifest Put, got %d", manifestPuts)
	}

	// Verify exact counts (removed local 0's 2 occurrences -> baseOcc - 2; removed local 0 symbol -> baseSym - 1).
	if deltaRes.DocumentCount != fileCount {
		t.Fatalf("delta DocumentCount = %d, want %d", deltaRes.DocumentCount, fileCount)
	}
	if deltaRes.OccurrenceCount != baseRes.OccurrenceCount-2 {
		t.Fatalf("delta OccurrenceCount = %d, want %d", deltaRes.OccurrenceCount, baseRes.OccurrenceCount-2)
	}
	if deltaRes.SymbolCount != baseRes.SymbolCount-1 {
		t.Fatalf("delta SymbolCount = %d, want %d", deltaRes.SymbolCount, baseRes.SymbolCount-1)
	}

	rec42, err := store.GetSymbol(ctx, deltaRoot, updatedSym)
	if err != nil || rec42 == nil || len(rec42.Definitions) != 1 || rec42.Definitions[0].StartLine != 20 {
		t.Fatalf("GetSymbol(Handle042) = %+v, err=%v; want line 20", rec42, err)
	}
	if !strings.Contains(rec42.HoverMarkdown, "Updated Handle042 docs.") {
		t.Fatalf("Handle042 hover not updated: %q", rec42.HoverMarkdown)
	}
	if staleLocal, err := store.GetSymbol(ctx, deltaRoot, "local:/org/monorepo/pkg042/file_042.go:0"); err != nil || staleLocal != nil {
		t.Fatalf("stale local symbol survived delta: %+v, err=%v", staleLocal, err)
	}

	// Verify cross-commit cache reuse for untouched files & symbol buckets.
	deltaManifest, err := store.GetManifest(ctx, deltaRoot)
	if err != nil {
		t.Fatalf("GetManifest(delta): %v", err)
	}
	objs.resetStats()
	fs7, err := store.GetFileShard(ctx, deltaRoot, untouchedPath)
	if err != nil || fs7 == nil || len(fs7.Occurrences) != 5 {
		t.Fatalf("GetFileShard(delta, file_007) = (%+v, %v)", fs7, err)
	}
	if objs.countKeysMatching(objs.getKeys, "/doc/") != 0 {
		t.Fatalf("expected 0 doc Gets for unchanged file across commit upgrade (cache-warm), got %v", objs.getKeys)
	}
	b7 := SymbolBucketIndex(untouchedSym)
	if deltaManifest.SymbolBucketKeys[b7] == baseManifest.SymbolBucketKeys[b7] {
		objs.resetStats()
		rec7, err := store.GetSymbol(ctx, deltaRoot, untouchedSym)
		if err != nil || rec7 == nil || rec7.DisplayName != "Handle007" {
			t.Fatalf("GetSymbol(delta, Handle007) = (%+v, %v)", rec7, err)
		}
		if objs.countKeysMatching(objs.getKeys, "/sym/") != 0 {
			t.Fatalf("expected 0 sym bucket Gets for untouched symbol across commit upgrade (cache-warm), got %v", objs.getKeys)
		}
	}

	// Verify PutIfAbsent deduplication skips 100% of doc & symbol bucket writes on duplicate compile.
	objs.resetStats()
	dupRoot := RootObjectKey("slice_mono", "ci_commit_1_dup")
	if _, err := store.CompileAndStoreSCIP(ctx, dupRoot, baseSCIP, opts); err != nil {
		t.Fatalf("CompileAndStoreSCIP(dup): %v", err)
	}
	if objs.countKeysMatching(objs.putKeys, "/doc/") != 0 || objs.countKeysMatching(objs.putKeys, "/sym/") != 0 {
		t.Fatalf("expected 0 new doc/sym Puts on duplicate compile via PutIfAbsent, got puts=%d skips=%d", len(objs.putKeys), objs.putIfAbsentSkips)
	}
	if objs.putIfAbsentSkips < fileCount {
		t.Fatalf("expected >= %d PutIfAbsent skips, got %d", fileCount, objs.putIfAbsentSkips)
	}
}

func TestFastForwardManifestZeroChangeAndDeleteOnly(t *testing.T) {
	ctx := context.Background()
	objs := newCountingObjectStore()
	store := NewShardStore(objs)
	opts := CompileOptions{SliceIncludedPaths: []string{"/org/monorepo"}}

	baseSCIP := EncodeSCIPIndex(buildSyntheticRepoSCIP(50))
	baseRoot := RootObjectKey("slice_ff", "ci_base")
	baseRes, err := store.CompileAndStoreSCIP(ctx, baseRoot, baseSCIP, opts)
	if err != nil {
		t.Fatalf("CompileAndStoreSCIP(base): %v", err)
	}
	if _, err := store.GetManifest(ctx, baseRoot); err != nil {
		t.Fatalf("GetManifest(base): %v", err)
	}

	// 1. Docs-only / zero-change fast-forward: EXACTLY 1 Put (manifest only), 0 doc/sym I/O.
	objs.resetStats()
	ffRoot := RootObjectKey("slice_ff", "ci_docs_only")
	ffRes, err := store.FastForwardManifest(ctx, ffRoot, baseRoot, nil, opts)
	if err != nil {
		t.Fatalf("FastForwardManifest(zero-change): %v", err)
	}
	if len(objs.putKeys) != 1 || !strings.HasSuffix(objs.putKeys[0], "/manifest.json.gz") {
		t.Fatalf("zero-change fast-forward puts = %v, want single manifest.json.gz Put", objs.putKeys)
	}
	if objs.countKeysMatching(objs.getKeys, "/doc/") != 0 || objs.countKeysMatching(objs.getKeys, "/sym/") != 0 {
		t.Fatalf("zero-change fast-forward must perform 0 doc/sym Gets, got %v", objs.getKeys)
	}
	if ffRes.DocumentCount != baseRes.DocumentCount || ffRes.SymbolCount != baseRes.SymbolCount || ffRes.OccurrenceCount != baseRes.OccurrenceCount {
		t.Fatalf("fast-forward counts mismatch: got %+v, want %+v", ffRes, baseRes)
	}

	// 2. Delete-only fast-forward (removes pkg020/file_020.go, which implements core/Service#).
	objs.resetStats()
	delRoot := RootObjectKey("slice_ff", "ci_delete_only")
	delRes, err := store.FastForwardManifest(ctx, delRoot, ffRoot, []string{"pkg020/file_020.go"}, opts)
	if err != nil {
		t.Fatalf("FastForwardManifest(delete-only): %v", err)
	}
	if delRes.DocumentCount != 49 {
		t.Fatalf("delete-only DocumentCount = %d, want 49", delRes.DocumentCount)
	}
	if docGets := objs.countKeysMatching(objs.getKeys, "/doc/"); docGets != 1 {
		t.Fatalf("delete-only read %d doc blobs, want 1", docGets)
	}
	if docPuts := objs.countKeysMatching(objs.putKeys, "/doc/"); docPuts != 0 {
		t.Fatalf("delete-only wrote %d doc blobs, want 0", docPuts)
	}
	if ok, _ := store.HasFile(ctx, delRoot, "/org/monorepo/pkg020/file_020.go"); ok {
		t.Fatalf("expected pkg020/file_020.go deleted")
	}
	ifaceRec, err := store.GetSymbol(ctx, delRoot, "scip-go gomod example.com/monorepo v1.0.0 core/Service#")
	if err != nil || ifaceRec == nil {
		t.Fatalf("GetSymbol(Service#): %+v, err=%v", ifaceRec, err)
	}
	if len(ifaceRec.Implementations) != 2 {
		t.Fatalf("Service# implementations = %+v, want 2 (file_000 and file_040)", ifaceRec.Implementations)
	}
	for _, impl := range ifaceRec.Implementations {
		if impl.Path == "/org/monorepo/pkg020/file_020.go" {
			t.Fatalf("deleted file_020.go still present in Service# implementations: %+v", ifaceRec.Implementations)
		}
	}

	// 3. Security: AllowPath violation & traversal rejected on FastForwardManifest.
	_, err = store.FastForwardManifest(ctx, RootObjectKey("slice_ff", "ci_forbid"), baseRoot, nil, CompileOptions{
		SliceIncludedPaths: []string{"/org/monorepo"},
		AllowPath:          func(p string) bool { return false },
	})
	if !errors.Is(err, ErrBaseIndexForbidden) {
		t.Fatalf("FastForwardManifest(forbidden) err = %v, want ErrBaseIndexForbidden", err)
	}
	_, err = store.FastForwardManifest(ctx, RootObjectKey("slice_ff", "ci_trav"), baseRoot, []string{"../secret.go"}, opts)
	if !errors.Is(err, ErrInvalidSCIP) {
		t.Fatalf("FastForwardManifest(traversal) err = %v, want ErrInvalidSCIP", err)
	}
}

func TestCASReferenceSafeGarbageCollection(t *testing.T) {
	ctx := context.Background()
	objs := newCountingObjectStore()
	store := NewShardStore(objs)
	opts := CompileOptions{SliceIncludedPaths: []string{"/org/monorepo"}}

	baseSCIP := EncodeSCIPIndex(buildSyntheticRepoSCIP(10))
	root1 := RootObjectKey("slice_gc", "ci_1")
	if _, err := store.CompileAndStoreSCIP(ctx, root1, baseSCIP, opts); err != nil {
		t.Fatalf("CompileAndStoreSCIP(root1): %v", err)
	}

	// Delta modifies ONLY pkg003/file_003.go; the other 9 files are shared.
	deltaSCIP := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.2.0"},
		Documents: []SCIPDocument{
			{
				RelativePath: "pkg003/file_003.go",
				Language:     "go",
				Symbols: []SCIPSymbolInfo{
					{
						Symbol:        "scip-go gomod example.com/monorepo v1.0.0 pkg003/Handle003().",
						DisplayName:   "Handle003",
						Kind:          17,
						SignatureText: "func Handle003(v2 bool)",
					},
				},
				Occurrences: []SCIPOccurrence{
					{StartLine: 9, StartCol: 6, EndLine: 9, EndCol: 15, Symbol: "scip-go gomod example.com/monorepo v1.0.0 pkg003/Handle003().", SymbolRoles: RoleDefinition},
				},
			},
		},
	})
	root2 := RootObjectKey("slice_gc", "ci_2")
	if _, err := store.CompileAndStoreSCIPDelta(ctx, root2, root1, deltaSCIP, DeltaCompileOptions{CompileOptions: opts}); err != nil {
		t.Fatalf("CompileAndStoreSCIPDelta(root2): %v", err)
	}

	m1, err := store.GetManifest(ctx, root1)
	if err != nil {
		t.Fatalf("GetManifest(root1): %v", err)
	}
	m2, err := store.GetManifest(ctx, root2)
	if err != nil {
		t.Fatalf("GetManifest(root2): %v", err)
	}

	oldFile3Key := m1.FileBlobs["/org/monorepo/pkg003/file_003.go"].Key
	sharedFile1Key := m1.FileBlobs["/org/monorepo/pkg001/file_001.go"].Key
	if oldFile3Key == m2.FileBlobs["/org/monorepo/pkg003/file_003.go"].Key {
		t.Fatalf("expected file_003 key to change across delta")
	}
	if sharedFile1Key != m2.FileBlobs["/org/monorepo/pkg001/file_001.go"].Key {
		t.Fatalf("expected file_001 key to be shared across delta")
	}

	// Reference-safe GC: keep everything referenced by root2, retire root1.
	keepKeys, err := store.CollectReferencedCASKeys(ctx, []string{root2})
	if err != nil {
		t.Fatalf("CollectReferencedCASKeys: %v", err)
	}
	if err := store.DeleteUnreferencedCASKeys(ctx, root1, keepKeys); err != nil {
		t.Fatalf("DeleteUnreferencedCASKeys: %v", err)
	}

	if objs.exists(manifestObjectKey(root1)) {
		t.Fatalf("expected root1 manifest to be deleted")
	}
	if objs.exists(oldFile3Key) {
		t.Fatalf("expected unreferenced old file_003 CAS blob %s to be deleted", oldFile3Key)
	}
	if !objs.exists(sharedFile1Key) {
		t.Fatalf("shared CAS blob %s was wrongly deleted", sharedFile1Key)
	}
	if !objs.exists(manifestObjectKey(root2)) {
		t.Fatalf("active root2 manifest was wrongly deleted")
	}

	// Verify root2 is 100% readable from a brand-new cold ShardStore.
	cold := NewShardStore(objs)
	for i := 0; i < 10; i++ {
		p := fmt.Sprintf("/org/monorepo/pkg%03d/file_%03d.go", i, i)
		fs, err := cold.GetFileShard(ctx, root2, p)
		if err != nil || fs == nil {
			t.Fatalf("cold GetFileShard(root2, %s) = (%v, %v)", p, fs, err)
		}
		sym := fmt.Sprintf("scip-go gomod example.com/monorepo v1.0.0 pkg%03d/Handle%03d().", i, i)
		rec, err := cold.GetSymbol(ctx, root2, sym)
		if err != nil || rec == nil {
			t.Fatalf("cold GetSymbol(root2, %s) = (%v, %v)", sym, rec, err)
		}
	}
}

func buildRealisticDensityRepoSCIP(fileCount, occsPerFile int) *SCIPIndex {
	base := buildSyntheticRepoSCIP(fileCount)
	const sharedLogSym = "scip-go gomod example.com/monorepo v1.0.0 core/Log()."
	for i := range base.Documents {
		doc := &base.Documents[i]
		fnSym := fmt.Sprintf("scip-go gomod example.com/monorepo v1.0.0 pkg%03d/Handle%03d().", i, i)
		typeSym := fmt.Sprintf("scip-go gomod example.com/monorepo v1.0.0 pkg%03d/Service%03d#", i, i)
		for line := 20; len(doc.Occurrences) < occsPerFile; line += 2 {
			sym := fnSym
			if line%4 == 0 {
				sym = typeSym
			} else if line%6 == 0 {
				sym = sharedLogSym
			} else if line%3 == 0 {
				sym = "local 0"
			}
			doc.Occurrences = append(doc.Occurrences, SCIPOccurrence{
				StartLine:   int32(line),
				StartCol:    4,
				EndLine:     int32(line),
				EndCol:      14,
				Symbol:      sym,
				SymbolRoles: RoleReadAccess,
			})
		}
	}
	return base
}

func BenchmarkCASDelta(b *testing.B) {
	ctx := context.Background()
	rawSCIP := EncodeSCIPIndex(buildRealisticDensityRepoSCIP(200, 60))
	opts := CompileOptions{SliceIncludedPaths: []string{"/org/monorepo"}}

	deltaSCIP := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.2.0"},
		Documents: []SCIPDocument{
			{
				RelativePath: "pkg050/file_050.go",
				Language:     "go",
				Symbols: []SCIPSymbolInfo{
					{Symbol: "scip-go gomod example.com/monorepo v1.0.0 pkg050/Handle050().", DisplayName: "Handle050", Kind: 17},
				},
				Occurrences: []SCIPOccurrence{
					{StartLine: 11, StartCol: 6, EndLine: 11, EndCol: 15, Symbol: "scip-go gomod example.com/monorepo v1.0.0 pkg050/Handle050().", SymbolRoles: RoleDefinition},
					{StartLine: 15, StartCol: 2, EndLine: 15, EndCol: 5, Symbol: "scip-go gomod example.com/monorepo v1.0.0 core/Log().", SymbolRoles: RoleReadAccess},
				},
			},
		},
	})

	store := NewShardStore(newCountingObjectStore())
	baseRoot := RootObjectKey("slice_bench", "cas_base")
	if _, err := store.CompileAndStoreSCIP(ctx, baseRoot, rawSCIP, opts); err != nil {
		b.Fatalf("CompileAndStoreSCIP: %v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		root := RootObjectKey("slice_bench", fmt.Sprintf("cas_d_%d", i))
		if _, err := store.CompileAndStoreSCIPDelta(ctx, root, baseRoot, deltaSCIP, DeltaCompileOptions{CompileOptions: opts}); err != nil {
			b.Fatalf("CAS delta: %v", err)
		}
	}
}
