package searchshard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"gitslice.io/gitslice/contracts/codesearch"
)

const (
	defaultMaxResults        = 100
	hardMaxResults           = 1000
	defaultMaxMatchesPerFile = 10
	maxSnippetBytes          = 180
)

// DeltaOverlay supplies commit-exact modifications on top of an older immutable
// Manifest so queries at HEAD never observe stale or missing files.
type DeltaOverlay struct {
	// Deleted lists repository-relative file paths removed since the base manifest commit.
	Deleted []string
	// DeletedPrefixes lists removed directory prefixes (e.g. from treestore.DiffTree)
	// suppressing every descendant file under those prefixes in base shards.
	DeletedPrefixes []string
	// Upserted lists files added or modified since the base manifest commit.
	// Their paths are automatically suppressed from base shard hits.
	Upserted []InputFile
}

// QueryStats reports execution and I/O telemetry for a stateless shard query.
type QueryStats struct {
	ShardsTotal       int   `json:"shards_total"`
	ShardsRouted      int   `json:"shards_routed"`
	ShardsMatchedTOC  int   `json:"shards_matched_toc"`
	TOCCacheHits      int64 `json:"toc_cache_hits"`
	TOCCacheMisses    int64 `json:"toc_cache_misses"`
	TOCBytesRead      int64 `json:"toc_bytes_read"`
	RangeReads        int64 `json:"range_reads"`
	BytesRead         int64 `json:"bytes_read"`
	FileBlocksRead    int64 `json:"file_blocks_read"`
	CandidatesChecked int64 `json:"candidates_checked"`
	BlobsFetched      int64 `json:"blobs_fetched"`
	DeltaFilesScanned int64 `json:"delta_files_scanned"`
	EarlyStopped      bool  `json:"early_stopped"`
}

// SearchCodeRequest configures a literal or RE2 regex code search.
type SearchCodeRequest struct {
	Pattern       string
	Regex         bool
	CaseSensitive bool
	PathPrefixes  []string
	// PathFilter optionally rejects normalized paths (e.g. glob or default-ignored
	// directories) before any candidate blob is fetched.
	PathFilter        func(path string) bool
	MaxResults        int
	MaxMatchesPerFile int
	MaxBlobsFetched   int
	Delta             *DeltaOverlay
}

// SearchCodeMatch is a verified line-level match returned by SearchCode.
type SearchCodeMatch struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Column  int    `json:"column"`
	Snippet string `json:"snippet"`
}

// SearchCodeResult holds verified matches and I/O telemetry for SearchCode.
type SearchCodeResult struct {
	Matches   []SearchCodeMatch `json:"matches"`
	Truncated bool              `json:"truncated"`
	Stats     QueryStats        `json:"stats"`
}

// FindSymbolsRequest configures an exact (case-insensitive) symbol lookup.
type FindSymbolsRequest struct {
	Name         string
	Kind         string
	PathPrefixes []string
	PathFilter   func(path string) bool
	MaxResults   int
	Delta        *DeltaOverlay
}

// SymbolMatch is a verified declaration returned by FindSymbols.
type SymbolMatch struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Signature string `json:"signature,omitempty"`
}

// FindSymbolsResult holds symbol declarations and I/O telemetry.
type FindSymbolsResult struct {
	Symbols   []SymbolMatch `json:"symbols"`
	Truncated bool          `json:"truncated"`
	Stats     QueryStats    `json:"stats"`
}

// FindReferencesRequest configures an exact identifier reference lookup across
// declarations, references, and imports.
type FindReferencesRequest struct {
	Symbol        string
	Kind          string
	CaseSensitive bool
	PathPrefixes  []string
	PathFilter    func(path string) bool
	MaxResults    int
	Delta         *DeltaOverlay
}

// ReferenceMatch is a verified reference occurrence returned by FindReferences.
type ReferenceMatch struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Column int    `json:"column,omitempty"`
	Target string `json:"target,omitempty"`
}

// FindReferencesResult holds references and I/O telemetry.
type FindReferencesResult struct {
	References []ReferenceMatch `json:"references"`
	Truncated  bool             `json:"truncated"`
	Stats      QueryStats       `json:"stats"`
}

type lineMatcher struct {
	regex         *regexp.Regexp
	literal       []byte
	literalLower  []byte
	caseSensitive bool
}

