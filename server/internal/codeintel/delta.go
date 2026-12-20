package codeintel

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/paths"
	"golang.org/x/sync/errgroup"
)

const (
	// MaxBasePackBytes caps the base index.pack read into memory during delta
	// compilation so a corrupt or oversized pack cannot exhaust server RAM.
	MaxBasePackBytes = MaxDecompressedSCIPBytes
	// MaxDeletedPathsPerDelta caps explicit deleted paths on a single delta upload.
	MaxDeletedPathsPerDelta = MaxDocumentsPerIndex
)

var (
	// ErrBaseIndexUnsupported is returned when a delta upload targets a legacy
	// unpacked v1 index that has no index.pack payload.
	ErrBaseIndexUnsupported = errors.New("codeintel: base index uses legacy unpacked format")
	// ErrBaseIndexMismatch is returned when the delta's path prefix or indexer
	// does not match the target base index.
	ErrBaseIndexMismatch = errors.New("codeintel: base index does not match delta scope")
	// ErrBaseIndexForbidden is returned when the base index contains files
	// outside the caller's allowed slice/folder boundary.
	ErrBaseIndexForbidden = errors.New("codeintel: base index contains files outside allowed path boundary")
)

// DeltaCompileOptions configures incremental SCIP delta compilation on top of a
// previously compiled v2 packed index.
type DeltaCompileOptions struct {
	CompileOptions
	// DeletedPaths lists repository-relative, prefix-relative, or canonical
	// paths removed since the base index commit. Any path with ".." segments is
	// rejected; valid paths outside the allowed boundary are ignored.
	DeletedPaths []string
}

