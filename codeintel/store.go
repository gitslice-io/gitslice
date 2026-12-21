package codeintel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/codeintel/internal/lru"
	"gitslice.io/gitslice/core/objectstore"
	"golang.org/x/sync/errgroup"
)

// ErrNotFound is returned when a requested manifest or shard object does not exist.
var ErrNotFound = fs.ErrNotExist

// ConditionalPutter is optionally implemented by an objectstore.Store that
// supports atomic put-if-absent deduplication for content-addressed objects.
type ConditionalPutter interface {
	PutIfAbsent(ctx context.Context, key string, r io.Reader) error
}

// ObjectBatchDeleter is optionally implemented by an objectstore.Store that
// supports deleting multiple keys in a single request.
type ObjectBatchDeleter interface {
	DeleteBatch(ctx context.Context, keys []string) error
}

// ShardStoreOption configures optional ShardStore behavior.
type ShardStoreOption func(*ShardStore)

// WithNotFoundMatcher registers an additional predicate identifying backend-specific
// not-found errors (in addition to ErrNotFound / fs.ErrNotExist).
func WithNotFoundMatcher(fn func(error) bool) ShardStoreOption {
	return func(s *ShardStore) {
		if fn != nil {
			s.isNotFoundFn = fn
		}
	}
}

const (
	defaultManifestCacheBytes = 16 << 20 // 16 MiB
	defaultFileCacheBytes     = 32 << 20 // 32 MiB
	defaultBucketCacheBytes   = 32 << 20 // 32 MiB

	casWriteConcurrency = 64
)

// RootObjectKey returns the deterministic ObjectStore prefix for a compiled
// SCIP index.
func RootObjectKey(sliceID, indexID string) string {
	return "codeintel/" + strings.TrimSpace(sliceID) + "/" + strings.TrimSpace(indexID)
}

// CASPrefixFromRootKey derives the shared slice-scoped CAS object prefix from
// a compiled index rootKey. For standard keys ("codeintel/<sliceID>/<indexID>")
// it returns "codeintel/cas/<sliceID>" so multiple commits on the same slice
// deduplicate unchanged doc blobs and symbol buckets automatically.
func CASPrefixFromRootKey(rootKey string) string {
	clean := strings.Trim(strings.TrimSpace(rootKey), "/")
	if clean == "" {
		return "codeintel/cas/default"
	}
	parts := strings.Split(clean, "/")
	if len(parts) >= 3 && parts[0] == "codeintel" && parts[1] != "" && parts[1] != "cas" && parts[1] != ".." {
		return "codeintel/cas/" + parts[1]
	}
	return clean + "/cas"
}

// SymbolBucketIndex maps a canonical symbol string to its hash bucket in
// [0, SymbolBucketCount) using FNV-1a.
func SymbolBucketIndex(symbol string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(symbol))
	return int(h.Sum32() % uint32(SymbolBucketCount))
}

func manifestObjectKey(rootKey string) string {
	return rootKey + "/manifest.json.gz"
}

func casDocObjectKey(casPrefix string, compressed []byte) string {
	sum := sha256.Sum256(compressed)
	hexSum := hex.EncodeToString(sum[:])
	return casPrefix + "/doc/" + hexSum[:2] + "/" + hexSum[2:4] + "/" + hexSum + ".zst"
}

func casSymBucketObjectKey(casPrefix string, compressed []byte) string {
	sum := sha256.Sum256(compressed)
	hexSum := hex.EncodeToString(sum[:])
	return casPrefix + "/sym/" + hexSum[:2] + "/" + hexSum[2:4] + "/" + hexSum + ".zst"
}

func isValidCASObjectKey(casPrefix, key string) bool {
	if key == "" || strings.Contains(key, "..") || strings.HasPrefix(key, "/") {
		return false
	}
	if casPrefix != "" && !strings.HasPrefix(key, casPrefix+"/") {
		return false
	}
	return true
}