func compileLineMatcher(pattern string, isRegex, caseSensitive bool) (*lineMatcher, *trigramQuery, error) {
	if pattern == "" {
		return nil, nil, errors.New("searchshard: empty search pattern")
	}
	if isRegex {
		expr := pattern
		if !caseSensitive {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, nil, fmt.Errorf("searchshard: invalid regex %q: %w", pattern, err)
		}
		tq, err := trigramQueryFromRegex(pattern)
		if err != nil {
			return nil, nil, fmt.Errorf("searchshard: parse regex trigrams: %w", err)
		}
		return &lineMatcher{regex: re, caseSensitive: caseSensitive}, tq, nil
	}
	tq := trigramQueryFromLiteral(pattern)
	lm := &lineMatcher{
		literal:       []byte(pattern),
		caseSensitive: caseSensitive,
	}
	if !caseSensitive {
		lm.literalLower = bytes.ToLower(lm.literal)
	}
	return lm, tq, nil
}

func (m *lineMatcher) matchLines(filePath string, content []byte, maxPerFile int) []SearchCodeMatch {
	if len(content) == 0 || IsLikelyBinary(content) {
		return nil
	}
	var out []SearchCodeMatch
	lineNum := 1
	start := 0
	for start < len(content) {
		nl := bytes.IndexByte(content[start:], '\n')
		var line []byte
		if nl < 0 {
			line = content[start:]
			start = len(content)
		} else {
			line = content[start : start+nl]
			start += nl + 1
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if col := m.matchLineColumn(line); col > 0 {
			out = append(out, SearchCodeMatch{
				Path:    filePath,
				Line:    lineNum,
				Column:  col,
				Snippet: trimSnippet(line),
			})
			if maxPerFile > 0 && len(out) >= maxPerFile {
				break
			}
		}
		lineNum++
	}
	return out
}

func (m *lineMatcher) matchLineColumn(line []byte) int {
	if m.regex != nil {
		loc := m.regex.FindIndex(line)
		if loc == nil {
			return 0
		}
		return utf8.RuneCount(line[:loc[0]]) + 1
	}
	if m.caseSensitive {
		idx := bytes.Index(line, m.literal)
		if idx < 0 {
			return 0
		}
		return utf8.RuneCount(line[:idx]) + 1
	}
	idx := indexFoldASCIIOrLower(line, m.literalLower)
	if idx < 0 {
		return 0
	}
	return utf8.RuneCount(line[:idx]) + 1
}

func indexFoldASCIIOrLower(line, lowerNeedle []byte) int {
	if len(lowerNeedle) == 0 {
		return 0
	}
	if len(line) < len(lowerNeedle) {
		return -1
	}
	// Fast ASCII-lower scan without allocating a full lowercased line copy.
	first := lowerNeedle[0]
	limit := len(line) - len(lowerNeedle)
	for i := 0; i <= limit; i++ {
		if asciiLower(line[i]) != first {
			continue
		}
		matched := true
		for j := 1; j < len(lowerNeedle); j++ {
			if asciiLower(line[i+j]) != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

func trimSnippet(line []byte) string {
	s := strings.TrimSpace(string(line))
	if len(s) > maxSnippetBytes {
		s = s[:maxSnippetBytes]
	}
	return s
}

// SearchCode executes a stateless literal or regex search across manifest using
// exact byte-range reads and optional commit delta overlay.
func (r *Reader) SearchCode(ctx context.Context, manifest *Manifest, req SearchCodeRequest) (*SearchCodeResult, error) {
	if manifest == nil {
		return nil, errors.New("searchshard: nil manifest")
	}
	matcher, tq, err := compileLineMatcher(req.Pattern, req.Regex, req.CaseSensitive)
	if err != nil {
		return nil, err
	}

	maxResults := normalizeMaxResults(req.MaxResults)
	maxPerFile := req.MaxMatchesPerFile
	if maxPerFile <= 0 {
		maxPerFile = defaultMaxMatchesPerFile
	}
	maxBlobs := req.MaxBlobsFetched
	if maxBlobs <= 0 {
		maxBlobs = max(maxResults*4, 200)
	}

	prefixes := NormalizePathPrefixes(req.PathPrefixes)
	routed := routeShards(manifest.Shards, prefixes)

	// Guardrail: reject broad trigram-less queries unless constrained to a small prefix scope.
	if tq.op == tqAll {
		routedDocs := 0
		for _, sh := range routed {
			routedDocs += sh.DocCount
		}
		if len(prefixes) == 0 || routedDocs > maxBroadScanFiles {
			return nil, ErrQueryTooBroad
		}
	}

	var stats atomicStats
	stats.shardsTotal.Store(int64(len(manifest.Shards)))
	stats.shardsRouted.Store(int64(len(routed)))

	suppressed, upserted := prepareDelta(req.Delta, prefixes, req.PathFilter)

	var matchesMu sync.Mutex
	var matches []SearchCodeMatch
	var truncated atomic.Bool

	// 1. Scan commit-exact delta upserted files first so fresh HEAD edits are always included.
	for _, f := range upserted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stats.deltaFilesScanned.Add(1)
		stats.candidatesChecked.Add(1)
		fileMatches := matcher.matchLines(f.Path, f.Content, maxPerFile)
		if len(fileMatches) > 0 {
			matches = append(matches, fileMatches...)
			if len(matches) >= maxResults {
				truncated.Store(true)
				stats.earlyStopped.Store(true)
				break
			}
		}
	}

	// 2. Stream routed immutable shards in bounded parallel waves with early stop.
	waveSize := r.shardConcurrency
	if waveSize < 1 {
		waveSize = 1
	}

	for waveStart := 0; waveStart < len(routed); waveStart += waveSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		matchesMu.Lock()
		reachedLimit := len(matches) >= maxResults
		matchesMu.Unlock()
		if reachedLimit || int(stats.blobsFetched.Load()) >= maxBlobs {
			truncated.Store(true)
			stats.earlyStopped.Store(true)
			break
		}

		waveEnd := min(waveStart+waveSize, len(routed))
		wave := routed[waveStart:waveEnd]

		waveCtx, cancelWave := context.WithCancel(ctx)
		var firstErr error
		var errOnce sync.Once
		var wg sync.WaitGroup

		for _, sh := range wave {
			wg.Add(1)
			go func(meta ShardMeta) {
				defer wg.Done()
				if waveCtx.Err() != nil {
					return
				}
				shardMatches, hitBudget, err := r.searchCodeShard(
					waveCtx, meta, tq, matcher, prefixes, req.PathFilter, suppressed,
					maxPerFile, maxResults, maxBlobs, &stats, &matchesMu, &matches,
				)
				if err != nil {
					if errors.Is(err, context.Canceled) && waveCtx.Err() != nil && ctx.Err() == nil {
						return
					}
					errOnce.Do(func() {
						firstErr = err
						cancelWave()
					})
					return
				}
				if hitBudget {
					truncated.Store(true)
					stats.earlyStopped.Store(true)
				}
				if len(shardMatches) > 0 {
					matchesMu.Lock()
					matches = append(matches, shardMatches...)
					if len(matches) >= maxResults {
						truncated.Store(true)
						stats.earlyStopped.Store(true)
						cancelWave()
					}
					matchesMu.Unlock()
				}
			}(sh)
		}
		wg.Wait()
		cancelWave()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Path != matches[j].Path {
			return matches[i].Path < matches[j].Path
		}
		if matches[i].Line != matches[j].Line {
			return matches[i].Line < matches[j].Line
		}
		return matches[i].Column < matches[j].Column
	})
	if len(matches) > maxResults {
		matches = matches[:maxResults]
		truncated.Store(true)
	}

	return &SearchCodeResult{
		Matches:   matches,
		Truncated: truncated.Load(),
		Stats:     stats.snapshot(),
	}, nil
}

func (r *Reader) searchCodeShard(
	ctx context.Context,
	meta ShardMeta,
	tq *trigramQuery,
	matcher *lineMatcher,
	prefixes []string,
	pathFilter func(string) bool,
	suppressed suppressedSet,
	maxPerFile int,
	maxResults int,
	maxBlobs int,
	stats *atomicStats,
	matchesMu *sync.Mutex,
	sharedMatches *[]SearchCodeMatch,
) ([]SearchCodeMatch, bool, error) {
	toc, err := r.loadTOC(ctx, meta.ShardID, stats)
	if err != nil {
		return nil, false, err
	}

	var candidateDocIDs []uint32
	if tq.op == tqAll {
		candidateDocIDs = make([]uint32, toc.DocCount)
		for i := uint32(0); i < toc.DocCount; i++ {
			candidateDocIDs[i] = i
		}
	} else {
		docs, matched, err := r.evalTrigramQuery(ctx, meta.ShardID, toc, tq, stats)
		if err != nil {
			return nil, false, err
		}
		if !matched || len(docs) == 0 {
			return nil, false, nil
		}
		candidateDocIDs = docs
	}
	stats.shardsMatchedTOC.Add(1)

	// Cap file-block resolution if a single shard has far more candidates than our remaining blob budget.
	remainingBlobs := maxBlobs - int(stats.blobsFetched.Load())
	if remainingBlobs <= 0 {
		return nil, true, nil
	}
	hitBudget := false
	// Allow a small prefix-filtering slack before clamping.
	docCap := remainingBlobs
	if len(prefixes) > 0 || pathFilter != nil {
		docCap = max(remainingBlobs*4, remainingBlobs+len(suppressed.exact))
	}
	if len(candidateDocIDs) > docCap {
		candidateDocIDs = candidateDocIDs[:docCap]
		hitBudget = true
	}

	fileMetas, err := r.resolveFiles(ctx, meta.ShardID, toc, candidateDocIDs, stats)
	if err != nil {
		return nil, false, err
	}

	// Collect eligible candidate FileMetas after suppression and prefix filtering.
	eligible := make([]FileMeta, 0, len(candidateDocIDs))
	for _, docID := range candidateDocIDs {
		fm, ok := fileMetas[docID]
		if !ok {
			continue
		}
		if suppressed.contains(fm.Path) {
			continue
		}
		if !PathMatchesPrefixes(fm.Path, prefixes) {
			continue
		}
		if pathFilter != nil && !pathFilter(fm.Path) {
			continue
		}
		eligible = append(eligible, fm)
	}
	if len(eligible) == 0 {
		return nil, hitBudget, nil
	}

	// Fetch and verify candidate blobs in bounded parallel batches so rare
	// queries finish in 1 RTT while high-frequency queries stop early without
	// pre-reserving the entire maxBlobs budget.
	var outMu sync.Mutex
	var out []SearchCodeMatch
	var firstErr error
	var errOnce sync.Once
	var hitLimit atomic.Bool
	if hitBudget {
		hitLimit.Store(true)
	}

	batchSize := max(r.rangeConcurrency, 1)
	for batchStart := 0; batchStart < len(eligible); batchStart += batchSize {
		if ctx.Err() != nil || hitLimit.Load() {
			break
		}
		matchesMu.Lock()
		curTotal := len(*sharedMatches) + len(out)
		matchesMu.Unlock()
		if curTotal >= maxResults {
			hitLimit.Store(true)
			break
		}

		batchEnd := min(batchStart+batchSize, len(eligible))
		remainingNeeded := maxResults - curTotal
		// Limit each batch so common queries don't over-fetch far past maxResults.
		if batchEnd-batchStart > remainingNeeded {
			batchEnd = batchStart + remainingNeeded
		}

		allowed := make([]FileMeta, 0, batchEnd-batchStart)
		for _, fm := range eligible[batchStart:batchEnd] {
			if int(stats.blobsFetched.Add(1)) > maxBlobs {
				stats.blobsFetched.Add(-1)
				hitLimit.Store(true)
				break
			}
			allowed = append(allowed, fm)
		}
		if len(allowed) == 0 {
			break
		}

		fetchCtx, cancelFetch := context.WithCancel(ctx)
		var wg sync.WaitGroup
		for _, fm := range allowed {
			wg.Add(1)
			go func(meta FileMeta) {
				defer wg.Done()
				if fetchCtx.Err() != nil {
					return
				}
				stats.candidatesChecked.Add(1)
				content, err := r.blobFetcher(fetchCtx, meta.ContentHash)
				if err != nil {
					if errors.Is(err, context.Canceled) && fetchCtx.Err() != nil && ctx.Err() == nil {
						return
					}
					errOnce.Do(func() {
						firstErr = fmt.Errorf("searchshard: fetch blob %s (%s): %w", meta.Path, meta.ContentHash, err)
						cancelFetch()
					})
					return
				}
				fileMatches := matcher.matchLines(meta.Path, content, maxPerFile)
				if len(fileMatches) == 0 {
					return
				}
				outMu.Lock()
				out = append(out, fileMatches...)
				localLen := len(out)
				outMu.Unlock()

				matchesMu.Lock()
				total := len(*sharedMatches) + localLen
				matchesMu.Unlock()
				if total >= maxResults {
					hitLimit.Store(true)
					cancelFetch()
				}
			}(fm)
		}
		wg.Wait()
		cancelFetch()
		if firstErr != nil {
			return nil, false, firstErr
		}
	}
	return out, hitLimit.Load(), nil
}

func (r *Reader) evalTrigramQuery(
	ctx context.Context,
	shardID string,
	toc *ShardTOC,
	q *trigramQuery,
	stats *atomicStats,
) ([]uint32, bool, error) {
	switch q.op {
	case tqAll:
		return nil, true, nil
	case tqAnd:
		var entries []TrigramEntry
		if len(q.trigrams) > 0 {
			entries = make([]TrigramEntry, 0, len(q.trigrams))
			for _, tri := range q.trigrams {
				e, ok := toc.LookupTrigram(tri)
				if !ok || e.DF == 0 {
					// Required trigram missing -> shard cannot match (0 .gidx reads!).
					return nil, false, nil
				}
				entries = append(entries, e)
			}
			// Pick up to maxSelectiveTriList rarest trigrams by DF.
			sort.Slice(entries, func(i, j int) bool {
				if entries[i].DF != entries[j].DF {
					return entries[i].DF < entries[j].DF
				}
				return entries[i].Length < entries[j].Length
			})
			if len(entries) > maxSelectiveTriList {
				entries = entries[:maxSelectiveTriList]
			}
		}

		var acc []uint32
		hasAcc := false
		if len(entries) > 0 {
			lists, err := r.readDocPostingsParallel(ctx, shardID, entries, stats)
			if err != nil {
				return nil, false, err
			}
			acc = lists[0]
			hasAcc = true
			for _, next := range lists[1:] {
				acc = intersectSortedUint32(acc, next)
				if len(acc) == 0 {
					return nil, false, nil
				}
			}
		}

		for _, sub := range q.sub {
			subDocs, ok, err := r.evalTrigramQuery(ctx, shardID, toc, sub, stats)
			if err != nil {
				return nil, false, err
			}
			if !ok {
				return nil, false, nil
			}
			if sub.op == tqAll {
				continue
			}
			if !hasAcc {
				acc = subDocs
				hasAcc = true
			} else {
				acc = intersectSortedUint32(acc, subDocs)
			}
			if len(acc) == 0 {
				return nil, false, nil
			}
		}
		if !hasAcc {
			return nil, true, nil
		}
		return acc, len(acc) > 0, nil

	case tqOr:
		var acc []uint32
		for _, sub := range q.sub {
			subDocs, ok, err := r.evalTrigramQuery(ctx, shardID, toc, sub, stats)
			if err != nil {
				return nil, false, err
			}
			if !ok || len(subDocs) == 0 {
				continue
			}
			acc = unionSortedUint32(acc, subDocs)
		}
		return acc, len(acc) > 0, nil
	default:
		return nil, false, nil
	}
}

// FindSymbols executes a stateless exact (case-insensitive) symbol declaration
// lookup via TOC hash lookup + single byte-range read (zero raw blob reads).
func (r *Reader) FindSymbols(ctx context.Context, manifest *Manifest, req FindSymbolsRequest) (*FindSymbolsResult, error) {
	if manifest == nil {
		return nil, errors.New("searchshard: nil manifest")
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, errors.New("searchshard: empty symbol name")
	}
	kindFilter, ok := codesearch.NormalizeKind(req.Kind)
	if !ok {
		return nil, fmt.Errorf("searchshard: invalid symbol kind %q", req.Kind)
	}

	maxResults := normalizeMaxResults(req.MaxResults)
	prefixes := NormalizePathPrefixes(req.PathPrefixes)
	routed := routeShards(manifest.Shards, prefixes)
	targetHash := HashName(name)

	var stats atomicStats
	stats.shardsTotal.Store(int64(len(manifest.Shards)))
	stats.shardsRouted.Store(int64(len(routed)))

	suppressed, upserted := prepareDelta(req.Delta, prefixes, req.PathFilter)

	var resultsMu sync.Mutex
	var results []SymbolMatch
	var truncated atomic.Bool

	// 1. Scan delta upserted files (memoized by content hash + extension).
	for _, f := range upserted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stats.deltaFilesScanned.Add(1)
		analysis := r.analyzeDeltaFile(f)
		if analysis == nil {
			continue
		}
		for _, sym := range analysis.Symbols {
			if !strings.EqualFold(sym.Name, name) {
				continue
			}
			if kindFilter != "" && sym.Kind != kindFilter {
				continue
			}
			results = append(results, SymbolMatch{
				Name:      sym.Name,
				Kind:      sym.Kind,
				Path:      f.Path,
				Line:      sym.Line,
				Signature: sym.Signature,
			})
		}
	}

	// 2. Query routed shards in parallel waves.
	waveSize := max(r.shardConcurrency, 1)
	for waveStart := 0; waveStart < len(routed); waveStart += waveSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resultsMu.Lock()
		full := len(results) >= maxResults
		resultsMu.Unlock()
		if full {
			truncated.Store(true)
			stats.earlyStopped.Store(true)
			break
		}

		waveEnd := min(waveStart+waveSize, len(routed))
		wave := routed[waveStart:waveEnd]

		var firstErr error
		var errOnce sync.Once
		var wg sync.WaitGroup
		for _, sh := range wave {
			wg.Add(1)
			go func(meta ShardMeta) {
				defer wg.Done()
				toc, err := r.loadTOC(ctx, meta.ShardID, &stats)
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}
				entry, found := toc.LookupSymbol(targetHash)
				if !found || entry.Length == 0 {
					return
				}
				stats.shardsMatchedTOC.Add(1)

				raw, err := r.readRange(ctx, meta.ShardID, uint64(entry.Offset), entry.Length, &stats)
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}
				postings, err := decodeSymbolPostings(raw)
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}

				filtered := make([]SymbolPosting, 0, len(postings))
				docIDSet := make(map[uint32]struct{}, len(postings))
				for _, p := range postings {
					if !strings.EqualFold(p.Name, name) {
						continue
					}
					if kindFilter != "" && p.Kind != kindFilter {
						continue
					}
					filtered = append(filtered, p)
					docIDSet[p.DocID] = struct{}{}
				}
				if len(filtered) == 0 {
					return
				}

				docIDs := make([]uint32, 0, len(docIDSet))
				for id := range docIDSet {
					docIDs = append(docIDs, id)
				}
				fileMetas, err := r.resolveFiles(ctx, meta.ShardID, toc, docIDs, &stats)
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}

				var local []SymbolMatch
				for _, p := range filtered {
					fm, ok := fileMetas[p.DocID]
					if !ok {
						continue
					}
					if suppressed.contains(fm.Path) {
						continue
					}
					if !PathMatchesPrefixes(fm.Path, prefixes) {
						continue
					}
					if req.PathFilter != nil && !req.PathFilter(fm.Path) {
						continue
					}
					stats.candidatesChecked.Add(1)
					local = append(local, SymbolMatch{
						Name:      p.Name,
						Kind:      p.Kind,
						Path:      fm.Path,
						Line:      int(p.Line),
						Signature: p.Signature,
					})
				}
				if len(local) > 0 {
					resultsMu.Lock()
					results = append(results, local...)
					resultsMu.Unlock()
				}
			}(sh)
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].Path != results[j].Path {
			return results[i].Path < results[j].Path
		}
		if results[i].Line != results[j].Line {
			return results[i].Line < results[j].Line
		}
		return results[i].Name < results[j].Name
	})
	if len(results) > maxResults {
		results = results[:maxResults]
		truncated.Store(true)
	}

	return &FindSymbolsResult{
		Symbols:   results,
		Truncated: truncated.Load(),
		Stats:     stats.snapshot(),
	}, nil
}