// CompileAndStoreSCIPDelta applies a small incremental SCIP payload (and/or
// explicit deleted paths) on top of an existing packed v2 base index under
// baseRootKey, writing a new self-contained packed index + manifest under
// rootKey. Untouched file shards and unmodified symbol buckets are copied as
// raw compressed bytes directly from the base pack without re-decoding or
// re-compressing.
func (s *ShardStore) CompileAndStoreSCIPDelta(
	ctx context.Context,
	rootKey, baseRootKey string,
	scipData []byte,
	opts DeltaCompileOptions,
) (*CompileResult, error) {
	if s == nil || s.objects == nil {
		return nil, errors.New("codeintel: object store is not configured")
	}
	baseRootKey = strings.TrimSpace(baseRootKey)
	if baseRootKey == "" {
		return nil, fmt.Errorf("%w: base index root key is required", ErrInvalidSCIP)
	}
	if len(opts.DeletedPaths) > MaxDeletedPathsPerDelta {
		return nil, fmt.Errorf("%w: deleted path count exceeds %d", ErrPayloadTooLarge, MaxDeletedPathsPerDelta)
	}

	baseManifest, err := s.GetManifest(ctx, baseRootKey)
	if err != nil {
		return nil, err
	}
	if baseManifest == nil || !baseManifest.isPacked() {
		return nil, ErrBaseIndexUnsupported
	}

	basePrefix := NormalizeManifestPathPrefix(baseManifest.PathPrefix)
	reqPrefix := NormalizeManifestPathPrefix(opts.PathPrefix)
	if reqPrefix != "" && basePrefix != reqPrefix {
		return nil, fmt.Errorf("%w: base path_prefix %q != delta path_prefix %q", ErrBaseIndexMismatch, basePrefix, reqPrefix)
	}
	effectivePrefix := reqPrefix
	if effectivePrefix == "" && basePrefix != "" {
		effectivePrefix = basePrefix
		opts.PathPrefix = basePrefix
	}

	allow := opts.AllowPath
	if allow == nil {
		allow = func(canonical string) bool {
			return pathMatchesIncluded(canonical, opts.SliceIncludedPaths)
		}
	}
	for p, entry := range baseManifest.FileOffsets {
		if entry.Length <= 0 {
			continue
		}
		if !allow(p) {
			return nil, fmt.Errorf("%w: %s", ErrBaseIndexForbidden, p)
		}
	}

	c := newSCIPCompiler(opts.CompileOptions)
	if len(scipData) > 0 {
		err := StreamSCIP(scipData, SCIPVisitor{
			OnMetadata: func(meta SCIPMetadata) error {
				c.applyMetadata(meta)
				return nil
			},
			OnDocument: func(doc SCIPDocument) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				return c.addDocument(doc)
			},
			OnExternalSymbol: func(sym SCIPSymbolInfo) error {
				c.addExternalSymbol(sym)
				return nil
			},
		})
		if err != nil {
			return nil, err
		}
	}

	if c.indexerName == "" {
		c.indexerName = strings.TrimSpace(baseManifest.IndexerName)
	} else if baseName := strings.TrimSpace(baseManifest.IndexerName); baseName != "" && !strings.EqualFold(baseName, c.indexerName) {
		return nil, fmt.Errorf("%w: base indexer %q != delta indexer %q", ErrBaseIndexMismatch, baseName, c.indexerName)
	}
	if c.indexerVersion == "" {
		c.indexerVersion = strings.TrimSpace(baseManifest.IndexerVersion)
	}

	deletedSet := make(map[string]struct{}, len(opts.DeletedPaths))
	for _, rawDel := range opts.DeletedPaths {
		canonical, ok, derr := normalizeDeletedPath(rawDel, opts.CompileOptions, effectivePrefix, allow, baseManifest.FileOffsets)
		if derr != nil {
			return nil, derr
		}
		if !ok {
			continue
		}
		if _, replaced := c.fileShards[canonical]; replaced {
			// If a file is present in the delta SCIP (e.g. recreated/renamed),
			// the new delta document supersedes the delete entry.
			continue
		}
		deletedSet[canonical] = struct{}{}
	}

	affectedPaths := make(map[string]struct{}, len(c.fileShards)+len(deletedSet))
	for p := range c.fileShards {
		affectedPaths[p] = struct{}{}
	}
	for p := range deletedSet {
		affectedPaths[p] = struct{}{}
	}

	keptBasePaths := make([]string, 0, len(baseManifest.FileOffsets))
	for p, entry := range baseManifest.FileOffsets {
		if entry.Length <= 0 {
			continue
		}
		if _, affected := affectedPaths[p]; affected {
			continue
		}
		keptBasePaths = append(keptBasePaths, p)
	}
	totalDocs := len(keptBasePaths) + len(c.fileShards)
	if totalDocs > MaxDocumentsPerIndex {
		return nil, fmt.Errorf("%w: document count exceeds %d", ErrPayloadTooLarge, MaxDocumentsPerIndex)
	}

	var basePack []byte
	if baseManifest.PackFile != "" && (len(baseManifest.FileOffsets) > 0 || len(baseManifest.BucketOffsets) > 0) {
		basePack, err = s.readBasePack(ctx, baseManifest.packKey(baseRootKey))
		if err != nil {
			return nil, err
		}
	}

	// Decode ONLY the old base FileShards for affectedPaths so we compute exact
	// removed occurrence and per-symbol reference counts without touching any
	// unchanged files.
	var (
		removedOccurrences int64
		oldFileRefCounts   = make(map[string]int32)
	)
	for p := range affectedPaths {
		entry, ok := baseManifest.FileOffsets[p]
		if !ok || entry.Length <= 0 {
			continue
		}
		raw, serr := slicePackEntry(basePack, entry)
		if serr != nil {
			return nil, fmt.Errorf("codeintel: base file shard %s: %w", p, serr)
		}
		var oldShard FileShard
		if err := decodeGzipJSONBytes(raw, &oldShard); err != nil {
			return nil, fmt.Errorf("codeintel: decode base file shard %s: %w", p, err)
		}
		removedOccurrences += int64(len(oldShard.Occurrences))
		for _, occ := range oldShard.Occurrences {
			if !occ.IsDefinition() && occ.Symbol != "" {
				oldFileRefCounts[occ.Symbol]++
			}
		}
	}

	newOccurrenceCount := int64(baseManifest.OccurrenceCount) - removedOccurrences + c.totalOccurrences
	if newOccurrenceCount < c.totalOccurrences {
		newOccurrenceCount = c.totalOccurrences
	}
	if newOccurrenceCount > MaxOccurrencesPerIndex {
		return nil, fmt.Errorf("%w: occurrence count exceeds %d", ErrPayloadTooLarge, MaxOccurrencesPerIndex)
	}

	c.wireImplementations()
	deltaBuckets := make([]map[string]*SymbolRecord, SymbolBucketCount)
	hasDeltaSyms := false
	for symID, rec := range c.symMeta {
		if isEmptySymbolRecord(rec) {
			continue
		}
		bIdx := SymbolBucketIndex(symID)
		if deltaBuckets[bIdx] == nil {
			deltaBuckets[bIdx] = make(map[string]*SymbolRecord)
		}
		deltaBuckets[bIdx][symID] = rec
		hasDeltaSyms = true
	}

	deltaFilePaths := make([]string, 0, len(c.fileShards))
	for p := range c.fileShards {
		deltaFilePaths = append(deltaFilePaths, p)
	}
	sort.Strings(deltaFilePaths)

	encodedDeltaFiles := make([][]byte, len(deltaFilePaths))
	encodedBuckets := make([][]byte, SymbolBucketCount)
	bucketSymbolCounts := make([]int32, SymbolBucketCount)

	noopBuckets := len(affectedPaths) == 0 && !hasDeltaSyms

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(16)

	for idx, p := range deltaFilePaths {
		idx := idx
		p := p
		fs := c.fileShards[p]
		sortFileOccurrences(fs.Occurrences)
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			raw, err := encodeGzipJSON(fs)
			if err != nil {
				return fmt.Errorf("codeintel: encode delta file shard %s: %w", p, err)
			}
			encodedDeltaFiles[idx] = raw
			return nil
		})
	}

	if noopBuckets {
		for i, entry := range baseManifest.BucketOffsets {
			if i < 0 || i >= SymbolBucketCount || entry.Length <= 0 {
				continue
			}
			raw, serr := slicePackEntry(basePack, entry)
			if serr != nil {
				return nil, fmt.Errorf("codeintel: base symbol bucket %02d: %w", i, serr)
			}
			encodedBuckets[i] = raw
		}
	} else {
		for i := 0; i < SymbolBucketCount; i++ {
			baseEntry, hasBase := baseManifest.BucketOffsets[i]
			if hasBase && baseEntry.Length <= 0 {
				hasBase = false
			}
			deltaSyms := deltaBuckets[i]
			if !hasBase && len(deltaSyms) == 0 {
				continue
			}
			i := i
			g.Go(func() error {
				if err := gctx.Err(); err != nil {
					return err
				}
				var (
					rawBase        []byte
					bkt            SymbolBucket
					bucketModified bool
				)
				if hasBase {
					var serr error
					rawBase, serr = slicePackEntry(basePack, baseEntry)
					if serr != nil {
						return fmt.Errorf("codeintel: base symbol bucket %02d: %w", i, serr)
					}
					if err := decodeGzipJSONBytes(rawBase, &bkt); err != nil {
						return fmt.Errorf("codeintel: decode base symbol bucket %02d: %w", i, err)
					}
				}
				if bkt.Symbols == nil {
					bkt.Symbols = make(map[string]*SymbolRecord, len(deltaSyms))
				}

				if hasBase && len(affectedPaths) > 0 {
					for symID, rec := range bkt.Symbols {
						if isLocalSymbolForAffected(symID, affectedPaths) {
							delete(bkt.Symbols, symID)
							bucketModified = true
							continue
						}
						if rec == nil {
							delete(bkt.Symbols, symID)
							bucketModified = true
							continue
						}
						if pruneSymbolRecord(rec, affectedPaths, oldFileRefCounts[symID]) {
							bucketModified = true
							if len(rec.Definitions) == 0 && len(rec.Implementations) == 0 && rec.TotalReferences == 0 {
								delete(bkt.Symbols, symID)
							}
						}
					}
				}

				for symID, deltaRec := range deltaSyms {
					bucketModified = true
					merged := mergeSymbolRecord(bkt.Symbols[symID], deltaRec)
					if merged == nil {
						delete(bkt.Symbols, symID)
					} else {
						bkt.Symbols[symID] = merged
					}
				}

				bucketSymbolCounts[i] = int32(len(bkt.Symbols))
				if !bucketModified && hasBase {
					// Zero-recompression fast path: copy original compressed bucket bytes.
					encodedBuckets[i] = rawBase
					return nil
				}
				if len(bkt.Symbols) == 0 {
					return nil
				}
				raw, err := encodeGzipJSON(&bkt)
				if err != nil {
					return fmt.Errorf("codeintel: encode delta symbol bucket %02d: %w", i, err)
				}
				encodedBuckets[i] = raw
				return nil
			})
		}
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	var symbolCount int32
	if noopBuckets {
		symbolCount = baseManifest.SymbolCount
	} else {
		for _, n := range bucketSymbolCounts {
			symbolCount += n
		}
	}

	allFileBytes := make(map[string][]byte, totalDocs)
	allFilePaths := make([]string, 0, totalDocs)
	for _, p := range keptBasePaths {
		raw, serr := slicePackEntry(basePack, baseManifest.FileOffsets[p])
		if serr != nil {
			return nil, fmt.Errorf("codeintel: base file shard %s: %w", p, serr)
		}
		allFileBytes[p] = raw
		allFilePaths = append(allFilePaths, p)
	}
	for idx, p := range deltaFilePaths {
		allFileBytes[p] = encodedDeltaFiles[idx]
		allFilePaths = append(allFilePaths, p)
	}
	sort.Strings(allFilePaths)

	var packSize int
	for _, p := range allFilePaths {
		packSize += len(allFileBytes[p])
	}
	for _, b := range encodedBuckets {
		packSize += len(b)
	}

	var (
		packBuf       bytes.Buffer
		fileOffsets   map[string]PackEntry
		bucketOffsets map[int]PackEntry
		packFile      string
	)
	if packSize > 0 {
		packBuf.Grow(packSize)
		if len(allFilePaths) > 0 {
			fileOffsets = make(map[string]PackEntry, len(allFilePaths))
		}
		for _, p := range allFilePaths {
			raw := allFileBytes[p]
			if len(raw) == 0 {
				continue
			}
			off := int64(packBuf.Len())
			_, _ = packBuf.Write(raw)
			fileOffsets[p] = PackEntry{Offset: off, Length: int64(len(raw))}
		}
		for i, raw := range encodedBuckets {
			if len(raw) == 0 {
				continue
			}
			if bucketOffsets == nil {
				bucketOffsets = make(map[int]PackEntry)
			}
			off := int64(packBuf.Len())
			_, _ = packBuf.Write(raw)
			bucketOffsets[i] = PackEntry{Offset: off, Length: int64(len(raw))}
		}
		packFile = packFileName
		packKey := packObjectKey(rootKey)
		if err := s.objects.Put(ctx, packKey, bytes.NewReader(packBuf.Bytes())); err != nil {
			return nil, fmt.Errorf("codeintel: store pack %s: %w", packKey, err)
		}
	}

	packBytes := int64(packBuf.Len())
	manifest := &Manifest{
		Version:         2,
		IndexerName:     c.indexerName,
		IndexerVersion:  c.indexerVersion,
		PathPrefix:      effectivePrefix,
		DocumentCount:   int32(len(allFilePaths)),
		SymbolCount:     symbolCount,
		OccurrenceCount: int32(newOccurrenceCount),
		BucketCount:     SymbolBucketCount,
		TotalBytes:      packBytes,
		PackFile:        packFile,
		FileOffsets:     fileOffsets,
		BucketOffsets:   bucketOffsets,
	}
	mn, err := s.putGzipJSON(ctx, manifestObjectKey(rootKey), manifest)
	if err != nil {
		if packFile != "" {
			_ = s.objects.Delete(ctx, packObjectKey(rootKey))
		}
		return nil, fmt.Errorf("codeintel: store manifest: %w", err)
	}
	finalBytes := packBytes + mn

	return &CompileResult{
		IndexerName:     c.indexerName,
		IndexerVersion:  c.indexerVersion,
		PathPrefix:      effectivePrefix,
		DocumentCount:   int32(len(allFilePaths)),
		SymbolCount:     symbolCount,
		OccurrenceCount: int32(newOccurrenceCount),
		SizeBytes:       finalBytes,
	}, nil
}

