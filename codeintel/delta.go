package codeintel

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
)

// CompileAndStoreSCIPDelta executes an O(changed files) incremental update on
// top of an existing CAS base manifest at baseRootKey:
//   - Only old CASDocBlobs for affected (modified or deleted) files are read.
//   - Only symbol buckets containing symbols touched by old or new affected
//     files (including implementation-target edges) are read and rewritten.
//   - All untouched FileBlobs and untouched SymbolBucketKeys are copied by
//     content-addressed key reference with zero ObjectStore reads or writes.
func (s *ShardStore) CompileAndStoreSCIPDelta(
	ctx context.Context,
	rootKey, baseRootKey string,
	scipData []byte,
	opts DeltaCompileOptions,
) (*CompileResult, error) {
	if s == nil || s.objects == nil {
		return nil, errors.New("codeintel: object store is not configured")
	}
	rootKey = strings.TrimRight(strings.TrimSpace(rootKey), "/")
	baseRootKey = strings.TrimRight(strings.TrimSpace(baseRootKey), "/")
	if rootKey == "" || baseRootKey == "" {
		return nil, fmt.Errorf("%w: root key and base root key are required", ErrInvalidSCIP)
	}
	if len(opts.DeletedPaths) > MaxDeletedPathsPerDelta {
		return nil, fmt.Errorf("%w: deleted path count exceeds %d", ErrPayloadTooLarge, MaxDeletedPathsPerDelta)
	}

	baseManifest, err := s.GetManifest(ctx, baseRootKey)
	if err != nil {
		return nil, err
	}
	if !baseManifest.IsSupported() {
		return nil, ErrBaseIndexUnsupported
	}
	return s.compileAndStoreSCIPDelta(ctx, rootKey, baseRootKey, baseManifest, scipData, opts)
}

// FastForwardManifest publishes a new CAS manifest at rootKey derived from
// baseRootKey without requiring a SCIP re-index.
//   - When deletedPaths is empty (e.g. docs-only or non-code commits), it copies
//     100% of FileBlobs and SymbolBucketKeys by reference in a single manifest
//     ObjectStore Put (zero doc or symbol bucket I/O).
//   - When deletedPaths is non-empty (delete-only commits), it runs the
//     O(deleted files) CAS delta with empty scipData.
func (s *ShardStore) FastForwardManifest(
	ctx context.Context,
	rootKey, baseRootKey string,
	deletedPaths []string,
	opts CompileOptions,
) (*CompileResult, error) {
	if s == nil || s.objects == nil {
		return nil, errors.New("codeintel: object store is not configured")
	}
	rootKey = strings.TrimRight(strings.TrimSpace(rootKey), "/")
	baseRootKey = strings.TrimRight(strings.TrimSpace(baseRootKey), "/")
	if rootKey == "" || baseRootKey == "" {
		return nil, fmt.Errorf("%w: root key and base root key are required", ErrInvalidSCIP)
	}
	if len(deletedPaths) > MaxDeletedPathsPerDelta {
		return nil, fmt.Errorf("%w: deleted path count exceeds %d", ErrPayloadTooLarge, MaxDeletedPathsPerDelta)
	}

	baseManifest, err := s.GetManifest(ctx, baseRootKey)
	if err != nil {
		return nil, err
	}
	if !baseManifest.IsSupported() {
		return nil, ErrBaseIndexUnsupported
	}

	if len(deletedPaths) > 0 {
		return s.compileAndStoreSCIPDelta(ctx, rootKey, baseRootKey, baseManifest, nil, DeltaCompileOptions{
			CompileOptions: opts,
			DeletedPaths:   deletedPaths,
		})
	}

	effectivePrefix, err := validateBaseManifestScope(baseManifest, opts)
	if err != nil {
		return nil, err
	}

	indexerName := strings.TrimSpace(opts.IndexerName)
	if indexerName == "" {
		indexerName = strings.TrimSpace(baseManifest.IndexerName)
	} else if baseName := strings.TrimSpace(baseManifest.IndexerName); baseName != "" && !strings.EqualFold(baseName, indexerName) {
		return nil, fmt.Errorf("%w: base indexer %q != fast-forward indexer %q", ErrBaseIndexMismatch, baseName, indexerName)
	}
	indexerVersion := strings.TrimSpace(opts.IndexerVersion)
	if indexerVersion == "" {
		indexerVersion = strings.TrimSpace(baseManifest.IndexerVersion)
	}

	return s.writeFastForwardManifest(ctx, rootKey, baseManifest, effectivePrefix, indexerName, indexerVersion)
}