// FindReferences executes a stateless exact identifier reference lookup via
// TOC hash lookup + byte-range reads (zero raw blob reads).
func (r *Reader) FindReferences(ctx context.Context, manifest *Manifest, req FindReferencesRequest) (*FindReferencesResult, error) {
	if manifest == nil {
		return nil, errors.New("searchshard: nil manifest")
	}
	symbol := strings.TrimSpace(req.Symbol)
	if symbol == "" {
		return nil, errors.New("searchshard: empty symbol")
	}
	kindFilter, ok := codesearch.NormalizeReferenceKind(req.Kind)
	if !ok {
		return nil, fmt.Errorf("searchshard: invalid reference kind %q", req.Kind)
	}

	nameMatches := func(candidate string) bool {
		if req.CaseSensitive {
			return candidate == symbol
		}
		return strings.EqualFold(candidate, symbol)
	}

	maxResults := normalizeMaxResults(req.MaxResults)
	prefixes := NormalizePathPrefixes(req.PathPrefixes)
	routed := routeShards(manifest.Shards, prefixes)
	targetHash := HashName(symbol)

	var stats atomicStats
	stats.shardsTotal.Store(int64(len(manifest.Shards)))
	stats.shardsRouted.Store(int64(len(routed)))

	suppressed, upserted := prepareDelta(req.Delta, prefixes, req.PathFilter)

	var resultsMu sync.Mutex
	var results []ReferenceMatch
	var truncated atomic.Bool

	// 1. Scan delta upserted files (memoized by content hash + extension).
	for _, f := range upserted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stats.deltaFilesScanned.Add(1)
		analysis := r.analyzeDeltaFile(f)
		if analysis == nil {
			continue
		}
		if kindFilter == "" || kindFilter == codesearch.RefKindDeclaration {
			for _, sym := range analysis.Symbols {
				if !nameMatches(sym.Name) {
					continue
				}
				results = append(results, ReferenceMatch{
					Name: sym.Name,
					Kind: codesearch.RefKindDeclaration,
					Path: f.Path,
					Line: sym.Line,
				})
			}
		}
		if kindFilter == "" || kindFilter == codesearch.RefKindImport {
			for _, imp := range analysis.Imports {
				if !nameMatches(imp.Name) {
					continue
				}
				results = append(results, ReferenceMatch{
					Name:   imp.Name,
					Kind:   codesearch.RefKindImport,
					Path:   f.Path,
					Line:   imp.Line,
					Column: imp.Column,
					Target: imp.Target,
				})
			}
		}
		for _, ref := range analysis.References {
			if !nameMatches(ref.Name) {
				continue
			}
			if kindFilter != "" && ref.Kind != kindFilter {
				continue
			}
			results = append(results, ReferenceMatch{
				Name:   ref.Name,
				Kind:   ref.Kind,
				Path:   f.Path,
				Line:   ref.Line,
				Column: ref.Column,
				Target: ref.Target,
			})
		}
	}

	// 2. Query routed shards in parallel waves.
	waveSize := max(r.shardConcurrency, 1)
	for waveStart := 0; waveStart < len(routed); waveStart += waveSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resultsMu.Lock()
		full := len(results) >= maxResults
		resultsMu.Unlock()
		if full {
			truncated.Store(true)
			stats.earlyStopped.Store(true)
			break
		}

		waveEnd := min(waveStart+waveSize, len(routed))
		wave := routed[waveStart:waveEnd]

		var firstErr error
		var errOnce sync.Once
		var wg sync.WaitGroup
		for _, sh := range wave {
			wg.Add(1)
			go func(meta ShardMeta) {
				defer wg.Done()
				toc, err := r.loadTOC(ctx, meta.ShardID, &stats)
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}
				entry, found := toc.LookupRef(targetHash)
				if !found || entry.Length == 0 {
					return
				}
				stats.shardsMatchedTOC.Add(1)

				raw, err := r.readRange(ctx, meta.ShardID, uint64(entry.Offset), entry.Length, &stats)
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}
				postings, err := decodeRefPostings(raw)
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}

				filtered := make([]RefPosting, 0, len(postings))
				docIDSet := make(map[uint32]struct{}, len(postings))
				for _, p := range postings {
					if !nameMatches(p.Name) {
						continue
					}
					pKind := refKindToString(p.RefKind)
					if kindFilter != "" && pKind != kindFilter {
						continue
					}
					filtered = append(filtered, p)
					docIDSet[p.DocID] = struct{}{}
				}
				if len(filtered) == 0 {
					return
				}

				docIDs := make([]uint32, 0, len(docIDSet))
				for id := range docIDSet {
					docIDs = append(docIDs, id)
				}
				fileMetas, err := r.resolveFiles(ctx, meta.ShardID, toc, docIDs, &stats)
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}

				var local []ReferenceMatch
				for _, p := range filtered {
					fm, ok := fileMetas[p.DocID]
					if !ok {
						continue
					}
					if suppressed.contains(fm.Path) {
						continue
					}
					if !PathMatchesPrefixes(fm.Path, prefixes) {
						continue
					}
					if req.PathFilter != nil && !req.PathFilter(fm.Path) {
						continue
					}
					stats.candidatesChecked.Add(1)
					local = append(local, ReferenceMatch{
						Name:   p.Name,
						Kind:   refKindToString(p.RefKind),
						Path:   fm.Path,
						Line:   int(p.Line),
						Column: int(p.Column),
						Target: p.Target,
					})
				}
				if len(local) > 0 {
					resultsMu.Lock()
					results = append(results, local...)
					resultsMu.Unlock()
				}
			}(sh)
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].Path != results[j].Path {
			return results[i].Path < results[j].Path
		}
		if results[i].Line != results[j].Line {
			return results[i].Line < results[j].Line
		}
		return results[i].Column < results[j].Column
	})
	if len(results) > maxResults {
		results = results[:maxResults]
		truncated.Store(true)
	}

	return &FindReferencesResult{
		References: results,
		Truncated:  truncated.Load(),
		Stats:      stats.snapshot(),
	}, nil
}

