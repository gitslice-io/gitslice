package searchshard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/filesystem"
)

var _ objectstore.Store = (*countingStore)(nil)

// countingStore is an in-memory objectstore.Store that enforces exact
// byte-range semantics and records full-read vs range-read telemetry per key.
type countingStore struct {
	mu          sync.Mutex
	data        map[string][]byte
	fullReads   map[string]int64
	rangeReads  map[string]int64
	bytesByKey  map[string]int64
	totalReads  int64
	gidxFullGet int64
}

func newCountingStore() *countingStore {
	return &countingStore{
		data:       make(map[string][]byte),
		fullReads:  make(map[string]int64),
		rangeReads: make(map[string]int64),
		bytesByKey: make(map[string]int64),
	}
}

func (s *countingStore) Put(_ context.Context, key string, r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.data[key] = raw
	s.mu.Unlock()
	return nil
}

func (s *countingStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	raw, ok := s.data[key]
	if !ok {
		s.mu.Unlock()
		return nil, fmt.Errorf("object not found: %s", key)
	}
	s.totalReads++
	isFull := offset == 0 && length == 0
	if isFull {
		s.fullReads[key]++
		if strings.HasSuffix(key, ".gidx") {
			s.gidxFullGet++
		}
	} else {
		s.rangeReads[key]++
	}
	var slice []byte
	if isFull {
		slice = raw
	} else {
		if offset < 0 || int(offset) > len(raw) {
			s.mu.Unlock()
			return nil, io.EOF
		}
		end := len(raw)
		if length > 0 && int(offset+length) < end {
			end = int(offset + length)
		}
		slice = raw[offset:end]
	}
	s.bytesByKey[key] += int64(len(slice))
	s.mu.Unlock()
	return io.NopCloser(bytes.NewReader(slice)), nil
}

func (s *countingStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	delete(s.data, key)
	s.mu.Unlock()
	return nil
}

func (s *countingStore) resetStats() {
	s.mu.Lock()
	s.fullReads = make(map[string]int64)
	s.rangeReads = make(map[string]int64)
	s.bytesByKey = make(map[string]int64)
	s.totalReads = 0
	s.gidxFullGet = 0
	s.mu.Unlock()
}

func makeSyntheticCorpus(numDirs, filesPerDir int) []InputFile {
	files := make([]InputFile, 0, numDirs*filesPerDir)
	for d := 0; d < numDirs; d++ {
		dir := fmt.Sprintf("svc_%02d/pkg", d)
		for f := 0; f < filesPerDir; f++ {
			p := fmt.Sprintf("%s/file_%03d.go", dir, f)
			var b strings.Builder
			fmt.Fprintf(&b, "package pkg\n\nimport \"context\"\n\n")
			fmt.Fprintf(&b, "// SharedBoilerplateHandler handles standard RPC requests in dir %02d file %03d.\n", d, f)
			fmt.Fprintf(&b, "func Handle_%02d_%03d(ctx context.Context) error {\n", d, f)
			fmt.Fprintf(&b, "\tif ctx == nil {\n\t\treturn errCommonFailure\n\t}\n")
			if d == 3 && f == 7 {
				fmt.Fprintf(&b, "\treturn AcquireLeaseWithRetry(ctx, \"unique_needle_token_99\")\n")
			} else if d == 5 && f == 2 {
				fmt.Fprintf(&b, "\treturn AcquireLeaseWithRetry(ctx, \"secondary_callsite\")\n")
			} else {
				fmt.Fprintf(&b, "\treturn processStandardBatch(ctx, %d)\n", d*100+f)
			}
			fmt.Fprintf(&b, "}\n")
			if d == 3 && f == 7 {
				fmt.Fprintf(&b, "\nfunc AcquireLeaseWithRetry(ctx context.Context, key string) error {\n\treturn nil\n}\n")
			}
			files = append(files, InputFile{
				Path:    p,
				Content: []byte(b.String()),
			})
		}
	}
	return files
}