func validateBaseManifestScope(baseManifest *Manifest, opts CompileOptions) (string, error) {
	basePrefix := NormalizeManifestPathPrefix(baseManifest.PathPrefix)
	reqPrefix := NormalizeManifestPathPrefix(opts.PathPrefix)
	if reqPrefix != "" && basePrefix != reqPrefix {
		return "", fmt.Errorf("%w: base path_prefix %q != delta path_prefix %q", ErrBaseIndexMismatch, basePrefix, reqPrefix)
	}
	effectivePrefix := reqPrefix
	if effectivePrefix == "" && basePrefix != "" {
		effectivePrefix = basePrefix
	}

	allow := defaultAllowPath(opts)
	casPrefix := strings.TrimSpace(baseManifest.CASPrefix)
	for p, ref := range baseManifest.FileBlobs {
		if ref.Key == "" {
			continue
		}
		if !allow(p) {
			return "", fmt.Errorf("%w: %s", ErrBaseIndexForbidden, p)
		}
		if !isValidCASObjectKey(casPrefix, ref.Key) {
			return "", fmt.Errorf("%w: invalid CAS doc key %q for %s", ErrInvalidSCIP, ref.Key, p)
		}
	}
	for bIdx, bKey := range baseManifest.SymbolBucketKeys {
		if bKey == "" {
			continue
		}
		if !isValidCASObjectKey(casPrefix, bKey) {
			return "", fmt.Errorf("%w: invalid CAS symbol bucket key %q for bucket %d", ErrInvalidSCIP, bKey, bIdx)
		}
	}
	if baseManifest.CatalogKey != "" && !isValidCASObjectKey(casPrefix, baseManifest.CatalogKey) {
		return "", fmt.Errorf("%w: invalid CAS catalog key %q", ErrInvalidSCIP, baseManifest.CatalogKey)
	}
	return effectivePrefix, nil
}

func (s *ShardStore) writeFastForwardManifest(
	ctx context.Context,
	rootKey string,
	baseManifest *Manifest,
	effectivePrefix, indexerName, indexerVersion string,
) (*CompileResult, error) {
	casPrefix := strings.TrimSpace(baseManifest.CASPrefix)
	if casPrefix == "" {
		casPrefix = CASPrefixFromRootKey(rootKey)
	}
	var fileBlobs map[string]CASFileRef
	if len(baseManifest.FileBlobs) > 0 {
		fileBlobs = make(map[string]CASFileRef, len(baseManifest.FileBlobs))
		for p, ref := range baseManifest.FileBlobs {
			if ref.Key != "" {
				fileBlobs[p] = ref
			}
		}
	}
	var bucketKeys map[int]string
	if len(baseManifest.SymbolBucketKeys) > 0 {
		bucketKeys = make(map[int]string, len(baseManifest.SymbolBucketKeys))
		for bIdx, bKey := range baseManifest.SymbolBucketKeys {
			if bKey != "" {
				bucketKeys[bIdx] = bKey
			}
		}
	}

	manifest := &Manifest{
		Version:          ManifestFormatVersion,
		IndexerName:      indexerName,
		IndexerVersion:   indexerVersion,
		PathPrefix:       effectivePrefix,
		DocumentCount:    int32(len(fileBlobs)),
		SymbolCount:      baseManifest.SymbolCount,
		OccurrenceCount:  baseManifest.OccurrenceCount,
		BucketCount:      SymbolBucketCount,
		TotalBytes:       baseManifest.TotalBytes,
		CASPrefix:        casPrefix,
		FileBlobs:        fileBlobs,
		SymbolBucketKeys: bucketKeys,
		CatalogKey:       baseManifest.CatalogKey,
	}
	mn, err := s.putGzipJSON(ctx, manifestObjectKey(rootKey), manifest)
	if err != nil {
		return nil, fmt.Errorf("codeintel: store fast-forward manifest: %w", err)
	}
	return &CompileResult{
		IndexerName:     manifest.IndexerName,
		IndexerVersion:  manifest.IndexerVersion,
		PathPrefix:      manifest.PathPrefix,
		DocumentCount:   manifest.DocumentCount,
		SymbolCount:     manifest.SymbolCount,
		OccurrenceCount: manifest.OccurrenceCount,
		SizeBytes:       manifest.TotalBytes + mn,
	}, nil
}

