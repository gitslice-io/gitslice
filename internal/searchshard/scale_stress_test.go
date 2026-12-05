package searchshard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/objectstore/latency"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// TestLargeScale250Shards1GB builds a realistic ~1 GB, 250-shard monorepo
// derived from Gitslice's own real source files on a real filesystem
// ObjectStore, then measures build throughput, disk footprint, TOC RAM usage,
// cold/warm query latency (local disk + simulated 10 ms cloud RTT), slice
// prefix pruning, early-stop budgets, and incremental 1-file compaction.
//
// Run with:
//
//	GITSLICE_SEARCHSHARD_SCALE_TEST=1 go test -v -timeout 10m -run TestLargeScale250Shards1GB ./internal/searchshard
func TestLargeScale250Shards1GB(t *testing.T) {
	if os.Getenv("GITSLICE_SEARCHSHARD_SCALE_TEST") == "" {
		t.Skip("set GITSLICE_SEARCHSHARD_SCALE_TEST=1 to run the 1 GB / 250-shard scale stress test")
	}

	ctx := context.Background()
	baseFiles, baseBytes := loadRealRepoFiles(t)
	t.Logf("Loaded real seed repo: %d files, %.2f MiB", len(baseFiles), float64(baseBytes)/(1<<20))

	const numShards = 250
	// Target ~4 MiB per shard × 250 shards ≈ 1.0 GiB raw source (~60k–90k files).
	const targetBytesPerShard = 4 << 20

	tmpDir := t.TempDir()
	fsStore, err := filesystem.New(tmpDir)
	if err != nil {
		t.Fatalf("filesystem.New: %v", err)
	}

	// Select a slice of seed files summing to ~4 MiB per shard.
	var seedSlice []InputFile
	var seedSliceBytes int64
	for _, f := range baseFiles {
		seedSlice = append(seedSlice, f)
		seedSliceBytes += int64(len(f.Content))
		if seedSliceBytes >= targetBytesPerShard {
			break
		}
	}
	t.Logf("Per-shard seed slice: %d files, %.2f MiB -> projected %d shards = %d files, %.2f GiB",
		len(seedSlice), float64(seedSliceBytes)/(1<<20),
		numShards, len(seedSlice)*numShards, float64(seedSliceBytes*numShards)/(1<<30))

	// Pre-store shared seed blobs once so parallel shard builders only write
	// unique extra blobs and shard objects.
	for i := range seedSlice {
		if seedSlice[i].ContentHash == "" {
			sum := sha256.Sum256(seedSlice[i].Content)
			seedSlice[i].ContentHash = hex.EncodeToString(sum[:])
		}
		if err := fsStore.Put(ctx, objectstore.BlobKey(seedSlice[i].ContentHash), bytes.NewReader(seedSlice[i].Content)); err != nil {
			t.Fatalf("store seed blob: %v", err)
		}
	}

	buildStart := time.Now()
	shards := make([]ShardMeta, numShards)
	workCh := make(chan int, numShards)
	for sIdx := 0; sIdx < numShards; sIdx++ {
		workCh <- sIdx
	}
	close(workCh)

	workers := max(runtime.GOMAXPROCS(0), 1)
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		go func() {
			for sIdx := range workCh {
				prefix := fmt.Sprintf("monorepo/svc_%03d", sIdx)
				shardFiles := make([]InputFile, 0, len(seedSlice)+1)
				for _, sf := range seedSlice {
					shardFiles = append(shardFiles, InputFile{
						Path:        prefix + "/" + sf.Path,
						ContentHash: sf.ContentHash,
						Content:     sf.Content,
						Language:    sf.Language,
					})
				}

				// Add one unique file per shard (diversified identifier + planted rare needle in shard 137 and 211).
				var extra strings.Builder
				fmt.Fprintf(&extra, "package svc%03d\n\nimport \"context\"\n\n", sIdx)
				fmt.Fprintf(&extra, "func ExecuteService_%03d(ctx context.Context) error {\n", sIdx)
				if sIdx == 137 {
					fmt.Fprintf(&extra, "\treturn AcquireGlobalMonorepoLease(ctx, \"hyper_rare_100gb_needle_137\")\n")
				} else if sIdx == 211 {
					fmt.Fprintf(&extra, "\treturn AcquireGlobalMonorepoLease(ctx, \"secondary_monorepo_callsite\")\n")
				} else {
					fmt.Fprintf(&extra, "\treturn runStandardServiceLoop(ctx, %d)\n", sIdx)
				}
				fmt.Fprintf(&extra, "}\n")
				if sIdx == 137 {
					fmt.Fprintf(&extra, "\nfunc AcquireGlobalMonorepoLease(ctx context.Context, key string) error {\n\treturn nil\n}\n")
				}
				extraBytes := []byte(extra.String())
				extraSum := sha256.Sum256(extraBytes)
				extraHash := hex.EncodeToString(extraSum[:])
				if err := fsStore.Put(ctx, objectstore.BlobKey(extraHash), bytes.NewReader(extraBytes)); err != nil {
					errCh <- fmt.Errorf("store extra blob %d: %w", sIdx, err)
					return
				}
				shardFiles = append(shardFiles, InputFile{
					Path:        prefix + "/service_entry.go",
					ContentHash: extraHash,
					Content:     extraBytes,
					Language:    "go",
				})

				meta, err := BuildShard(ctx, fsStore, shardFiles, BuildOptions{
					FileBlockSize: 128,
				})
				if err != nil {
					errCh <- fmt.Errorf("BuildShard(%d): %w", sIdx, err)
					return
				}
				shards[sIdx] = meta
			}
			errCh <- nil
		}()
	}
	for w := 0; w < workers; w++ {
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	}
	buildDur := time.Since(buildStart)

	var totalRawBytes, totalGIDXBytes, totalTOCBytes int64
	totalFiles := 0
	for _, meta := range shards {
		totalRawBytes += meta.RawBytes
		totalGIDXBytes += meta.DataBytes
		totalTOCBytes += meta.TOCBytes
		totalFiles += meta.DocCount
	}

	manifest := &Manifest{
		FormatVersion: FormatVersion,
		CommitHash:    "scale-test-commit-1gb",
		CreatedAt:     time.Now().UTC(),
		TotalFiles:    totalFiles,
		TotalRawBytes: totalRawBytes,
		Shards:        shards,
	}

	var msAfterBuild runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&msAfterBuild)

	t.Logf("=== BUILD RESULTS (250 SHARDS) ===")
	t.Logf("Total source:   %d files, %.2f MiB (%.2f GiB)", totalFiles, float64(totalRawBytes)/(1<<20), float64(totalRawBytes)/(1<<30))
	t.Logf("Build time:     %v (%.2f MB/s)", buildDur.Round(time.Millisecond), float64(totalRawBytes)/(1<<20)/buildDur.Seconds())
	t.Logf("Total .gidx:    %.2f MiB (%.1f%% of raw)", float64(totalGIDXBytes)/(1<<20), 100*float64(totalGIDXBytes)/float64(totalRawBytes))
	t.Logf("Total .toc:     %.2f MiB (avg %.1f KB/shard)", float64(totalTOCBytes)/(1<<20), float64(totalTOCBytes)/float64(numShards)/1024)
	t.Logf("Total index:    %.2f MiB (ratio %.3fx)", float64(totalGIDXBytes+totalTOCBytes)/(1<<20), float64(totalGIDXBytes+totalTOCBytes)/float64(totalRawBytes))
	t.Logf("Heap after GC:  %.2f MiB", float64(msAfterBuild.HeapAlloc)/(1<<20))

	// Measure TOC LRU memory footprint when ALL 250 TOCs are loaded warm into a fresh Reader.
	runtime.GC()
	var msBeforeTOC runtime.MemStats
	runtime.ReadMemStats(&msBeforeTOC)

	reader := NewReader(fsStore, ReaderOptions{TOCCacheSize: 512, ShardConcurrency: 32, RangeConcurrency: 16})
	tocLoadStart := time.Now()
	for _, sh := range manifest.Shards {
		if _, err := reader.LoadTOC(ctx, sh.ShardID); err != nil {
			t.Fatalf("LoadTOC(%s): %v", sh.ShardID, err)
		}
	}
	tocLoadDur := time.Since(tocLoadStart)

	runtime.GC()
	var msAfterTOC runtime.MemStats
	runtime.ReadMemStats(&msAfterTOC)
	tocRAM := int64(msAfterTOC.HeapAlloc) - int64(msBeforeTOC.HeapAlloc)
	t.Logf("=== WARM 250-SHARD TOC CACHE ===")
	t.Logf("Loaded 250 TOCs from disk in %v; heap delta = %.2f MiB (total heap %.2f MiB)",
		tocLoadDur.Round(time.Millisecond), float64(tocRAM)/(1<<20), float64(msAfterTOC.HeapAlloc)/(1<<20))

	// --- LOCAL FILESYSTEM QUERIES (WARM TOC, 250 SHARDS) ---
	t.Logf("=== WARM QUERIES ON LOCAL FILESYSTEM (250 SHARDS / %.2f GiB) ===", float64(totalRawBytes)/(1<<30))

	runQuery := func(label string, fn func() (int, bool, QueryStats, error)) {
		t.Helper()
		start := time.Now()
		n, trunc, st, err := fn()
		dur := time.Since(start)
		if err != nil {
			t.Fatalf("%s failed: %v", label, err)
		}
		t.Logf("%-34s | %8v | hits=%-3d trunc=%-5v | routed=%3d/%3d tocMatch=%3d | rangeReads=%-4d rangeKB=%7.1f | blobs=%-3d delta=%d",
			label, dur.Round(100*time.Microsecond), n, trunc,
			st.ShardsRouted, st.ShardsTotal, st.ShardsMatchedTOC,
			st.RangeReads, float64(st.BytesRead)/1024, st.BlobsFetched, st.DeltaFilesScanned)
	}

	runQuery("RareLiteral (global 250sh)", func() (int, bool, QueryStats, error) {
		r, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{Pattern: "hyper_rare_100gb_needle_137", CaseSensitive: true, MaxResults: 50})
		if err != nil {
			return 0, false, QueryStats{}, err
		}
		if len(r.Matches) != 1 || !strings.Contains(r.Matches[0].Path, "svc_137/service_entry.go") {
			t.Fatalf("unexpected RareLiteral matches: %+v", r.Matches)
		}
		return len(r.Matches), r.Truncated, r.Stats, nil
	})

	runQuery("Regex (global 250sh)", func() (int, bool, QueryStats, error) {
		r, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{Pattern: `AcquireGlobalMonorepo\w+`, Regex: true, MaxResults: 50})
		if err != nil {
			return 0, false, QueryStats{}, err
		}
		if len(r.Matches) != 3 {
			t.Fatalf("expected 3 regex matches, got %+v", r.Matches)
		}
		return len(r.Matches), r.Truncated, r.Stats, nil
	})

	runQuery("CommonEarlyStop (context.Context)", func() (int, bool, QueryStats, error) {
		r, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{Pattern: "context.Context", CaseSensitive: true, MaxResults: 50})
		if err != nil {
			return 0, false, QueryStats{}, err
		}
		if len(r.Matches) != 50 || !r.Truncated {
			t.Fatalf("expected 50 truncated matches, got %d trunc=%v", len(r.Matches), r.Truncated)
		}
		return len(r.Matches), r.Truncated, r.Stats, nil
	})

	runQuery("SliceScoped (10% = 25 shards)", func() (int, bool, QueryStats, error) {
		prefixes := make([]string, 0, 25)
		for i := 125; i < 150; i++ {
			prefixes = append(prefixes, fmt.Sprintf("monorepo/svc_%03d/", i))
		}
		r, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{Pattern: "AcquireGlobalMonorepoLease", PathPrefixes: prefixes, MaxResults: 50})
		if err != nil {
			return 0, false, QueryStats{}, err
		}
		if len(r.Matches) != 2 {
			t.Fatalf("expected 2 slice-scoped matches, got %+v", r.Matches)
		}
		return len(r.Matches), r.Truncated, r.Stats, nil
	})

	runQuery("FindSymbolsExact (global 250sh)", func() (int, bool, QueryStats, error) {
		r, err := reader.FindSymbols(ctx, manifest, FindSymbolsRequest{Name: "AcquireGlobalMonorepoLease", Kind: "function", MaxResults: 50})
		if err != nil {
			return 0, false, QueryStats{}, err
		}
		if len(r.Symbols) != 1 {
			t.Fatalf("expected 1 symbol match, got %+v", r.Symbols)
		}
		return len(r.Symbols), r.Truncated, r.Stats, nil
	})

	runQuery("FindReferencesRare (global 250sh)", func() (int, bool, QueryStats, error) {
		r, err := reader.FindReferences(ctx, manifest, FindReferencesRequest{Symbol: "AcquireGlobalMonorepoLease", MaxResults: 50})
		if err != nil {
			return 0, false, QueryStats{}, err
		}
		if len(r.References) != 3 {
			t.Fatalf("expected 3 references, got %+v", r.References)
		}
		return len(r.References), r.Truncated, r.Stats, nil
	})

	// --- SIMULATED 10 ms CLOUD OBJECTSTORE RTT (250 SHARDS) ---
	t.Logf("=== SIMULATED 10ms CLOUD OBJECTSTORE RTT (250 SHARDS / %.2f GiB) ===", float64(totalRawBytes)/(1<<30))
	latStore := latency.New(fsStore, 10*time.Millisecond)
	latWarmReader := NewReader(latStore, ReaderOptions{TOCCacheSize: 512, ShardConcurrency: 64, RangeConcurrency: 32})
	// Warm TOC cache on the latency reader (simulating a warm stateless replica).
	for _, sh := range manifest.Shards {
		if _, err := latWarmReader.LoadTOC(ctx, sh.ShardID); err != nil {
			t.Fatalf("warm lat LoadTOC: %v", err)
		}
	}

	runQuery("10msRTT RareLiteral (warm TOC)", func() (int, bool, QueryStats, error) {
		r, err := latWarmReader.SearchCode(ctx, manifest, SearchCodeRequest{Pattern: "hyper_rare_100gb_needle_137", CaseSensitive: true, MaxResults: 50})
		if err != nil {
			return 0, false, QueryStats{}, err
		}
		return len(r.Matches), r.Truncated, r.Stats, nil
	})

	runQuery("10msRTT FindSymbols (warm TOC)", func() (int, bool, QueryStats, error) {
		r, err := latWarmReader.FindSymbols(ctx, manifest, FindSymbolsRequest{Name: "AcquireGlobalMonorepoLease", Kind: "function", MaxResults: 50})
		if err != nil {
			return 0, false, QueryStats{}, err
		}
		return len(r.Symbols), r.Truncated, r.Stats, nil
	})

	runQuery("10msRTT FindReferences (warm TOC)", func() (int, bool, QueryStats, error) {
		r, err := latWarmReader.FindReferences(ctx, manifest, FindReferencesRequest{Symbol: "AcquireGlobalMonorepoLease", MaxResults: 50})
		if err != nil {
			return 0, false, QueryStats{}, err
		}
		return len(r.References), r.Truncated, r.Stats, nil
	})

	runQuery("10msRTT RareLiteral (COLD TOC!)", func() (int, bool, QueryStats, error) {
		coldReader := NewReader(latStore, ReaderOptions{TOCCacheSize: 512, ShardConcurrency: 64, RangeConcurrency: 32})
		r, err := coldReader.SearchCode(ctx, manifest, SearchCodeRequest{Pattern: "hyper_rare_100gb_needle_137", CaseSensitive: true, MaxResults: 50})
		if err != nil {
			return 0, false, QueryStats{}, err
		}
		return len(r.Matches), r.Truncated, r.Stats, nil
	})

	runQuery("10msRTT CommonEarlyStop (warm)", func() (int, bool, QueryStats, error) {
		r, err := latWarmReader.SearchCode(ctx, manifest, SearchCodeRequest{Pattern: "context.Context", CaseSensitive: true, MaxResults: 50})
		if err != nil {
			return 0, false, QueryStats{}, err
		}
		return len(r.Matches), r.Truncated, r.Stats, nil
	})

	// --- INCREMENTAL 1-FILE COMPACTION ON 250 SHARDS ---
	t.Logf("=== INCREMENTAL COMPACTION TEST (1 FILE EDIT ACROSS 250 SHARDS) ===")
	trees := treestore.New(fsStore)
	repo := newTestCommitRepo()
	// Build a minimal 2-commit tree containing the modified file to test Service.compactIncremental on the 250-shard manifest.
	origEntry := []byte("package svc137\n\nfunc BeforeEdit() {}\n")
	origHash := objectid.RawContentHash(origEntry)
	_ = fsStore.Put(ctx, objectstore.BlobKey(origHash), bytes.NewReader(origEntry))
	root1, err := trees.ApplyEdits(ctx, treestore.EmptyRootID(), []treestore.FileEdit{{
		Op:   "upsert",
		Path: "/monorepo/svc_137/service_entry.go",
		File: &treestore.FileEntry{
			Path:        "/monorepo/svc_137/service_entry.go",
			BlobID:      objectid.BlobID(origEntry),
			ContentHash: origHash,
			Mode:        0o100644,
			Size:        int64(len(origEntry)),
		},
	}})
	if err != nil {
		t.Fatalf("ApplyEdits root1: %v", err)
	}
	editedEntry := []byte("package svc137\n\nfunc AcquireGlobalMonorepoLease(ctx context.Context, key string) error { return nil }\nfunc BrandNewIncrementalCommitHook() string { return \"post_compact_needle_250\" }\n")
	editedHash := objectid.RawContentHash(editedEntry)
	_ = fsStore.Put(ctx, objectstore.BlobKey(editedHash), bytes.NewReader(editedEntry))
	root2, err := trees.ApplyEdits(ctx, root1, []treestore.FileEdit{{
		Op:   "upsert",
		Path: "/monorepo/svc_137/service_entry.go",
		File: &treestore.FileEntry{
			Path:        "/monorepo/svc_137/service_entry.go",
			BlobID:      objectid.BlobID(editedEntry),
			ContentHash: editedHash,
			Mode:        0o100644,
			Size:        int64(len(editedEntry)),
		},
	}})
	if err != nil {
		t.Fatalf("ApplyEdits root2: %v", err)
	}

	c1ID := "sha256:" + strings.Repeat("1", 64)
	c2ID := "sha256:" + strings.Repeat("2", 64)
	repo.commits[c1ID] = &corev1.Commit{Id: c1ID, RootTreeId: root1}
	repo.commits[c2ID] = &corev1.Commit{Id: c2ID, ParentIds: []string{c1ID}, RootTreeId: root2}

	svc, err := NewService(ServiceConfig{Objects: fsStore, Commits: repo, Trees: trees})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	// Publish the 250-shard manifest at c1.
	m1Raw, _ := os.CreateTemp(t.TempDir(), "m1")
	_ = m1Raw.Close()
	compStart := time.Now()
	m2, _, rebuilt, reused, ok, err := svc.compactIncremental(ctx, "", c2ID, root1, root2, manifest)
	compDur := time.Since(compStart)
	if err != nil || !ok {
		t.Fatalf("compactIncremental: ok=%v err=%v", ok, err)
	}
	if rebuilt != 1 || reused != numShards-1 {
		t.Fatalf("expected rebuilt=1 reused=%d, got rebuilt=%d reused=%d", numShards-1, rebuilt, reused)
	}
	t.Logf("Incremental 1-file compaction across 250 shards: %v (rebuilt=%d, reused=%d/250 verbatim)",
		compDur.Round(time.Millisecond), rebuilt, reused)

	// Verify the newly compacted 250-shard manifest finds the edited needle immediately.
	postRes, err := reader.SearchCode(ctx, m2, SearchCodeRequest{Pattern: "post_compact_needle_250", CaseSensitive: true})
	if err != nil || len(postRes.Matches) != 1 {
		t.Fatalf("post-compaction search failed: err=%v matches=%+v", err, postRes)
	}
}