func TestBuildAndQueryRangeReadInvariants(t *testing.T) {
	ctx := context.Background()
	store := newCountingStore()
	files := makeSyntheticCorpus(8, 25) // 200 files across 8 directories

	manifest, manifestID, err := BuildShardedIndex(ctx, store, "commit-abc123", files, BuildOptions{
		TargetShardBytes: 8 * 1024, // force multiple shards (~10+ shards)
		MaxFilesPerShard: 25,
		FileBlockSize:    16,
		StoreBlobs:       true,
	})
	if err != nil {
		t.Fatalf("BuildShardedIndex failed: %v", err)
	}
	if len(manifest.Shards) < 8 {
		t.Fatalf("expected >=8 shards, got %d", len(manifest.Shards))
	}

	// Verify manifest round-trip.
	loaded, err := LoadManifest(ctx, store, manifestID)
	if err != nil {
		t.Fatalf("LoadManifest failed: %v", err)
	}
	if loaded.CommitHash != "commit-abc123" || loaded.TotalFiles != len(files) {
		t.Fatalf("unexpected loaded manifest: %+v", loaded)
	}

	var totalGIDXBytes int64
	for _, sh := range manifest.Shards {
		totalGIDXBytes += sh.DataBytes
	}

	reader := NewReader(store, ReaderOptions{TOCCacheSize: 64})
	store.resetStats()

	// 1. Cold rare literal search.
	res, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
		Pattern:       "unique_needle_token_99",
		CaseSensitive: true,
	})
	if err != nil {
		t.Fatalf("SearchCode failed: %v", err)
	}
	if len(res.Matches) != 1 || res.Matches[0].Path != "svc_03/pkg/file_007.go" {
		t.Fatalf("unexpected matches: %+v", res.Matches)
	}
	if store.gidxFullGet != 0 {
		t.Fatalf("expected 0 full reads of .gidx objects, got %d", store.gidxFullGet)
	}
	if res.Stats.ShardsMatchedTOC != 1 {
		t.Fatalf("expected exactly 1 shard to match TOC for unique needle, got %d", res.Stats.ShardsMatchedTOC)
	}
	if res.Stats.BlobsFetched != 1 {
		t.Fatalf("expected exactly 1 raw blob fetch, got %d", res.Stats.BlobsFetched)
	}
	if res.Stats.BytesRead >= totalGIDXBytes/10 {
		t.Fatalf("expected range-read bytes (%d) to be <10%% of total .gidx size (%d)", res.Stats.BytesRead, totalGIDXBytes)
	}

	// 2. Warm TOC search should incur 0 TOC misses.
	resWarm, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
		Pattern:       "UNIQUE_NEEDLE_TOKEN_99",
		CaseSensitive: false,
	})
	if err != nil {
		t.Fatalf("warm SearchCode failed: %v", err)
	}
	if len(resWarm.Matches) != 1 {
		t.Fatalf("expected 1 case-insensitive match, got %d", len(resWarm.Matches))
	}
	if resWarm.Stats.TOCCacheMisses != 0 || resWarm.Stats.TOCCacheHits != int64(len(manifest.Shards)) {
		t.Fatalf("expected warm TOC cache hits=%d misses=0, got hits=%d misses=%d",
			len(manifest.Shards), resWarm.Stats.TOCCacheHits, resWarm.Stats.TOCCacheMisses)
	}

	// 3. Regex alternation search.
	resRegex, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
		Pattern: `(unique_needle_token_99|secondary_callsite)`,
		Regex:   true,
	})
	if err != nil {
		t.Fatalf("regex SearchCode failed: %v", err)
	}
	if len(resRegex.Matches) != 2 {
		t.Fatalf("expected 2 regex matches, got %+v", resRegex.Matches)
	}
	if store.gidxFullGet != 0 {
		t.Fatalf("expected 0 full .gidx reads after regex query, got %d", store.gidxFullGet)
	}

	// 4. FindSymbols (exact, zero blob fetches).
	symRes, err := reader.FindSymbols(ctx, manifest, FindSymbolsRequest{
		Name: "acquireleasewithretry",
		Kind: "function",
	})
	if err != nil {
		t.Fatalf("FindSymbols failed: %v", err)
	}
	if len(symRes.Symbols) != 1 || symRes.Symbols[0].Path != "svc_03/pkg/file_007.go" {
		t.Fatalf("unexpected symbols: %+v", symRes.Symbols)
	}
	if symRes.Stats.BlobsFetched != 0 {
		t.Fatalf("FindSymbols must not fetch raw blobs, got %d", symRes.Stats.BlobsFetched)
	}

	// 5. FindReferences (across declaration + both call sites, zero blob fetches).
	refRes, err := reader.FindReferences(ctx, manifest, FindReferencesRequest{
		Symbol: "AcquireLeaseWithRetry",
	})
	if err != nil {
		t.Fatalf("FindReferences failed: %v", err)
	}
	if len(refRes.References) < 3 {
		t.Fatalf("expected >=3 references (decl + 2 calls), got %+v", refRes.References)
	}
	if refRes.Stats.BlobsFetched != 0 {
		t.Fatalf("FindReferences must not fetch raw blobs, got %d", refRes.Stats.BlobsFetched)
	}
}

