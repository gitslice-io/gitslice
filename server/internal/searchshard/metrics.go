package searchshard

import "gitslice.io/gitslice/server/internal/metrics"

var (
	searchQueriesTotal = metrics.NewCounter(
		"gitslice_searchshard_queries_total",
		"Total stateless searchshard queries by operation and outcome.",
		"op",
		"outcome",
	)
	searchRangeReadsTotal = metrics.NewCounter(
		"gitslice_searchshard_range_reads_total",
		"Total ObjectStore byte-range reads issued by searchshard.",
		"op",
	)
	searchBytesReadTotal = metrics.NewCounter(
		"gitslice_searchshard_bytes_read_total",
		"Total bytes read from .gidx shard payloads via byte-range GETs.",
		"op",
	)
	searchTOCCacheTotal = metrics.NewCounter(
		"gitslice_searchshard_toc_cache_total",
		"Shard .toc LRU cache hits and misses.",
		"result",
	)
	searchDeltaFilesTotal = metrics.NewCounter(
		"gitslice_searchshard_delta_files_total",
		"Total commit-delta overlay files scanned during stateless queries.",
		"op",
	)
	searchIndexCommitsTotal = metrics.NewCounter(
		"gitslice_searchshard_index_commits_total",
		"Total commits indexed into searchshard manifests by build mode.",
		"mode",
	)
	searchShardsRebuiltTotal = metrics.NewCounter(
		"gitslice_searchshard_shards_rebuilt_total",
		"Total immutable search shards built or rebuilt during indexing/compaction.",
	)
	searchShardsReusedTotal = metrics.NewCounter(
		"gitslice_searchshard_shards_reused_total",
		"Total unchanged search shards reused verbatim across commits during incremental compaction.",
	)
)

func recordQueryMetrics(op, outcome string, stats QueryStats) {
	searchQueriesTotal.Inc(metrics.Labels{"op": op, "outcome": outcome})
	if stats.RangeReads > 0 {
		searchRangeReadsTotal.Add(float64(stats.RangeReads), metrics.Labels{"op": op})
	}
	if stats.BytesRead > 0 {
		searchBytesReadTotal.Add(float64(stats.BytesRead), metrics.Labels{"op": op})
	}
	if stats.TOCCacheHits > 0 {
		searchTOCCacheTotal.Add(float64(stats.TOCCacheHits), metrics.Labels{"result": "hit"})
	}
	if stats.TOCCacheMisses > 0 {
		searchTOCCacheTotal.Add(float64(stats.TOCCacheMisses), metrics.Labels{"result": "miss"})
	}
	if stats.DeltaFilesScanned > 0 {
		searchDeltaFilesTotal.Add(float64(stats.DeltaFilesScanned), metrics.Labels{"op": op})
	}
}

func recordIndexMetrics(mode string, rebuilt, reused int) {
	searchIndexCommitsTotal.Inc(metrics.Labels{"mode": mode})
	if rebuilt > 0 {
		searchShardsRebuiltTotal.Add(float64(rebuilt), nil)
	}
	if reused > 0 {
		searchShardsReusedTotal.Add(float64(reused), nil)
	}
}