func (s *ShardStore) isNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return true
	}
	return s != nil && s.isNotFoundFn != nil && s.isNotFoundFn(err)
}

// ShardStore reads and writes compiled CAS SCIP shards in ObjectStore with an
// idle-safe, byte-budgeted in-memory LRU cache (zero background timers).
type ShardStore struct {
	objects       objectstore.Store
	isNotFoundFn  func(error) bool
	manifestCache *lru.Cache[string, *Manifest]
	fileCache     *lru.Cache[string, *FileShard]
	bucketCache   *lru.Cache[string, *SymbolBucket]
	catalogCache  *lru.Cache[string, *SymbolCatalog]
}

// NewShardStore creates a ShardStore backed by objects with bounded LRU caches.
func NewShardStore(objects objectstore.Store, opts ...ShardStoreOption) *ShardStore {
	s := &ShardStore{
		objects: objects,
		manifestCache: lru.New[string, *Manifest](256,
			lru.WithMaxBytes(defaultManifestCacheBytes, estimateManifestBytes),
		),
		fileCache: lru.New[string, *FileShard](2048,
			lru.WithMaxBytes(defaultFileCacheBytes, estimateFileShardBytes),
		),
		bucketCache: lru.New[string, *SymbolBucket](1024,
			lru.WithMaxBytes(defaultBucketCacheBytes, estimateSymbolBucketBytes),
		),
		catalogCache: lru.New[string, *SymbolCatalog](64,
			lru.WithMaxBytes(defaultCatalogCacheBytes, estimateSymbolCatalogBytes),
		),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func estimateManifestBytes(m *Manifest) int64 {
	if m == nil {
		return 64
	}
	total := int64(256 + len(m.IndexerName) + len(m.IndexerVersion) + len(m.PathPrefix) + len(m.CASPrefix) + len(m.CatalogKey))
	for p, ref := range m.FileBlobs {
		total += int64(len(p) + len(ref.Key) + len(ref.ExportHash) + 64)
	}
	for _, bKey := range m.SymbolBucketKeys {
		total += int64(len(bKey) + 40)
	}
	return total
}

func estimateFileShardBytes(s *FileShard) int64 {
	if s == nil {
		return 64
	}
	return int64(len(s.Path)+len(s.Language)+64) + int64(len(s.Occurrences))*96
}

func estimateSymbolBucketBytes(b *SymbolBucket) int64 {
	if b == nil {
		return 64
	}
	total := int64(64)
	for k, v := range b.Symbols {
		total += int64(len(k) + 128)
		if v != nil {
			total += int64(len(v.DisplayName) + len(v.Kind) + len(v.HoverMarkdown))
			total += int64(len(v.Definitions)+len(v.Implementations)+len(v.References)) * 80
		}
	}
	return total
}

func (s *ShardStore) putCASObject(ctx context.Context, key string, data []byte) error {
	if cp, ok := s.objects.(ConditionalPutter); ok {
		return cp.PutIfAbsent(ctx, key, bytes.NewReader(data))
	}
	return s.objects.Put(ctx, key, bytes.NewReader(data))
}

func (s *ShardStore) readCASObjectBytes(ctx context.Context, key string) ([]byte, error) {
	rc, err := s.objects.Get(ctx, key, 0, 0)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	data, err := io.ReadAll(io.LimitReader(rc, maxCASShardBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxCASShardBytes {
		return nil, fmt.Errorf("%w: CAS object %s exceeds %d bytes", ErrPayloadTooLarge, key, maxCASShardBytes)
	}
	return data, nil
}

func (s *ShardStore) getCASDocBlobWithSize(ctx context.Context, key string) (*CASDocBlob, int64, error) {
	raw, err := s.readCASObjectBytes(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	doc, err := DecodeCASDocBlob(raw)
	if err != nil {
		return nil, 0, fmt.Errorf("codeintel: decode CAS doc %s: %w", key, err)
	}
	return doc, int64(len(raw)), nil
}

func (s *ShardStore) getCASSymbolBucketWithSize(ctx context.Context, key string) (*SymbolBucket, int64, error) {
	raw, err := s.readCASObjectBytes(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	bkt, err := DecodeCASSymbolBucket(raw)
	if err != nil {
		return nil, 0, fmt.Errorf("codeintel: decode CAS symbol bucket %s: %w", key, err)
	}
	return bkt, int64(len(raw)), nil
}

func (s *ShardStore) putGzipJSON(ctx context.Context, key string, v any) (int64, error) {
	encoded, err := encodeGzipJSON(v)
	if err != nil {
		return 0, err
	}
	if err := s.objects.Put(ctx, key, bytes.NewReader(encoded)); err != nil {
		return 0, err
	}
	return int64(len(encoded)), nil
}

func (s *ShardStore) getGzipJSON(ctx context.Context, key string, out any) error {
	rc, err := s.objects.Get(ctx, key, 0, 0)
	if err != nil {
		return err
	}
	defer rc.Close()
	return decodeGzipJSON(rc, maxManifestBytes, out)
}

// CompileAndStoreSCIP stream-decodes raw or gzip-compressed SCIP bytes directly
// into content-addressed Zstd per-file doc blobs, 256 sharded inverted symbol
// buckets, and a thin manifest under rootKey in ObjectStore without
// materializing the full decompressed SCIP protobuf or out-of-slice documents
// in RAM.
func (s *ShardStore) CompileAndStoreSCIP(ctx context.Context, rootKey string, scipData []byte, opts CompileOptions) (*CompileResult, error) {
	if s == nil || s.objects == nil {
		return nil, errors.New("codeintel: object store is not configured")
	}
	c := newSCIPCompiler(opts, true)
	if err := streamSCIPIntoCompiler(ctx, scipData, c); err != nil {
		return nil, err
	}
	return s.storeCompiled(ctx, rootKey, c)
}

// CompileAndStore compiles a parsed SCIPIndex directly into content-addressed
// Zstd binary shards and a manifest under rootKey.
func (s *ShardStore) CompileAndStore(ctx context.Context, rootKey string, idx *SCIPIndex, opts CompileOptions) (*CompileResult, error) {
	if s == nil || s.objects == nil {
		return nil, errors.New("codeintel: object store is not configured")
	}
	if idx == nil {
		return nil, fmt.Errorf("%w: nil SCIP index", ErrInvalidSCIP)
	}
	c := newSCIPCompiler(opts, true)
	c.applyMetadata(idx.Metadata)
	for _, extSym := range idx.ExternalSymbols {
		c.addExternalSymbol(extSym)
	}
	for _, doc := range idx.Documents {
		if err := c.addDocument(doc); err != nil {
			return nil, err
		}
	}
	return s.storeCompiled(ctx, rootKey, c)
}

func (s *ShardStore) storeCompiled(ctx context.Context, rootKey string, c *scipCompiler) (*CompileResult, error) {
	c.wireImplementations()
	c.propagateImplTargetsToFiles()

	buckets := make([]*SymbolBucket, SymbolBucketCount)
	for i := 0; i < SymbolBucketCount; i++ {
		buckets[i] = &SymbolBucket{Symbols: make(map[string]*SymbolRecord)}
	}
	var symbolCount int32
	for symID, rec := range c.symMeta {
		if isEmptySymbolRecord(rec) {
			continue
		}
		finalizeSymbolRecord(rec)
		buckets[SymbolBucketIndex(symID)].Symbols[symID] = rec
		symbolCount++
	}

	casPrefix := CASPrefixFromRootKey(rootKey)
	filePaths := make([]string, 0, len(c.fileShards))
	for p := range c.fileShards {
		filePaths = append(filePaths, p)
	}
	sort.Strings(filePaths)

	var (
		mu             sync.Mutex
		fileBlobs      map[string]CASFileRef
		bucketKeys     map[int]string
		totalBlobBytes int64
	)
	if len(filePaths) > 0 {
		fileBlobs = make(map[string]CASFileRef, len(filePaths))
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(casWriteConcurrency)

	for _, p := range filePaths {
		p := p
		docBlob := c.buildCASDocBlob(p)
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			compressed, err := EncodeCASDocBlob(docBlob)
			if err != nil {
				return fmt.Errorf("codeintel: encode CAS file blob %s: %w", p, err)
			}
			key := casDocObjectKey(casPrefix, compressed)
			if err := s.putCASObject(gctx, key, compressed); err != nil {
				return fmt.Errorf("codeintel: store CAS file blob %s: %w", key, err)
			}
			mu.Lock()
			fileBlobs[p] = CASFileRef{
				Key:        key,
				ExportHash: docBlob.ExportHash,
				OccCount:   int32(len(docBlob.Occurrences)),
				SizeBytes:  int64(len(compressed)),
			}
			totalBlobBytes += int64(len(compressed))
			mu.Unlock()
			return nil
		})
	}

	for i, bkt := range buckets {
		if len(bkt.Symbols) == 0 {
			continue
		}
		i := i
		bkt := bkt
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			compressed, err := EncodeCASSymbolBucket(bkt)
			if err != nil {
				return fmt.Errorf("codeintel: encode CAS symbol bucket %03d: %w", i, err)
			}
			key := casSymBucketObjectKey(casPrefix, compressed)
			if err := s.putCASObject(gctx, key, compressed); err != nil {
				return fmt.Errorf("codeintel: store CAS symbol bucket %s: %w", key, err)
			}
			mu.Lock()
			if bucketKeys == nil {
				bucketKeys = make(map[int]string)
			}
			bucketKeys[i] = key
			totalBlobBytes += int64(len(compressed))
			mu.Unlock()
			return nil
		})
	}

	var (
		catalogKey   string
		catalogBytes int64
	)
	if symbolCount > 0 {
		catalog := BuildSymbolCatalog(buckets)
		if len(catalog.Entries) > 0 {
			g.Go(func() error {
				if err := gctx.Err(); err != nil {
					return err
				}
				compressed, err := EncodeCASSymbolCatalog(catalog)
				if err != nil {
					return fmt.Errorf("codeintel: encode CAS symbol catalog: %w", err)
				}
				key := casCatalogObjectKey(casPrefix, compressed)
				if err := s.putCASObject(gctx, key, compressed); err != nil {
					return fmt.Errorf("codeintel: store CAS symbol catalog %s: %w", key, err)
				}
				mu.Lock()
				catalogKey = key
				catalogBytes = int64(len(compressed))
				mu.Unlock()
				return nil
			})
		}
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	manifest := &Manifest{
		Version:          ManifestFormatVersion,
		IndexerName:      c.indexerName,
		IndexerVersion:   c.indexerVersion,
		PathPrefix:       NormalizeManifestPathPrefix(c.opts.PathPrefix),
		DocumentCount:    int32(len(filePaths)),
		SymbolCount:      symbolCount,
		OccurrenceCount:  int32(c.totalOccurrences),
		BucketCount:      SymbolBucketCount,
		TotalBytes:       totalBlobBytes + catalogBytes,
		CASPrefix:        casPrefix,
		FileBlobs:        fileBlobs,
		SymbolBucketKeys: bucketKeys,
		CatalogKey:       catalogKey,
	}
	mn, err := s.putGzipJSON(ctx, manifestObjectKey(rootKey), manifest)
	if err != nil {
		return nil, fmt.Errorf("codeintel: store manifest: %w", err)
	}

	return &CompileResult{
		IndexerName:     c.indexerName,
		IndexerVersion:  c.indexerVersion,
		PathPrefix:      manifest.PathPrefix,
		DocumentCount:   manifest.DocumentCount,
		SymbolCount:     symbolCount,
		OccurrenceCount: manifest.OccurrenceCount,
		SizeBytes:       manifest.TotalBytes + mn,
	}, nil
}

// GetManifest reads and caches the manifest for rootKey.
func (s *ShardStore) GetManifest(ctx context.Context, rootKey string) (*Manifest, error) {
	if s == nil || s.objects == nil {
		return nil, ErrNotFound
	}
	key := manifestObjectKey(rootKey)
	return s.manifestCache.GetOrLoad(ctx, key, key, func(loadCtx context.Context) (*Manifest, time.Time, bool, error) {
		var m Manifest
		if err := s.getGzipJSON(loadCtx, key, &m); err != nil {
			return nil, time.Time{}, false, err
		}
		return &m, time.Time{}, true, nil
	})
}

// HasFile reports whether rootKey contains occurrence data for canonicalPath
// in O(1) from the LRU-cached manifest. Missing or unsupported legacy manifests
// return (false, nil) so callers gracefully fall back to heuristic resolution.
func (s *ShardStore) HasFile(ctx context.Context, rootKey, canonicalPath string) (bool, error) {
	if s == nil || s.objects == nil || strings.TrimSpace(rootKey) == "" || strings.TrimSpace(canonicalPath) == "" {
		return false, nil
	}
	manifest, err := s.GetManifest(ctx, rootKey)
	if err != nil {
		if s.isNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if !manifest.IsSupported() {
		return false, nil
	}
	return manifest.HasFilePath(canonicalPath), nil
}

// GetFileShard reads and caches the occurrence shard for canonicalPath under
// rootKey. Entries are keyed in fileCache by their content-addressed blob key
// so unchanged files remain cache-warm across commit upgrades. Missing files or
// unsupported legacy manifests return (nil, nil).
func (s *ShardStore) GetFileShard(ctx context.Context, rootKey, canonicalPath string) (*FileShard, error) {
	if s == nil || s.objects == nil || strings.TrimSpace(rootKey) == "" || strings.TrimSpace(canonicalPath) == "" {
		return nil, nil
	}
	manifest, err := s.GetManifest(ctx, rootKey)
	if err != nil {
		if s.isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !manifest.IsSupported() {
		return nil, nil
	}
	ref, ok := manifest.FileBlobs[canonicalPath]
	if !ok || ref.Key == "" {
		return nil, nil
	}
	if !isValidCASObjectKey(manifest.CASPrefix, ref.Key) {
		return nil, fmt.Errorf("%w: invalid CAS doc key %q", ErrInvalidSCIP, ref.Key)
	}
	shard, err := s.fileCache.GetOrLoad(ctx, ref.Key, ref.Key, func(loadCtx context.Context) (*FileShard, time.Time, bool, error) {
		doc, _, derr := s.getCASDocBlobWithSize(loadCtx, ref.Key)
		if derr != nil {
			if s.isNotFound(derr) {
				return &FileShard{Path: canonicalPath}, time.Time{}, true, nil
			}
			return nil, time.Time{}, false, derr
		}
		fsShard := doc.ToFileShard()
		if fsShard.Path == "" {
			fsShard.Path = canonicalPath
		}
		return fsShard, time.Time{}, true, nil
	})
	if err != nil {
		return nil, err
	}
	if shard == nil || len(shard.Occurrences) == 0 {
		return nil, nil
	}
	return shard, nil
}

// GetSymbolBucket reads and caches hash bucket [0, SymbolBucketCount) under
// rootKey. Entries are keyed in bucketCache by their content-addressed blob key
// so untouched symbol buckets remain cache-warm across commit upgrades. Missing
// buckets or unsupported legacy manifests return (nil, nil).
func (s *ShardStore) GetSymbolBucket(ctx context.Context, rootKey string, bucket int) (*SymbolBucket, error) {
	if s == nil || s.objects == nil || strings.TrimSpace(rootKey) == "" || bucket < 0 || bucket >= SymbolBucketCount {
		return nil, nil
	}
	manifest, err := s.GetManifest(ctx, rootKey)
	if err != nil {
		if s.isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !manifest.IsSupported() {
		return nil, nil
	}
	bKey, ok := manifest.SymbolBucketKeys[bucket]
	if !ok || bKey == "" {
		return nil, nil
	}
	if !isValidCASObjectKey(manifest.CASPrefix, bKey) {
		return nil, fmt.Errorf("%w: invalid CAS symbol bucket key %q", ErrInvalidSCIP, bKey)
	}
	bkt, err := s.bucketCache.GetOrLoad(ctx, bKey, bKey, func(loadCtx context.Context) (*SymbolBucket, time.Time, bool, error) {
		sb, _, berr := s.getCASSymbolBucketWithSize(loadCtx, bKey)
		if berr != nil {
			if s.isNotFound(berr) {
				return &SymbolBucket{}, time.Time{}, true, nil
			}
			return nil, time.Time{}, false, berr
		}
		return sb, time.Time{}, true, nil
	})
	if err != nil {
		return nil, err
	}
	if bkt == nil || len(bkt.Symbols) == 0 {
		return nil, nil
	}
	return bkt, nil
}

// GetSymbol reads and caches the symbol bucket for symbol under rootKey and
// returns its SymbolRecord (or nil if absent or unsupported).
func (s *ShardStore) GetSymbol(ctx context.Context, rootKey, symbol string) (*SymbolRecord, error) {
	if s == nil || s.objects == nil || strings.TrimSpace(symbol) == "" {
		return nil, nil
	}
	bkt, err := s.GetSymbolBucket(ctx, rootKey, SymbolBucketIndex(symbol))
	if err != nil || bkt == nil || bkt.Symbols == nil {
		return nil, err
	}
	return bkt.Symbols[symbol], nil
}

// DeleteIndex removes the manifest at rootKey from ObjectStore (ignoring
// not-found errors) and evicts it from manifestCache. Shared CAS doc and symbol
// bucket blobs are intentionally preserved; use CollectReferencedCASKeys +
// DeleteUnreferencedCASKeys for reference-safe CAS garbage collection.
func (s *ShardStore) DeleteIndex(ctx context.Context, rootKey string) error {
	if s == nil || s.objects == nil {
		return nil
	}
	rootKey = strings.TrimRight(strings.TrimSpace(rootKey), "/")
	if rootKey == "" {
		return nil
	}
	manifestKey := manifestObjectKey(rootKey)
	s.manifestCache.Delete(manifestKey)
	sidecarKey := catalogSidecarKey(rootKey)
	s.catalogCache.Delete(sidecarKey)
	if err := s.objects.Delete(ctx, sidecarKey); err != nil && !s.isNotFound(err) {
		return fmt.Errorf("codeintel: delete %s: %w", sidecarKey, err)
	}
	if err := s.objects.Delete(ctx, manifestKey); err != nil && !s.isNotFound(err) {
		return fmt.Errorf("codeintel: delete %s: %w", manifestKey, err)
	}
	return nil
}

// CollectReferencedCASKeys inspects all active manifests at rootKeys and
// returns the set of CAS doc, symbol bucket, and catalog object keys still referenced.
// Missing or unsupported manifests are skipped cleanly.
func (s *ShardStore) CollectReferencedCASKeys(ctx context.Context, rootKeys []string) (map[string]struct{}, error) {
	refs := make(map[string]struct{})
	if s == nil || s.objects == nil || len(rootKeys) == 0 {
		return refs, nil
	}
	for _, rk := range rootKeys {
		rk = strings.TrimRight(strings.TrimSpace(rk), "/")
		if rk == "" {
			continue
		}
		manifest, err := s.GetManifest(ctx, rk)
		if err != nil {
			if s.isNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("codeintel: load manifest %s: %w", rk, err)
		}
		if !manifest.IsSupported() {
			continue
		}
		for _, ref := range manifest.FileBlobs {
			if ref.Key != "" {
				refs[ref.Key] = struct{}{}
			}
		}
		for _, bKey := range manifest.SymbolBucketKeys {
			if bKey != "" {
				refs[bKey] = struct{}{}
			}
		}
		if manifest.CatalogKey != "" {
			refs[manifest.CatalogKey] = struct{}{}
		}
	}
	return refs, nil
}

// DeleteUnreferencedCASKeys safely removes a retired index at deletedRootKey:
// it reads the manifest first, deletes ONLY the CAS doc, symbol bucket, and
// catalog keys absent from keepCASKeys, evicts them from local LRU caches, and
// finally deletes any sidecar catalog and the manifest itself.
func (s *ShardStore) DeleteUnreferencedCASKeys(ctx context.Context, deletedRootKey string, keepCASKeys map[string]struct{}) error {
	if s == nil || s.objects == nil {
		return nil
	}
	deletedRootKey = strings.TrimRight(strings.TrimSpace(deletedRootKey), "/")
	if deletedRootKey == "" {
		return nil
	}

	manifestKey := manifestObjectKey(deletedRootKey)
	manifest, err := s.GetManifest(ctx, deletedRootKey)
	if err != nil {
		s.manifestCache.Delete(manifestKey)
		if s.isNotFound(err) {
			return nil
		}
		return fmt.Errorf("codeintel: read manifest %s before GC: %w", deletedRootKey, err)
	}
	if !manifest.IsSupported() {
		return s.DeleteIndex(ctx, deletedRootKey)
	}

	seen := make(map[string]struct{})
	toDelete := make([]string, 0, len(manifest.FileBlobs)+len(manifest.SymbolBucketKeys)+1)
	addCandidate := func(key string) {
		if !isValidCASObjectKey(manifest.CASPrefix, key) {
			return
		}
		if _, keep := keepCASKeys[key]; keep {
			return
		}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		toDelete = append(toDelete, key)
	}
	for _, ref := range manifest.FileBlobs {
		addCandidate(ref.Key)
	}
	for _, bKey := range manifest.SymbolBucketKeys {
		addCandidate(bKey)
	}
	if manifest.CatalogKey != "" {
		addCandidate(manifest.CatalogKey)
	}

	var errs []error
	if len(toDelete) > 0 {
		for _, key := range toDelete {
			s.fileCache.Delete(key)
			s.bucketCache.Delete(key)
			s.catalogCache.Delete(key)
		}
		if batchDeleter, ok := s.objects.(ObjectBatchDeleter); ok {
			const chunkSize = 1000
			for start := 0; start < len(toDelete); start += chunkSize {
				end := min(start+chunkSize, len(toDelete))
				if derr := batchDeleter.DeleteBatch(ctx, toDelete[start:end]); derr != nil {
					errs = append(errs, fmt.Errorf("codeintel: batch delete CAS keys for %s: %w", deletedRootKey, derr))
				}
			}
		} else {
			for _, key := range toDelete {
				if derr := s.objects.Delete(ctx, key); derr != nil && !s.isNotFound(derr) {
					errs = append(errs, fmt.Errorf("codeintel: delete CAS key %s: %w", key, derr))
				}
			}
		}
	}

	sidecarKey := catalogSidecarKey(deletedRootKey)
	s.catalogCache.Delete(sidecarKey)
	if derr := s.objects.Delete(ctx, sidecarKey); derr != nil && !s.isNotFound(derr) {
		errs = append(errs, fmt.Errorf("codeintel: delete sidecar catalog %s: %w", sidecarKey, derr))
	}
	s.manifestCache.Delete(manifestKey)
	if derr := s.objects.Delete(ctx, manifestKey); derr != nil && !s.isNotFound(derr) {
		errs = append(errs, fmt.Errorf("codeintel: delete manifest %s: %w", manifestKey, derr))
	}
	return errors.Join(errs...)
}
