package searchshard

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"gitslice.io/gitslice/contracts/codesearch"
)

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