func TestSlicePrefixRoutingAndIsolation(t *testing.T) {
	ctx := context.Background()
	store := newCountingStore()
	files := makeSyntheticCorpus(8, 25)

	manifest, _, err := BuildShardedIndex(ctx, store, "commit-prefix", files, BuildOptions{
		TargetShardBytes: 8 * 1024,
		MaxFilesPerShard: 25,
		StoreBlobs:       true,
	})
	if err != nil {
		t.Fatalf("BuildShardedIndex failed: %v", err)
	}

	reader := NewReader(store, ReaderOptions{})
	res, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
		Pattern:      "AcquireLeaseWithRetry",
		PathPrefixes: []string{"svc_05/"},
	})
	if err != nil {
		t.Fatalf("SearchCode failed: %v", err)
	}
	if res.Stats.ShardsRouted >= res.Stats.ShardsTotal {
		t.Fatalf("expected prefix routing to prune shards: routed=%d total=%d", res.Stats.ShardsRouted, res.Stats.ShardsTotal)
	}
	if len(res.Matches) != 1 || !strings.HasPrefix(res.Matches[0].Path, "svc_05/") {
		t.Fatalf("expected only svc_05 match, got %+v", res.Matches)
	}
}

func TestCommitDeltaOverlayExactness(t *testing.T) {
	ctx := context.Background()
	store := newCountingStore()
	files := makeSyntheticCorpus(4, 15)

	manifest, _, err := BuildShardedIndex(ctx, store, "base-commit", files, BuildOptions{
		TargetShardBytes: 8 * 1024,
		MaxFilesPerShard: 15,
		StoreBlobs:       true,
	})
	if err != nil {
		t.Fatalf("BuildShardedIndex failed: %v", err)
	}

	reader := NewReader(store, ReaderOptions{})

	delta := &DeltaOverlay{
		// Delete svc_03/pkg/file_007.go (which defined AcquireLeaseWithRetry and unique_needle_token_99).
		Deleted: []string{"svc_03/pkg/file_007.go"},
		// Modify svc_01/pkg/file_000.go and add svc_02/pkg/brand_new.go.
		Upserted: []InputFile{
			{
				Path:    "svc_01/pkg/file_000.go",
				Content: []byte("package pkg\n\nfunc FreshReplacementSymbol() string {\n\treturn \"fresh_delta_marker\"\n}\n"),
			},
			{
				Path:    "svc_02/pkg/brand_new.go",
				Content: []byte("package pkg\n\nfunc BrandNewCaller() string {\n\treturn FreshReplacementSymbol()\n}\n"),
			},
		},
	}

	// Deleted needle must disappear.
	delRes, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
		Pattern: "unique_needle_token_99",
		Delta:   delta,
	})
	if err != nil {
		t.Fatalf("SearchCode deleted check failed: %v", err)
	}
	if len(delRes.Matches) != 0 {
		t.Fatalf("expected deleted file to be suppressed, got %+v", delRes.Matches)
	}

	// Old function in modified file must disappear.
	modOldRes, err := reader.FindSymbols(ctx, manifest, FindSymbolsRequest{
		Name:  "Handle_01_000",
		Delta: delta,
	})
	if err != nil {
		t.Fatalf("FindSymbols old modified check failed: %v", err)
	}
	if len(modOldRes.Symbols) != 0 {
		t.Fatalf("expected replaced symbol Handle_01_000 to be suppressed, got %+v", modOldRes.Symbols)
	}

	// New symbol in modified file and new caller in added file must both appear.
	newSymRes, err := reader.FindSymbols(ctx, manifest, FindSymbolsRequest{
		Name:  "FreshReplacementSymbol",
		Delta: delta,
	})
	if err != nil {
		t.Fatalf("FindSymbols new check failed: %v", err)
	}
	if len(newSymRes.Symbols) != 1 || newSymRes.Symbols[0].Path != "svc_01/pkg/file_000.go" {
		t.Fatalf("expected FreshReplacementSymbol in svc_01/pkg/file_000.go, got %+v", newSymRes.Symbols)
	}

	newRefRes, err := reader.FindReferences(ctx, manifest, FindReferencesRequest{
		Symbol: "FreshReplacementSymbol",
		Delta:  delta,
	})
	if err != nil {
		t.Fatalf("FindReferences delta check failed: %v", err)
	}
	if len(newRefRes.References) != 2 {
		t.Fatalf("expected 2 delta references (decl + caller), got %+v", newRefRes.References)
	}
}