func (s *ShardStore) readBasePack(ctx context.Context, packKey string) ([]byte, error) {
	rc, err := s.objects.Get(ctx, packKey, 0, 0)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	data, err := io.ReadAll(io.LimitReader(rc, MaxBasePackBytes+1))
	if err != nil {
		return nil, fmt.Errorf("codeintel: read base pack %s: %w", packKey, err)
	}
	if int64(len(data)) > MaxBasePackBytes {
		return nil, fmt.Errorf("%w: base pack exceeds %d bytes", ErrPayloadTooLarge, MaxBasePackBytes)
	}
	return data, nil
}

func slicePackEntry(pack []byte, entry PackEntry) ([]byte, error) {
	if entry.Offset < 0 || entry.Length < 0 || entry.Offset+entry.Length > int64(len(pack)) {
		return nil, fmt.Errorf("%w: invalid pack entry offset=%d length=%d pack=%d", ErrInvalidSCIP, entry.Offset, entry.Length, len(pack))
	}
	return pack[entry.Offset : entry.Offset+entry.Length], nil
}

func decodeGzipJSONBytes(encoded []byte, out any) error {
	gr, err := gzip.NewReader(bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	defer gr.Close()

	raw, err := io.ReadAll(io.LimitReader(gr, 32<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func normalizeDeletedPath(
	raw string,
	opts CompileOptions,
	effectivePrefix string,
	allow func(string) bool,
	baseOffsets map[string]PackEntry,
) (string, bool, error) {
	rel := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if rel == "" {
		return "", false, nil
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", false, fmt.Errorf("%w: delete_path %q contains path traversal", ErrInvalidSCIP, raw)
		}
	}

	var candidates []string
	addCandidate := func(cand string) {
		if cand == "" || cand == "/" || !allow(cand) {
			return
		}
		for _, existing := range candidates {
			if existing == cand {
				return
			}
		}
		candidates = append(candidates, cand)
	}

	// 1. Canonical depot path ("/account/slice/...")
	if strings.HasPrefix(rel, "/") {
		if cand, err := paths.Canonical(rel); err == nil {
			addCandidate(cand)
		}
	} else {
		// 2. Prefix-relative path (same convention as SCIP relative_path).
		if cand, ok := NormalizeDocumentPath(rel, opts); ok {
			addCandidate(cand)
		}
		// 3. Slice-root-relative path (e.g. "turbo/packages/a/foo.ts" when path_prefix="turbo").
		if effectivePrefix != "" {
			trimmed := strings.TrimPrefix(rel, "./")
			if sub, ok := strings.CutPrefix(trimmed, effectivePrefix+"/"); ok && sub != "" {
				if cand, ok := NormalizeDocumentPath(sub, opts); ok {
					addCandidate(cand)
				}
			}
			noPrefixOpts := opts
			noPrefixOpts.PathPrefix = ""
			if cand, ok := NormalizeDocumentPath(trimmed, noPrefixOpts); ok {
				for _, inc := range opts.SliceIncludedPaths {
					base := strings.TrimSuffix(strings.TrimSpace(inc), "/")
					pref := path.Clean(path.Join(base, effectivePrefix))
					if cand == pref || strings.HasPrefix(cand, pref+"/") {
						addCandidate(cand)
					}
				}
				if len(opts.SliceIncludedPaths) == 0 {
					pref := "/" + effectivePrefix
					if cand == pref || strings.HasPrefix(cand, pref+"/") {
						addCandidate(cand)
					}
				}
			}
		}
	}

	if len(candidates) == 0 {
		return "", false, nil
	}
	for _, cand := range candidates {
		if entry, exists := baseOffsets[cand]; exists && entry.Length > 0 {
			return cand, true, nil
		}
	}
	return candidates[0], true, nil
}

func isLocalSymbolForAffected(symID string, affectedPaths map[string]struct{}) bool {
	rest, ok := strings.CutPrefix(symID, "local:")
	if !ok {
		return false
	}
	idx := strings.LastIndexByte(rest, ':')
	if idx <= 0 {
		return false
	}
	_, hit := affectedPaths[rest[:idx]]
	return hit
}

func pruneSymbolLocations(locs []SymbolLocation, affected map[string]struct{}) ([]SymbolLocation, int) {
	if len(locs) == 0 {
		return locs, 0
	}
	kept := locs[:0]
	removed := 0
	for _, loc := range locs {
		if _, hit := affected[loc.Path]; hit {
			removed++
			continue
		}
		kept = append(kept, loc)
	}
	if removed == 0 {
		return locs, 0
	}
	if len(kept) == 0 {
		return nil, removed
	}
	return kept, removed
}

// pruneSymbolRecord strips all definition, implementation, and reference
// locations residing in affectedPaths and decrements TotalReferences using the
// exact old-file reference count when available (avoiding drift on ubiquitous
// symbols that exceeded MaxStoredReferencesPerSymbol).
func pruneSymbolRecord(rec *SymbolRecord, affected map[string]struct{}, exactOldRefCount int32) bool {
	var (
		removedDefs  int
		removedImpls int
		removedRefs  int
	)
	rec.Definitions, removedDefs = pruneSymbolLocations(rec.Definitions, affected)
	rec.Implementations, removedImpls = pruneSymbolLocations(rec.Implementations, affected)
	rec.References, removedRefs = pruneSymbolLocations(rec.References, affected)

	refDelta := int32(removedRefs)
	if exactOldRefCount > refDelta {
		refDelta = exactOldRefCount
	}
	if refDelta > 0 {
		rec.TotalReferences -= refDelta
		if rec.TotalReferences < int32(len(rec.References)) {
			rec.TotalReferences = int32(len(rec.References))
		}
	}
	return removedDefs > 0 || removedImpls > 0 || removedRefs > 0 || refDelta > 0
}

func isEmptySymbolRecord(rec *SymbolRecord) bool {
	return rec == nil || (len(rec.Definitions) == 0 && len(rec.Implementations) == 0 && rec.TotalReferences == 0 && rec.HoverMarkdown == "")
}

func finalizeSymbolRecord(rec *SymbolRecord) {
	if rec == nil {
		return
	}
	rec.DisplayName = SCIPDisplayName(rec.DisplayName, rec.Symbol)
	if rec.Kind == "" {
		rec.Kind = SCIPKindName(0, rec.Symbol)
	}
	sortSymbolLocations(rec.Definitions)
	sortSymbolLocations(rec.Implementations)
	sortSymbolLocations(rec.References)
}

func mergeSymbolLocations(baseLocs, deltaLocs []SymbolLocation, limit int) []SymbolLocation {
	if len(deltaLocs) == 0 {
		return baseLocs
	}
	seen := make(map[string]struct{}, len(baseLocs)+len(deltaLocs))
	out := make([]SymbolLocation, 0, min(len(baseLocs)+len(deltaLocs), limit))
	add := func(loc SymbolLocation) {
		if len(out) >= limit {
			return
		}
		key := fmt.Sprintf("%s:%d:%d", loc.Path, loc.StartLine, loc.StartCol)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, loc)
	}
	for _, loc := range baseLocs {
		add(loc)
	}
	for _, loc := range deltaLocs {
		add(loc)
	}
	sortSymbolLocations(out)
	return out
}

func mergeSymbolRecord(baseRec, deltaRec *SymbolRecord) *SymbolRecord {
	if deltaRec == nil {
		return baseRec
	}
	if baseRec == nil {
		cp := *deltaRec
		cp.Definitions = append([]SymbolLocation(nil), deltaRec.Definitions...)
		cp.Implementations = append([]SymbolLocation(nil), deltaRec.Implementations...)
		cp.References = append([]SymbolLocation(nil), deltaRec.References...)
		finalizeSymbolRecord(&cp)
		if isEmptySymbolRecord(&cp) {
			return nil
		}
		return &cp
	}

	definedInDelta := len(deltaRec.Definitions) > 0
	if dn := strings.TrimSpace(deltaRec.DisplayName); dn != "" && (definedInDelta || baseRec.DisplayName == "") {
		baseRec.DisplayName = dn
	}
	if k := strings.TrimSpace(deltaRec.Kind); k != "" && (definedInDelta || baseRec.Kind == "" || baseRec.Kind == "symbol") {
		baseRec.Kind = k
	}
	if md := strings.TrimSpace(deltaRec.HoverMarkdown); md != "" && (definedInDelta || baseRec.HoverMarkdown == "") {
		baseRec.HoverMarkdown = md
	}
	if enc := strings.TrimSpace(deltaRec.EnclosingSymbol); enc != "" && (definedInDelta || baseRec.EnclosingSymbol == "") {
		baseRec.EnclosingSymbol = enc
	}
	if len(deltaRec.Definitions) > 0 {
		baseRec.Definitions = mergeSymbolLocations(baseRec.Definitions, deltaRec.Definitions, MaxStoredDefsPerSymbol)
	}
	if len(deltaRec.Implementations) > 0 {
		baseRec.Implementations = mergeSymbolLocations(baseRec.Implementations, deltaRec.Implementations, MaxStoredDefsPerSymbol)
	}
	if deltaRec.TotalReferences > 0 || len(deltaRec.References) > 0 {
		baseRec.References = mergeSymbolLocations(baseRec.References, deltaRec.References, MaxStoredReferencesPerSymbol)
		baseRec.TotalReferences += deltaRec.TotalReferences
		if baseRec.TotalReferences < int32(len(baseRec.References)) {
			baseRec.TotalReferences = int32(len(baseRec.References))
		}
	}
	finalizeSymbolRecord(baseRec)
	if isEmptySymbolRecord(baseRec) {
		return nil
	}
	return baseRec
}
