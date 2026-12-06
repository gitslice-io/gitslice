package searchshard

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectstore/latency"
)

func loadRealRepoFiles(tb testing.TB) ([]InputFile, int64) {
	tb.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		tb.Fatalf("resolve repo root: %v", err)
	}
	var files []InputFile
	var totalBytes int64
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			switch name {
			case ".git", ".gs", "node_modules", "dist", "build", "vendor", ".next", "target":
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		switch ext {
		case ".go", ".ts", ".tsx", ".js", ".jsx", ".proto", ".sql", ".md", ".yaml", ".yml", ".json", ".sh":
		default:
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() == 0 || info.Size() > DefaultMaxIndexableFileBytes {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil || IsLikelyBinary(raw) {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		files = append(files, InputFile{
			Path:    filepath.ToSlash(rel),
			Content: raw,
		})
		totalBytes += int64(len(raw))
		return nil
	})
	if err != nil {
		tb.Fatalf("walk repo: %v", err)
	}
	if len(files) == 0 {
		tb.Fatalf("no source files loaded from %s", root)
	}
	return files, totalBytes
}

func BenchmarkBuildShardedIndexRealRepo(b *testing.B) {
	files, totalBytes := loadRealRepoFiles(b)
	ctx := context.Background()

	b.Run("TrigramsAndSymbols", func(b *testing.B) {
		b.SetBytes(totalBytes)
		b.ReportAllocs()
		var lastManifest *Manifest
		for i := 0; i < b.N; i++ {
			store := newCountingStore()
			m, _, err := BuildShardedIndex(ctx, store, "bench-commit", files, BuildOptions{
				TargetShardBytes: 1 << 20, // ~1 MiB raw source per shard (~15-20 shards)
				MaxFilesPerShard: 256,
				FileBlockSize:    64,
			})
			if err != nil {
				b.Fatalf("BuildShardedIndex failed: %v", err)
			}
			lastManifest = m
		}
		if lastManifest != nil {
			var gidxBytes, tocBytes int64
			for _, sh := range lastManifest.Shards {
				gidxBytes += sh.DataBytes
				tocBytes += sh.TOCBytes
			}
			ratio := float64(gidxBytes+tocBytes) / float64(totalBytes)
			b.ReportMetric(ratio, "index_ratio")
			b.ReportMetric(float64(tocBytes)/float64(len(lastManifest.Shards))/1024.0, "toc_KB/shard")
			b.ReportMetric(float64(len(lastManifest.Shards)), "shards")
		}
	})

	b.Run("TrigramsOnly", func(b *testing.B) {
		b.SetBytes(totalBytes)
		b.ReportAllocs()
		var lastManifest *Manifest
		for i := 0; i < b.N; i++ {
			store := newCountingStore()
			m, _, err := BuildShardedIndex(ctx, store, "bench-commit", files, BuildOptions{
				TargetShardBytes: 1 << 20,
				MaxFilesPerShard: 256,
				FileBlockSize:    64,
				SkipSymbols:      true,
			})
			if err != nil {
				b.Fatalf("BuildShardedIndex failed: %v", err)
			}
			lastManifest = m
		}
		if lastManifest != nil {
			var gidxBytes, tocBytes int64
			for _, sh := range lastManifest.Shards {
				gidxBytes += sh.DataBytes
				tocBytes += sh.TOCBytes
			}
			ratio := float64(gidxBytes+tocBytes) / float64(totalBytes)
			b.ReportMetric(ratio, "index_ratio")
			b.ReportMetric(float64(tocBytes)/float64(len(lastManifest.Shards))/1024.0, "toc_KB/shard")
			b.ReportMetric(float64(len(lastManifest.Shards)), "shards")
		}
	})
}

func BenchmarkQueryRealRepoWarmTOC(b *testing.B) {
	files, _ := loadRealRepoFiles(b)
	ctx := context.Background()
	store := newCountingStore()
	manifest, _, err := BuildShardedIndex(ctx, store, "bench-commit", files, BuildOptions{
		TargetShardBytes: 1 << 20,
		MaxFilesPerShard: 256,
		FileBlockSize:    64,
		StoreBlobs:       true,
	})
	if err != nil {
		b.Fatalf("BuildShardedIndex failed: %v", err)
	}

	reader := NewReader(store, ReaderOptions{TOCCacheSize: 512})
	// Warm TOC cache across all shards.
	for _, sh := range manifest.Shards {
		if _, err := reader.LoadTOC(ctx, sh.ShardID); err != nil {
			b.Fatalf("warm LoadTOC failed: %v", err)
		}
	}

	b.Run("SearchCodeRareLiteral", func(b *testing.B) {
		b.ReportAllocs()
		var lastStats QueryStats
		for i := 0; i < b.N; i++ {
			res, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
				Pattern:       "BuildShardedIndex",
				CaseSensitive: true,
				MaxResults:    50,
			})
			if err != nil {
				b.Fatalf("SearchCode failed: %v", err)
			}
			lastStats = res.Stats
		}
		b.ReportMetric(float64(lastStats.RangeReads), "range_reads/op")
		b.ReportMetric(float64(lastStats.BytesRead), "range_B/op")
		b.ReportMetric(float64(lastStats.BlobsFetched), "blobs/op")
	})

	b.Run("SearchCodeCommonEarlyStop", func(b *testing.B) {
		b.ReportAllocs()
		var lastStats QueryStats
		for i := 0; i < b.N; i++ {
			res, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
				Pattern:       "context.Context",
				CaseSensitive: true,
				MaxResults:    50,
			})
			if err != nil {
				b.Fatalf("SearchCode failed: %v", err)
			}
			lastStats = res.Stats
		}
		b.ReportMetric(float64(lastStats.RangeReads), "range_reads/op")
		b.ReportMetric(float64(lastStats.BytesRead), "range_B/op")
		b.ReportMetric(float64(lastStats.BlobsFetched), "blobs/op")
	})

	b.Run("SearchCodeRegex", func(b *testing.B) {
		b.ReportAllocs()
		var lastStats QueryStats
		for i := 0; i < b.N; i++ {
			res, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
				Pattern:    `func\s+BuildSharded\w+`,
				Regex:      true,
				MaxResults: 50,
			})
			if err != nil {
				b.Fatalf("SearchCode regex failed: %v", err)
			}
			lastStats = res.Stats
		}
		b.ReportMetric(float64(lastStats.RangeReads), "range_reads/op")
		b.ReportMetric(float64(lastStats.BytesRead), "range_B/op")
		b.ReportMetric(float64(lastStats.BlobsFetched), "blobs/op")
	})

	b.Run("SearchCodeSliceScoped", func(b *testing.B) {
		b.ReportAllocs()
		var lastStats QueryStats
		for i := 0; i < b.N; i++ {
			res, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
				Pattern:      "EncodeTOC",
				PathPrefixes: []string{"internal/searchshard/"},
				MaxResults:   50,
			})
			if err != nil {
				b.Fatalf("SearchCode slice-scoped failed: %v", err)
			}
			lastStats = res.Stats
		}
		b.ReportMetric(float64(lastStats.ShardsRouted), "shards_routed")
		b.ReportMetric(float64(lastStats.RangeReads), "range_reads/op")
		b.ReportMetric(float64(lastStats.BytesRead), "range_B/op")
	})

	b.Run("FindSymbolsExact", func(b *testing.B) {
		b.ReportAllocs()
		var lastStats QueryStats
		for i := 0; i < b.N; i++ {
			res, err := reader.FindSymbols(ctx, manifest, FindSymbolsRequest{
				Name:       "BuildShardedIndex",
				Kind:       "function",
				MaxResults: 50,
			})
			if err != nil {
				b.Fatalf("FindSymbols failed: %v", err)
			}
			lastStats = res.Stats
		}
		b.ReportMetric(float64(lastStats.RangeReads), "range_reads/op")
		b.ReportMetric(float64(lastStats.BytesRead), "range_B/op")
		b.ReportMetric(float64(lastStats.BlobsFetched), "blobs/op")
	})

	b.Run("FindReferencesRare", func(b *testing.B) {
		b.ReportAllocs()
		var lastStats QueryStats
		for i := 0; i < b.N; i++ {
			res, err := reader.FindReferences(ctx, manifest, FindReferencesRequest{
				Symbol:     "BuildShardedIndex",
				MaxResults: 50,
			})
			if err != nil {
				b.Fatalf("FindReferences failed: %v", err)
			}
			lastStats = res.Stats
		}
		b.ReportMetric(float64(lastStats.RangeReads), "range_reads/op")
		b.ReportMetric(float64(lastStats.BytesRead), "range_B/op")
		b.ReportMetric(float64(lastStats.BlobsFetched), "blobs/op")
	})
}