func normalizeMaxResults(n int) int {
	if n <= 0 {
		return defaultMaxResults
	}
	if n > hardMaxResults {
		return hardMaxResults
	}
	return n
}

func routeShards(shards []ShardMeta, prefixes []string) []ShardMeta {
	if len(prefixes) == 0 {
		return shards
	}
	out := make([]ShardMeta, 0, len(shards))
	for _, sh := range shards {
		if PathRangeOverlapsPrefixes(sh.MinPath, sh.MaxPath, prefixes) {
			out = append(out, sh)
		}
	}
	return out
}

type suppressedSet struct {
	exact    map[string]struct{}
	prefixes []string
}

func (s suppressedSet) contains(p string) bool {
	if len(s.exact) > 0 {
		if _, ok := s.exact[p]; ok {
			return true
		}
	}
	for _, pref := range s.prefixes {
		if p == pref || strings.HasPrefix(p, pref+"/") {
			return true
		}
	}
	return false
}

func prepareDelta(delta *DeltaOverlay, prefixes []string, pathFilter func(string) bool) (suppressedSet, []InputFile) {
	if delta == nil {
		return suppressedSet{}, nil
	}
	exact := make(map[string]struct{}, len(delta.Deleted)+len(delta.Upserted))
	for _, p := range delta.Deleted {
		if np := NormalizePath(p); np != "" {
			exact[np] = struct{}{}
		}
	}
	var delPrefixes []string
	for _, p := range delta.DeletedPrefixes {
		if np := NormalizePath(p); np != "" {
			delPrefixes = append(delPrefixes, np)
		}
	}
	byPath := make(map[string]InputFile, len(delta.Upserted))
	for _, f := range delta.Upserted {
		np := NormalizePath(f.Path)
		if np == "" {
			continue
		}
		f.Path = np
		exact[np] = struct{}{}
		if PathMatchesPrefixes(np, prefixes) && (pathFilter == nil || pathFilter(np)) {
			byPath[np] = f
		}
	}
	upserted := make([]InputFile, 0, len(byPath))
	for _, f := range byPath {
		upserted = append(upserted, f)
	}
	sort.Slice(upserted, func(i, j int) bool { return upserted[i].Path < upserted[j].Path })
	return suppressedSet{exact: exact, prefixes: delPrefixes}, upserted
}

func intersectSortedUint32(a, b []uint32) []uint32 {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	out := make([]uint32, 0, min(len(a), len(b)))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			out = append(out, a[i])
			i++
			j++
		} else if a[i] < b[j] {
			i++
		} else {
			j++
		}
	}
	return out
}

func unionSortedUint32(a, b []uint32) []uint32 {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := make([]uint32, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			out = append(out, a[i])
			i++
			j++
		} else if a[i] < b[j] {
			out = append(out, a[i])
			i++
		} else {
			out = append(out, b[j])
			j++
		}
	}
	out = append(out, a[i:]...)
	out = append(out, b[j:]...)
	return out
}