func (s *ShardStore) compileAndStoreSCIPDelta(
	ctx context.Context,
	rootKey, baseRootKey string,
	baseManifest *Manifest,
	scipData []byte,
	opts DeltaCompileOptions,
) (*CompileResult, error) {
	effectivePrefix, err := validateBaseManifestScope(baseManifest, opts.CompileOptions)
	if err != nil {
		return nil, err
	}
	if opts.PathPrefix == "" && effectivePrefix != "" {
		opts.PathPrefix = effectivePrefix
	}
	allow := defaultAllowPath(opts.CompileOptions)

	c := newSCIPCompiler(opts.CompileOptions, true)
	if err := streamSCIPIntoCompiler(ctx, scipData, c); err != nil {
		return nil, err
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
		canonical, ok, derr := normalizeDeletedPath(rawDel, opts.CompileOptions, effectivePrefix, allow, baseManifest.HasFilePath)
		if derr != nil {
			return nil, derr
		}
		if !ok {
			continue
		}
		if _, replaced := c.fileShards[canonical]; replaced {
			// A document present in the delta SCIP supersedes an explicit delete.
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

	keptBaseCount := 0
	for p, ref := range baseManifest.FileBlobs {
		if ref.Key == "" {
			continue
		}
		if _, affected := affectedPaths[p]; affected {
			continue
		}
		keptBaseCount++
	}
	totalDocs := keptBaseCount + len(c.fileShards)
	if totalDocs > MaxDocumentsPerIndex {
		return nil, fmt.Errorf("%w: document count exceeds %d", ErrPayloadTooLarge, MaxDocumentsPerIndex)
	}

	// Collect ONLY the affected paths that existed in baseManifest.FileBlobs so
	// we never read untouched file blobs.
	oldAffectedPaths := make([]string, 0, len(affectedPaths))
	for p := range affectedPaths {
		if ref, ok := baseManifest.FileBlobs[p]; ok && ref.Key != "" {
			oldAffectedPaths = append(oldAffectedPaths, p)
		}
	}
	sort.Strings(oldAffectedPaths)

	oldDocs := make([]*CASDocBlob, len(oldAffectedPaths))
	oldDocSizes := make([]int64, len(oldAffectedPaths))
	if len(oldAffectedPaths) > 0 {
		fg, fgctx := errgroup.WithContext(ctx)
		fg.SetLimit(casWriteConcurrency)
		for i, p := range oldAffectedPaths {
			i := i
			p := p
			ref := baseManifest.FileBlobs[p]
			fg.Go(func() error {
				if err := fgctx.Err(); err != nil {
					return err
				}
				doc, sz, derr := s.getCASDocBlobWithSize(fgctx, ref.Key)
				if derr != nil {
					return fmt.Errorf("codeintel: read base CAS doc %s (%s): %w", p, baseRootKey, derr)
				}
				oldDocs[i] = doc
				oldDocSizes[i] = sz
				return nil
			})
		}
		if err := fg.Wait(); err != nil {
			return nil, err
		}
	}

	var (
		removedOccurrences int64
		removedDocBytes    int64
		oldFileRefCounts   = make(map[string]int32)
		touchedSymbols     = make(map[string]struct{})
	)
	for i, oldDoc := range oldDocs {
		if oldDoc == nil {
			continue
		}
		removedOccurrences += int64(len(oldDoc.Occurrences))
		removedDocBytes += oldDocSizes[i]

		for _, occ := range oldDoc.Occurrences {
			if occ.Symbol == "" {
				continue
			}
			touchedSymbols[occ.Symbol] = struct{}{}
			if !occ.IsDefinition() {
				oldFileRefCounts[occ.Symbol]++
			}
		}
		for _, contrib := range oldDoc.Contributions {
			if contrib.Symbol != "" {
				touchedSymbols[contrib.Symbol] = struct{}{}
			}
			for _, ifaceSym := range contrib.ImplTargets {
				if ifaceSym != "" {
					touchedSymbols[ifaceSym] = struct{}{}
				}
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
	c.propagateImplTargetsToFiles()

	deltaBuckets := make(map[int]map[string]*SymbolRecord)
	for symID, rec := range c.symMeta {
		if isEmptySymbolRecord(rec) {
			continue
		}
		touchedSymbols[symID] = struct{}{}
		bIdx := SymbolBucketIndex(symID)
		if deltaBuckets[bIdx] == nil {
			deltaBuckets[bIdx] = make(map[string]*SymbolRecord)
		}
		deltaBuckets[bIdx][symID] = rec
	}

	touchedBucketSyms := make(map[int][]string)
	for symID := range touchedSymbols {
		bIdx := SymbolBucketIndex(symID)
		touchedBucketSyms[bIdx] = append(touchedBucketSyms[bIdx], symID)
	}

	// Zero-I/O fast path when no files were added/modified/removed and no
	// symbols changed (e.g. deleting paths absent from the base index).
	if len(c.fileShards) == 0 && len(oldAffectedPaths) == 0 && len(touchedBucketSyms) == 0 {
		return s.writeFastForwardManifest(ctx, rootKey, baseManifest, effectivePrefix, c.indexerName, c.indexerVersion)
	}

	casPrefix := strings.TrimSpace(baseManifest.CASPrefix)
	if casPrefix == "" {
		casPrefix = CASPrefixFromRootKey(rootKey)
	}

	deltaFilePaths := make([]string, 0, len(c.fileShards))
	for p := range c.fileShards {
		deltaFilePaths = append(deltaFilePaths, p)
	}
	sort.Strings(deltaFilePaths)

	touchedBucketIDs := make([]int, 0, len(touchedBucketSyms))
	for bIdx := range touchedBucketSyms {
		touchedBucketIDs = append(touchedBucketIDs, bIdx)
	}
	sort.Ints(touchedBucketIDs)

	type bucketUpdate struct {
		key        string
		symDelta   int64
		bytesDelta int64
	}
	var (
		mu             sync.Mutex
		newFileRefs    = make(map[string]CASFileRef, len(deltaFilePaths))
		addedDocBytes  int64
		bucketUpdates  = make(map[int]bucketUpdate, len(touchedBucketIDs))
		totalSymDelta  int64
		totalBktBytesD int64
	)

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(casWriteConcurrency)

	// Encode and write ONLY newly added or modified file doc blobs.
	for _, p := range deltaFilePaths {
		p := p
		docBlob := c.buildCASDocBlob(p)
		prevRef := baseManifest.FileBlobs[p]
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			compressed, err := EncodeCASDocBlob(docBlob)
			if err != nil {
				return fmt.Errorf("codeintel: encode delta CAS file blob %s: %w", p, err)
			}
			docKey := casDocObjectKey(casPrefix, compressed)
			if prevRef.Key != docKey {
				if err := s.putCASObject(gctx, docKey, compressed); err != nil {
					return fmt.Errorf("codeintel: store delta CAS file blob %s: %w", docKey, err)
				}
			}
			ref := CASFileRef{
				Key:        docKey,
				ExportHash: docBlob.ExportHash,
				OccCount:   int32(len(docBlob.Occurrences)),
				SizeBytes:  int64(len(compressed)),
			}
			mu.Lock()
			newFileRefs[p] = ref
			addedDocBytes += int64(len(compressed))
			mu.Unlock()
			return nil
		})
	}

	catalogTouched := make(map[string]*SymbolCatalogEntry)

	// Read, prune, merge, and rewrite ONLY touched symbol buckets.
	for _, bIdx := range touchedBucketIDs {
		bIdx := bIdx
		baseBucketKey, hasBase := baseManifest.SymbolBucketKeys[bIdx]
		if hasBase && baseBucketKey == "" {
			hasBase = false
		}
		symsInBucket := touchedBucketSyms[bIdx]
		deltaSyms := deltaBuckets[bIdx]
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			var (
				bkt            *SymbolBucket
				oldBucketBytes int64
				oldSymCount    int32
			)
			if hasBase {
				var berr error
				bkt, oldBucketBytes, berr = s.getCASSymbolBucketWithSize(gctx, baseBucketKey)
				if berr != nil {
					return fmt.Errorf("codeintel: read base CAS symbol bucket %03d: %w", bIdx, berr)
				}
				oldSymCount = int32(len(bkt.Symbols))
			} else {
				bkt = &SymbolBucket{Symbols: make(map[string]*SymbolRecord, len(deltaSyms))}
			}
			if bkt.Symbols == nil {
				bkt.Symbols = make(map[string]*SymbolRecord, len(deltaSyms))
			}

			localCatalogUpdates := make(map[string]*SymbolCatalogEntry, len(symsInBucket)+len(deltaSyms))
			if hasBase && len(affectedPaths) > 0 {
				for _, symID := range symsInBucket {
					rec, ok := bkt.Symbols[symID]
					if !ok {
						localCatalogUpdates[symID] = nil
						continue
					}
					if localSymbolAffected(symID, affectedPaths) || rec == nil {
						delete(bkt.Symbols, symID)
						localCatalogUpdates[symID] = nil
						continue
					}
					if pruneSymbolRecord(rec, affectedPaths, oldFileRefCounts[symID]) {
						if len(rec.Definitions) == 0 && len(rec.Implementations) == 0 && rec.TotalReferences == 0 {
							delete(bkt.Symbols, symID)
							localCatalogUpdates[symID] = nil
							continue
						}
					}
					if e, ok := catalogEntryFromRecord(bkt.Symbols[symID]); ok {
						eCopy := e
						localCatalogUpdates[symID] = &eCopy
					} else {
						localCatalogUpdates[symID] = nil
					}
				}
			}

			for symID, deltaRec := range deltaSyms {
				merged := mergeSymbolRecord(bkt.Symbols[symID], deltaRec)
				if merged == nil {
					delete(bkt.Symbols, symID)
					localCatalogUpdates[symID] = nil
				} else {
					bkt.Symbols[symID] = merged
					if e, ok := catalogEntryFromRecord(merged); ok {
						eCopy := e
						localCatalogUpdates[symID] = &eCopy
					} else {
						localCatalogUpdates[symID] = nil
					}
				}
			}

			newSymCount := int32(len(bkt.Symbols))
			upd := bucketUpdate{
				symDelta: int64(newSymCount) - int64(oldSymCount),
			}
			if newSymCount == 0 {
				upd.bytesDelta = -oldBucketBytes
			} else {
				compressed, err := EncodeCASSymbolBucket(bkt)
				if err != nil {
					return fmt.Errorf("codeintel: encode delta CAS symbol bucket %03d: %w", bIdx, err)
				}
				newKey := casSymBucketObjectKey(casPrefix, compressed)
				if hasBase && newKey == baseBucketKey {
					upd.key = baseBucketKey
					upd.bytesDelta = 0
				} else {
					if err := s.putCASObject(gctx, newKey, compressed); err != nil {
						return fmt.Errorf("codeintel: store delta CAS symbol bucket %s: %w", newKey, err)
					}
					upd.key = newKey
					upd.bytesDelta = int64(len(compressed)) - oldBucketBytes
				}
			}

			mu.Lock()
			bucketUpdates[bIdx] = upd
			totalSymDelta += upd.symDelta
			totalBktBytesD += upd.bytesDelta
			for symID, entry := range localCatalogUpdates {
				catalogTouched[symID] = entry
			}
			mu.Unlock()
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	// Build thin manifest: untouched FileBlobs and untouched SymbolBucketKeys
	// are copied strictly by key reference.
	var newFileBlobs map[string]CASFileRef
	if totalDocs > 0 {
		newFileBlobs = make(map[string]CASFileRef, totalDocs)
		for p, ref := range baseManifest.FileBlobs {
			if ref.Key == "" {
				continue
			}
			if _, affected := affectedPaths[p]; affected {
				continue
			}
			newFileBlobs[p] = ref
		}
		for p, ref := range newFileRefs {
			newFileBlobs[p] = ref
		}
	}

	var newBucketKeys map[int]string
	for bIdx, bKey := range baseManifest.SymbolBucketKeys {
		if bKey == "" {
			continue
		}
		if _, touched := bucketUpdates[bIdx]; touched {
			continue
		}
		if newBucketKeys == nil {
			newBucketKeys = make(map[int]string, len(baseManifest.SymbolBucketKeys)+len(bucketUpdates))
		}
		newBucketKeys[bIdx] = bKey
	}
	for bIdx, upd := range bucketUpdates {
		if upd.key == "" {
			continue
		}
		if newBucketKeys == nil {
			newBucketKeys = make(map[int]string, len(bucketUpdates))
		}
		newBucketKeys[bIdx] = upd.key
	}

	// Incrementally patch SymbolCatalog in O(changed) when the base index has
	// a CAS CatalogKey. Pre-catalog base manifests leave CatalogKey empty so
	// GetSymbolCatalog builds/caches their sidecar lazily on first search.
	var newCatalogKey string
	if baseManifest.CatalogKey != "" {
		if baseCat, cerr := s.GetSymbolCatalog(ctx, baseRootKey); cerr == nil && baseCat != nil {
			mergedEntries := make([]SymbolCatalogEntry, 0, len(baseCat.Entries)+len(catalogTouched))
			for i := range baseCat.Entries {
				e := baseCat.Entries[i]
				if _, touched := catalogTouched[e.Symbol]; touched {
					continue
				}
				if _, affected := affectedPaths[e.Path]; affected {
					continue
				}
				mergedEntries = append(mergedEntries, e)
			}
			for _, entry := range catalogTouched {
				if entry != nil {
					mergedEntries = append(mergedEntries, *entry)
				}
			}
			if len(mergedEntries) > 0 {
				sortCatalogEntries(mergedEntries)
				compressed, eerr := EncodeCASSymbolCatalog(&SymbolCatalog{Entries: mergedEntries})
				if eerr != nil {
					return nil, fmt.Errorf("codeintel: encode delta CAS symbol catalog: %w", eerr)
				}
				candKey := casCatalogObjectKey(casPrefix, compressed)
				if candKey != baseManifest.CatalogKey {
					if perr := s.putCASObject(ctx, candKey, compressed); perr != nil {
						return nil, fmt.Errorf("codeintel: store delta CAS symbol catalog %s: %w", candKey, perr)
					}
				}
				newCatalogKey = candKey
			}
		}
	}

	newSymbolCount := int64(baseManifest.SymbolCount) + totalSymDelta
	if newSymbolCount < 0 {
		newSymbolCount = 0
	}
	newTotalBytes := baseManifest.TotalBytes - removedDocBytes + addedDocBytes + totalBktBytesD
	if newTotalBytes < 0 {
		newTotalBytes = 0
	}

	manifest := &Manifest{
		Version:          ManifestFormatVersion,
		IndexerName:      c.indexerName,
		IndexerVersion:   c.indexerVersion,
		PathPrefix:       effectivePrefix,
		DocumentCount:    int32(len(newFileBlobs)),
		SymbolCount:      int32(newSymbolCount),
		OccurrenceCount:  int32(newOccurrenceCount),
		BucketCount:      SymbolBucketCount,
		TotalBytes:       newTotalBytes,
		CASPrefix:        casPrefix,
		FileBlobs:        newFileBlobs,
		SymbolBucketKeys: newBucketKeys,
		CatalogKey:       newCatalogKey,
	}
	mn, err := s.putGzipJSON(ctx, manifestObjectKey(rootKey), manifest)
	if err != nil {
		return nil, fmt.Errorf("codeintel: store delta manifest: %w", err)
	}

	return &CompileResult{
		IndexerName:     manifest.IndexerName,
		IndexerVersion:  manifest.IndexerVersion,
		PathPrefix:      manifest.PathPrefix,
		DocumentCount:   manifest.DocumentCount,
		SymbolCount:     manifest.SymbolCount,
		OccurrenceCount: manifest.OccurrenceCount,
		SizeBytes:       manifest.TotalBytes + mn,
	}, nil
}