func TestEarlyStopAndBroadQueryGuardrail(t *testing.T) {
	ctx := context.Background()
	store := newCountingStore()
	files := makeSyntheticCorpus(10, 20) // 200 files all matching "processStandardBatch" / "context.Context"

	manifest, _, err := BuildShardedIndex(ctx, store, "commit-common", files, BuildOptions{
		TargetShardBytes: 4 * 1024,
		MaxFilesPerShard: 10,
		StoreBlobs:       true,
	})
	if err != nil {
		t.Fatalf("BuildShardedIndex failed: %v", err)
	}

	reader := NewReader(store, ReaderOptions{ShardConcurrency: 2})

	// High-frequency query should early-stop at MaxResults=15.
	res, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
		Pattern:         "context.Context",
		MaxResults:      15,
		MaxBlobsFetched: 40,
	})
	if err != nil {
		t.Fatalf("high-frequency SearchCode failed: %v", err)
	}
	if len(res.Matches) != 15 || !res.Truncated || !res.Stats.EarlyStopped {
		t.Fatalf("expected early stop at 15 matches, got len=%d truncated=%v earlyStopped=%v",
			len(res.Matches), res.Truncated, res.Stats.EarlyStopped)
	}
	if res.Stats.BlobsFetched > 40 {
		t.Fatalf("expected blobsFetched <= 40, got %d", res.Stats.BlobsFetched)
	}

	// Broad <3-char query without path prefix must be rejected.
	_, err = reader.SearchCode(ctx, manifest, SearchCodeRequest{
		Pattern: "if",
	})
	if !errors.Is(err, ErrQueryTooBroad) {
		t.Fatalf("expected ErrQueryTooBroad for 2-char global query, got %v", err)
	}

	// Trigram-less regex without path prefix must be rejected.
	_, err = reader.SearchCode(ctx, manifest, SearchCodeRequest{
		Pattern: `a.*b`,
		Regex:   true,
	})
	if !errors.Is(err, ErrQueryTooBroad) {
		t.Fatalf("expected ErrQueryTooBroad for trigram-less global regex, got %v", err)
	}

	// Narrow prefix-scoped <3-char query is allowed when routed files <= maxBroadScanFiles.
	narrowRes, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
		Pattern:      "if",
		PathPrefixes: []string{"svc_00/pkg/file_000.go"},
	})
	if err != nil {
		t.Fatalf("narrow 2-char query failed: %v", err)
	}
	if len(narrowRes.Matches) == 0 {
		t.Fatalf("expected match for narrow 2-char query")
	}
}

func TestFilesystemObjectStoreRangeReadIntegration(t *testing.T) {
	ctx := context.Background()
	fsStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatalf("filesystem.New failed: %v", err)
	}
	files := makeSyntheticCorpus(4, 10)
	manifest, manifestID, err := BuildShardedIndex(ctx, fsStore, "fs-commit", files, BuildOptions{
		TargetShardBytes: 8 * 1024,
		MaxFilesPerShard: 10,
		StoreBlobs:       true,
	})
	if err != nil {
		t.Fatalf("BuildShardedIndex on filesystem failed: %v", err)
	}
	loaded, err := LoadManifest(ctx, fsStore, manifestID)
	if err != nil {
		t.Fatalf("LoadManifest on filesystem failed: %v", err)
	}
	if len(loaded.Shards) != len(manifest.Shards) {
		t.Fatalf("manifest shard count mismatch")
	}

	reader := NewReader(fsStore, ReaderOptions{})
	res, err := reader.SearchCode(ctx, loaded, SearchCodeRequest{
		Pattern: "unique_needle_token_99",
	})
	if err != nil {
		t.Fatalf("filesystem SearchCode failed: %v", err)
	}
	if len(res.Matches) != 1 || res.Matches[0].Path != "svc_03/pkg/file_007.go" {
		t.Fatalf("unexpected filesystem search matches: %+v", res.Matches)
	}
}