func BenchmarkQuerySimulated10msRTT(b *testing.B) {
	files, _ := loadRealRepoFiles(b)
	ctx := context.Background()
	baseStore := newCountingStore()
	manifest, _, err := BuildShardedIndex(ctx, baseStore, "bench-rtt", files, BuildOptions{
		TargetShardBytes: 1 << 20,
		MaxFilesPerShard: 256,
		FileBlockSize:    64,
		StoreBlobs:       true,
	})
	if err != nil {
		b.Fatalf("BuildShardedIndex failed: %v", err)
	}

	latStore := latency.New(baseStore, 10*time.Millisecond)

	b.Run("RareLiteralWarmTOC", func(b *testing.B) {
		reader := NewReader(latStore, ReaderOptions{TOCCacheSize: 512, ShardConcurrency: 32, RangeConcurrency: 16})
		for _, sh := range manifest.Shards {
			if _, err := reader.LoadTOC(ctx, sh.ShardID); err != nil {
				b.Fatalf("warm LoadTOC failed: %v", err)
			}
		}
		b.ResetTimer()
		var lastStats QueryStats
		for i := 0; i < b.N; i++ {
			res, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
				Pattern:       "EncodeTOC",
				CaseSensitive: true,
				MaxResults:    20,
			})
			if err != nil {
				b.Fatalf("SearchCode failed: %v", err)
			}
			lastStats = res.Stats
		}
		b.ReportMetric(float64(lastStats.RangeReads), "range_reads/op")
		b.ReportMetric(float64(lastStats.BytesRead), "range_B/op")
	})

	b.Run("RareLiteralColdTOC", func(b *testing.B) {
		var lastStats QueryStats
		for i := 0; i < b.N; i++ {
			reader := NewReader(latStore, ReaderOptions{TOCCacheSize: 512, ShardConcurrency: 32, RangeConcurrency: 16})
			res, err := reader.SearchCode(ctx, manifest, SearchCodeRequest{
				Pattern:       "EncodeTOC",
				CaseSensitive: true,
				MaxResults:    20,
			})
			if err != nil {
				b.Fatalf("cold SearchCode failed: %v", err)
			}
			lastStats = res.Stats
		}
		b.ReportMetric(float64(lastStats.TOCCacheMisses), "toc_misses/op")
		b.ReportMetric(float64(lastStats.RangeReads), "range_reads/op")
	})

	b.Run("FindSymbolsWarmTOC", func(b *testing.B) {
		reader := NewReader(latStore, ReaderOptions{TOCCacheSize: 512, ShardConcurrency: 32, RangeConcurrency: 16})
		for _, sh := range manifest.Shards {
			if _, err := reader.LoadTOC(ctx, sh.ShardID); err != nil {
				b.Fatalf("warm LoadTOC failed: %v", err)
			}
		}
		b.ResetTimer()
		var lastStats QueryStats
		for i := 0; i < b.N; i++ {
			res, err := reader.FindSymbols(ctx, manifest, FindSymbolsRequest{
				Name:       "EncodeTOC",
				Kind:       "function",
				MaxResults: 20,
			})
			if err != nil {
				b.Fatalf("FindSymbols failed: %v", err)
			}
			lastStats = res.Stats
		}
		b.ReportMetric(float64(lastStats.RangeReads), "range_reads/op")
		b.ReportMetric(float64(lastStats.BytesRead), "range_B/op")
	})

	b.Run("FindReferencesWarmTOC", func(b *testing.B) {
		reader := NewReader(latStore, ReaderOptions{TOCCacheSize: 512, ShardConcurrency: 32, RangeConcurrency: 16})
		for _, sh := range manifest.Shards {
			if _, err := reader.LoadTOC(ctx, sh.ShardID); err != nil {
				b.Fatalf("warm LoadTOC failed: %v", err)
			}
		}
		b.ResetTimer()
		var lastStats QueryStats
		for i := 0; i < b.N; i++ {
			res, err := reader.FindReferences(ctx, manifest, FindReferencesRequest{
				Symbol:     "EncodeTOC",
				MaxResults: 20,
			})
			if err != nil {
				b.Fatalf("FindReferences failed: %v", err)
			}
			lastStats = res.Stats
		}
		b.ReportMetric(float64(lastStats.RangeReads), "range_reads/op")
		b.ReportMetric(float64(lastStats.BytesRead), "range_B/op")
	})
}
