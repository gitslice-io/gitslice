package codeintel

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/paths"
	"gitslice.io/gitslice/server/internal/lru"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
)

const (
	// SymbolBucketCount is the fixed number of FNV-1a hash buckets for the
	// inverted symbol index.
	SymbolBucketCount = 64
	// MaxStoredReferencesPerSymbol caps stored references per symbol bucket so
	// ubiquitous symbols (e.g. error, context.Context) stay compact while
	// TotalReferences records the exact count.
	MaxStoredReferencesPerSymbol = 500
	// MaxStoredDefsPerSymbol caps stored definitions/implementations per symbol.
	MaxStoredDefsPerSymbol = 128

	defaultManifestCacheBytes = 4 << 20  // 4 MiB
	defaultFileCacheBytes     = 32 << 20 // 32 MiB
	defaultBucketCacheBytes   = 32 << 20 // 32 MiB
)

// Manifest summarizes a compiled SCIP index stored under a root ObjectStore key.
type Manifest struct {
	Version         int    `json:"v"`
	IndexerName     string `json:"indexer_name,omitempty"`
	IndexerVersion  string `json:"indexer_version,omitempty"`
	DocumentCount   int32  `json:"document_count"`
	SymbolCount     int32  `json:"symbol_count"`
	OccurrenceCount int32  `json:"occurrence_count"`
	BucketCount     int    `json:"bucket_count"`
	TotalBytes      int64  `json:"total_bytes"`
}

// FileOccurrence is a single compact clickable symbol span inside a file shard.
type FileOccurrence struct {
	StartLine   int32  `json:"sl"`
	StartCol    int32  `json:"sc"`
	EndLine     int32  `json:"el"`
	EndCol      int32  `json:"ec"`
	Symbol      string `json:"sym"`
	SymbolRoles int32  `json:"roles,omitempty"`
	OverrideDoc string `json:"doc,omitempty"`
}

// IsDefinition reports whether this occurrence defines its symbol.
func (o FileOccurrence) IsDefinition() bool {
	return o.SymbolRoles&RoleDefinition != 0
}

// FileShard stores all sorted occurrences for a single canonical file path.
type FileShard struct {
	Path        string           `json:"path"`
	Language    string           `json:"lang,omitempty"`
	Occurrences []FileOccurrence `json:"occ"`
}

// SymbolLocation identifies a single definition, implementation, or reference
// site in a compiled symbol bucket.
type SymbolLocation struct {
	Path            string `json:"p"`
	StartLine       int32  `json:"sl"`
	StartCol        int32  `json:"sc"`
	EndLine         int32  `json:"el"`
	EndCol          int32  `json:"ec"`
	EnclosingSymbol string `json:"enc,omitempty"`
}

// SymbolRecord holds resolved metadata and locations for one canonical symbol.
type SymbolRecord struct {
	Symbol          string           `json:"sym"`
	DisplayName     string           `json:"dn,omitempty"`
	Kind            string           `json:"kind,omitempty"`
	HoverMarkdown   string           `json:"hover,omitempty"`
	EnclosingSymbol string           `json:"enc,omitempty"`
	Definitions     []SymbolLocation `json:"defs,omitempty"`
	Implementations []SymbolLocation `json:"impls,omitempty"`
	References      []SymbolLocation `json:"refs,omitempty"`
	TotalReferences int32            `json:"total_refs,omitempty"`
}

// SymbolBucket is one of 64 hash-partitioned inverted symbol index shards.
type SymbolBucket struct {
	Symbols map[string]*SymbolRecord `json:"symbols"`
}

// CompileOptions configures path normalization and slice boundary filtering
// when compiling a SCIP index into ObjectStore shards.
type CompileOptions struct {
	SliceIncludedPaths []string
	PathPrefix         string
	IndexerName        string
	IndexerVersion     string
	// AllowPath optionally provides exact slice inclusion checks (taking into
	// account both included and excluded paths). When nil, SliceIncludedPaths
	// prefix matching is used.
	AllowPath func(canonicalPath string) bool
}

// CompileResult returns summary statistics for a compiled and uploaded index.
type CompileResult struct {
	IndexerName     string
	IndexerVersion  string
	DocumentCount   int32
	SymbolCount     int32
	OccurrenceCount int32
	SizeBytes       int64
}

// RootObjectKey returns the deterministic ObjectStore prefix for a compiled
// SCIP index.
func RootObjectKey(sliceID, indexID string) string {
	return "codeintel/" + strings.TrimSpace(sliceID) + "/" + strings.TrimSpace(indexID)
}

func manifestObjectKey(rootKey string) string {
	return rootKey + "/manifest.json.gz"
}

func fileShardObjectKey(rootKey, canonicalPath string) string {
	sum := sha256.Sum256([]byte(canonicalPath))
	return rootKey + "/files/" + hex.EncodeToString(sum[:]) + ".json.gz"
}

func symbolBucketObjectKey(rootKey string, bucket int) string {
	return fmt.Sprintf("%s/symbols/%02d.json.gz", rootKey, bucket)
}

// SymbolBucketIndex maps a canonical symbol string to its bucket [0, 64).
func SymbolBucketIndex(symbol string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(symbol))
	return int(h.Sum32() % SymbolBucketCount)
}

// NormalizeDocumentPath resolves a SCIP document's relative_path against
// pathPrefix and sliceIncludedPaths into a canonical Gitslice path, rejecting
// traversal segments and paths outside the slice boundary.
func NormalizeDocumentPath(relPath string, opts CompileOptions) (string, bool) {
	rel := strings.ReplaceAll(strings.TrimSpace(relPath), "\\", "/")
	rel = strings.TrimPrefix(rel, "./")
	if rel == "" {
		return "", false
	}
	// Reject path traversal segments explicitly before cleaning.
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", false
		}
	}

	allow := opts.AllowPath
	if allow == nil {
		allow = func(canonical string) bool {
			return pathMatchesIncluded(canonical, opts.SliceIncludedPaths)
		}
	}

	var candidates []string
	prefix := strings.TrimSpace(opts.PathPrefix)
	if prefix != "" {
		prefix = strings.ReplaceAll(prefix, "\\", "/")
		if strings.HasPrefix(prefix, "/") {
			if p, err := paths.Canonical(path.Join(prefix, rel)); err == nil {
				candidates = append(candidates, p)
			}
		} else {
			prefix = strings.Trim(prefix, "/")
			for _, inc := range opts.SliceIncludedPaths {
				base := strings.TrimSuffix(inc, "/")
				if p, err := paths.Canonical(path.Join(base, prefix, rel)); err == nil {
					candidates = append(candidates, p)
				}
			}
			if len(opts.SliceIncludedPaths) == 0 {
				if p, err := paths.Canonical("/" + path.Join(prefix, rel)); err == nil {
					candidates = append(candidates, p)
				}
			}
		}
	} else {
		// Try interpreting rel directly as root-relative first if it already
		// begins with one of the slice's included roots (e.g. "gitslice/src/foo.go").
		direct := "/" + strings.TrimPrefix(rel, "/")
		if p, err := paths.Canonical(direct); err == nil {
			candidates = append(candidates, p)
		}
		// Then try joining under each included path (e.g. "/gitslice/src" + "server/foo.go").
		for _, inc := range opts.SliceIncludedPaths {
			base := strings.TrimSuffix(inc, "/")
			if base == "" {
				continue
			}
			if p, err := paths.Canonical(path.Join(base, strings.TrimPrefix(rel, "/"))); err == nil {
				candidates = append(candidates, p)
			}
		}
	}

	for _, cand := range candidates {
		if cand != "" && cand != "/" && allow(cand) {
			return cand, true
		}
	}
	return "", false
}

func pathMatchesIncluded(canonical string, included []string) bool {
	if len(included) == 0 {
		return true
	}
	for _, inc := range included {
		inc = strings.TrimSpace(inc)
		if inc == "" {
			continue
		}
		if inc == "/" {
			return true
		}
		cleanInc := strings.TrimSuffix(inc, "/")
		if canonical == cleanInc || strings.HasPrefix(canonical, cleanInc+"/") {
			return true
		}
	}
	return false
}

// namespaceSymbol scopes SCIP local symbols ("local N") to their document path
// so local variables never collide across files.
func namespaceSymbol(canonicalPath, rawSymbol string) string {
	s := strings.TrimSpace(rawSymbol)
	if strings.HasPrefix(s, "local ") {
		return "local:" + canonicalPath + ":" + strings.TrimPrefix(s, "local ")
	}
	return s
}

// ShardStore reads and writes compiled SCIP shards in ObjectStore with an
// idle-safe, byte-budgeted in-memory LRU cache (zero background timers).
type ShardStore struct {
	objects       objectstore.Store
	manifestCache *lru.Cache[string, *Manifest]
	fileCache     *lru.Cache[string, *FileShard]
	bucketCache   *lru.Cache[string, *SymbolBucket]
}

// NewShardStore creates a ShardStore backed by objects with bounded LRU caches.
func NewShardStore(objects objectstore.Store) *ShardStore {
	return &ShardStore{
		objects: objects,
		manifestCache: lru.New[string, *Manifest](256,
			lru.WithMaxBytes(defaultManifestCacheBytes, func(m *Manifest) int64 {
				return 512
			}),
		),
		fileCache: lru.New[string, *FileShard](2048,
			lru.WithMaxBytes(defaultFileCacheBytes, estimateFileShardBytes),
		),
		bucketCache: lru.New[string, *SymbolBucket](256,
			lru.WithMaxBytes(defaultBucketCacheBytes, estimateSymbolBucketBytes),
		),
	}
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

// CompileAndStore compiles idx into per-file occurrence shards, 64 sharded
// inverted symbol buckets, and a manifest under rootKey in ObjectStore.
func (s *ShardStore) CompileAndStore(ctx context.Context, rootKey string, idx *SCIPIndex, opts CompileOptions) (*CompileResult, error) {
	if s == nil || s.objects == nil {
		return nil, errors.New("codeintel: object store is not configured")
	}
	if idx == nil {
		return nil, fmt.Errorf("%w: nil SCIP index", ErrInvalidSCIP)
	}

	indexerName := strings.TrimSpace(opts.IndexerName)
	if indexerName == "" {
		indexerName = strings.TrimSpace(idx.Metadata.ToolName)
	}
	indexerVersion := strings.TrimSpace(opts.IndexerVersion)
	if indexerVersion == "" {
		indexerVersion = strings.TrimSpace(idx.Metadata.ToolVersion)
	}

	// Collect symbol metadata across external symbols and documents.
	symMeta := make(map[string]*SymbolRecord, 1024)
	// Map target interface symbol -> list of implementing symbol IDs.
	implLinks := make(map[string][]string)

	ensureSym := func(symID string) *SymbolRecord {
		rec, ok := symMeta[symID]
		if !ok {
			rec = &SymbolRecord{Symbol: symID}
			symMeta[symID] = rec
		}
		return rec
	}

	applySymInfo := func(symID string, info SCIPSymbolInfo, docLang string) {
		rec := ensureSym(symID)
		if dn := strings.TrimSpace(info.DisplayName); dn != "" && rec.DisplayName == "" {
			rec.DisplayName = dn
		}
		if k := SCIPKindName(info.Kind, symID); k != "" && (rec.Kind == "" || rec.Kind == "symbol") {
			rec.Kind = k
		}
		if md := FormatSCIPHoverMarkdown(info, docLang); md != "" && rec.HoverMarkdown == "" {
			rec.HoverMarkdown = md
		}
		if enc := strings.TrimSpace(info.EnclosingSymbol); enc != "" && rec.EnclosingSymbol == "" {
			rec.EnclosingSymbol = enc
		}
		for _, rel := range info.Relationships {
			if rel.IsImplementation && strings.TrimSpace(rel.Symbol) != "" {
				implLinks[rel.Symbol] = append(implLinks[rel.Symbol], symID)
			}
		}
	}

	for _, extSym := range idx.ExternalSymbols {
		if strings.TrimSpace(extSym.Symbol) == "" {
			continue
		}
		applySymInfo(extSym.Symbol, extSym, "")
	}

	// Merge documents that normalize to the same canonical path (some indexers
	// emit multiple document entries per file).
	fileShards := make(map[string]*FileShard, len(idx.Documents))
	var totalOccurrences int32

	for _, doc := range idx.Documents {
		canonicalPath, ok := NormalizeDocumentPath(doc.RelativePath, opts)
		if !ok {
			// Strip documents outside the slice's included_paths!
			continue
		}
		fs, exists := fileShards[canonicalPath]
		if !exists {
			fs = &FileShard{
				Path:     canonicalPath,
				Language: doc.Language,
			}
			fileShards[canonicalPath] = fs
		}

		for _, info := range doc.Symbols {
			if strings.TrimSpace(info.Symbol) == "" {
				continue
			}
			ns := namespaceSymbol(canonicalPath, info.Symbol)
			applySymInfo(ns, info, doc.Language)
		}

		for _, occ := range doc.Occurrences {
			ns := namespaceSymbol(canonicalPath, occ.Symbol)
			overrideDoc := ""
			if len(occ.OverrideDocumentation) > 0 {
				overrideDoc = strings.TrimSpace(strings.Join(occ.OverrideDocumentation, "\n\n"))
			}
			fo := FileOccurrence{
				StartLine:   occ.StartLine,
				StartCol:    occ.StartCol,
				EndLine:     occ.EndLine,
				EndCol:      occ.EndCol,
				Symbol:      ns,
				SymbolRoles: occ.SymbolRoles,
				OverrideDoc: overrideDoc,
			}
			fs.Occurrences = append(fs.Occurrences, fo)
			totalOccurrences++

			rec := ensureSym(ns)
			loc := SymbolLocation{
				Path:            canonicalPath,
				StartLine:       occ.StartLine,
				StartCol:        occ.StartCol,
				EndLine:         occ.EndLine,
				EndCol:          occ.EndCol,
				EnclosingSymbol: rec.EnclosingSymbol,
			}
			if fo.IsDefinition() {
				if len(rec.Definitions) < MaxStoredDefsPerSymbol {
					rec.Definitions = append(rec.Definitions, loc)
				}
			} else {
				rec.TotalReferences++
				if len(rec.References) < MaxStoredReferencesPerSymbol {
					rec.References = append(rec.References, loc)
				}
			}
		}
	}

	// Wire implementation relationships: if concrete symbol C implements
	// interface symbol I, add C's definitions to I.Implementations.
	for ifaceSym, implSyms := range implLinks {
		ifaceRec := ensureSym(ifaceSym)
		seen := make(map[string]struct{}, len(ifaceRec.Implementations))
		for _, implSym := range implSyms {
			implRec := symMeta[implSym]
			if implRec == nil {
				continue
			}
			for _, defLoc := range implRec.Definitions {
				key := fmt.Sprintf("%s:%d:%d", defLoc.Path, defLoc.StartLine, defLoc.StartCol)
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
				if len(ifaceRec.Implementations) < MaxStoredDefsPerSymbol {
					ifaceRec.Implementations = append(ifaceRec.Implementations, defLoc)
				}
			}
		}
	}

	// Finalize display names/kinds and partition symbols into 64 hash buckets.
	buckets := make([]*SymbolBucket, SymbolBucketCount)
	for i := 0; i < SymbolBucketCount; i++ {
		buckets[i] = &SymbolBucket{Symbols: make(map[string]*SymbolRecord)}
	}
	var symbolCount int32
	for symID, rec := range symMeta {
		if len(rec.Definitions) == 0 && len(rec.Implementations) == 0 && rec.TotalReferences == 0 && rec.HoverMarkdown == "" {
			continue
		}
		rec.DisplayName = SCIPDisplayName(rec.DisplayName, symID)
		if rec.Kind == "" {
			rec.Kind = SCIPKindName(0, symID)
		}
		sortSymbolLocations(rec.Definitions)
		sortSymbolLocations(rec.Implementations)
		sortSymbolLocations(rec.References)
		bIdx := SymbolBucketIndex(symID)
		buckets[bIdx].Symbols[symID] = rec
		symbolCount++
	}

	var totalBytes atomic.Int64

	// Write per-file occurrence shards (sorted for O(log N) lookup) and non-empty
	// symbol buckets concurrently with bounded parallelism so large multi-module
	// SCIP indexes ingest in a few seconds instead of tens of seconds.
	filePaths := make([]string, 0, len(fileShards))
	for p := range fileShards {
		filePaths = append(filePaths, p)
	}
	sort.Strings(filePaths)

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(16)

	for _, p := range filePaths {
		p := p
		fs := fileShards[p]
		sortFileOccurrences(fs.Occurrences)
		g.Go(func() error {
			n, err := s.putGzipJSON(gctx, fileShardObjectKey(rootKey, p), fs)
			if err != nil {
				return fmt.Errorf("codeintel: store file shard %s: %w", p, err)
			}
			totalBytes.Add(n)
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
			n, err := s.putGzipJSON(gctx, symbolBucketObjectKey(rootKey, i), bkt)
			if err != nil {
				return fmt.Errorf("codeintel: store symbol bucket %02d: %w", i, err)
			}
			totalBytes.Add(n)
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	manifest := &Manifest{
		Version:         1,
		IndexerName:     indexerName,
		IndexerVersion:  indexerVersion,
		DocumentCount:   int32(len(fileShards)),
		SymbolCount:     symbolCount,
		OccurrenceCount: totalOccurrences,
		BucketCount:     SymbolBucketCount,
		TotalBytes:      totalBytes.Load(),
	}
	mn, err := s.putGzipJSON(ctx, manifestObjectKey(rootKey), manifest)
	if err != nil {
		return nil, fmt.Errorf("codeintel: store manifest: %w", err)
	}
	finalBytes := totalBytes.Add(mn)

	return &CompileResult{
		IndexerName:     indexerName,
		IndexerVersion:  indexerVersion,
		DocumentCount:   int32(len(fileShards)),
		SymbolCount:     symbolCount,
		OccurrenceCount: totalOccurrences,
		SizeBytes:       finalBytes,
	}, nil
}

func isObjectNotFound(err error) bool {
	return errors.Is(err, storage.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

// GetManifest reads and caches the manifest for rootKey.
func (s *ShardStore) GetManifest(ctx context.Context, rootKey string) (*Manifest, error) {
	if s == nil || s.objects == nil {
		return nil, storage.ErrNotFound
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

// GetFileShard reads and caches the occurrence shard for canonicalPath under
// rootKey. Returns (nil, nil) if the file is not present in this index.
func (s *ShardStore) GetFileShard(ctx context.Context, rootKey, canonicalPath string) (*FileShard, error) {
	if s == nil || s.objects == nil {
		return nil, nil
	}
	key := fileShardObjectKey(rootKey, canonicalPath)
	shard, err := s.fileCache.GetOrLoad(ctx, key, key, func(loadCtx context.Context) (*FileShard, time.Time, bool, error) {
		var fsShard FileShard
		if err := s.getGzipJSON(loadCtx, key, &fsShard); err != nil {
			if isObjectNotFound(err) {
				// Cache negative lookup as an empty shard pointer to avoid repeated misses.
				return &FileShard{Path: canonicalPath}, time.Time{}, true, nil
			}
			return nil, time.Time{}, false, err
		}
		return &fsShard, time.Time{}, true, nil
	})
	if err != nil {
		return nil, err
	}
	if shard == nil || len(shard.Occurrences) == 0 {
		return nil, nil
	}
	return shard, nil
}

// GetSymbol reads and caches the symbol bucket for symbol under rootKey and
// returns its SymbolRecord (or nil if absent).
func (s *ShardStore) GetSymbol(ctx context.Context, rootKey, symbol string) (*SymbolRecord, error) {
	if s == nil || s.objects == nil || strings.TrimSpace(symbol) == "" {
		return nil, nil
	}
	bIdx := SymbolBucketIndex(symbol)
	key := symbolBucketObjectKey(rootKey, bIdx)
	bkt, err := s.bucketCache.GetOrLoad(ctx, key, key, func(loadCtx context.Context) (*SymbolBucket, time.Time, bool, error) {
		var sb SymbolBucket
		if err := s.getGzipJSON(loadCtx, key, &sb); err != nil {
			if isObjectNotFound(err) {
				return &SymbolBucket{}, time.Time{}, true, nil
			}
			return nil, time.Time{}, false, err
		}
		return &sb, time.Time{}, true, nil
	})
	if err != nil {
		return nil, err
	}
	if bkt == nil || bkt.Symbols == nil {
		return nil, nil
	}
	return bkt.Symbols[symbol], nil
}

// FindOccurrenceAt locates the narrowest occurrence in shard covering 1-based
// (line, col) in O(log N) time via binary search.
func FindOccurrenceAt(shard *FileShard, line, col int32) (FileOccurrence, bool) {
	if shard == nil || len(shard.Occurrences) == 0 || line < 1 || col < 1 {
		return FileOccurrence{}, false
	}
	occs := shard.Occurrences
	// Find first index where StartLine > line.
	upper := sort.Search(len(occs), func(i int) bool {
		if occs[i].StartLine != line {
			return occs[i].StartLine > line
		}
		return occs[i].StartCol > col
	})

	// Scan backwards from upper-1 across occurrences on or spanning line.
	var (
		best      FileOccurrence
		bestFound bool
		bestSpan  int64
	)
	for i := upper - 1; i >= 0; i-- {
		o := occs[i]
		// If we've moved to an earlier single-line occurrence far above, stop
		// once no multi-line occurrence can reach line.
		if o.EndLine < line {
			if o.StartLine < line-20 {
				break
			}
			continue
		}
		if !occurrenceContains(o, line, col) {
			continue
		}
		span := occurrenceSpan(o)
		if !bestFound || span < bestSpan || (span == bestSpan && o.IsDefinition() && !best.IsDefinition()) {
			best = o
			bestFound = true
			bestSpan = span
		}
	}
	return best, bestFound
}

func occurrenceContains(o FileOccurrence, line, col int32) bool {
	if line < o.StartLine || line > o.EndLine {
		return false
	}
	if line == o.StartLine && col < o.StartCol {
		return false
	}
	if line == o.EndLine {
		// EndCol is exclusive, except allow zero-width or exact right-edge cursor
		// only if start == end.
		if o.EndCol > o.StartCol {
			if col >= o.EndCol {
				return false
			}
		} else if col > o.EndCol {
			return false
		}
	}
	return true
}

func occurrenceSpan(o FileOccurrence) int64 {
	return int64(o.EndLine-o.StartLine)*1_000_000 + int64(o.EndCol-o.StartCol)
}

func sortFileOccurrences(occs []FileOccurrence) {
	sort.Slice(occs, func(i, j int) bool {
		if occs[i].StartLine != occs[j].StartLine {
			return occs[i].StartLine < occs[j].StartLine
		}
		if occs[i].StartCol != occs[j].StartCol {
			return occs[i].StartCol < occs[j].StartCol
		}
		if occs[i].EndLine != occs[j].EndLine {
			return occs[i].EndLine < occs[j].EndLine
		}
		if occs[i].EndCol != occs[j].EndCol {
			return occs[i].EndCol < occs[j].EndCol
		}
		return occs[i].Symbol < occs[j].Symbol
	})
}

func sortSymbolLocations(locs []SymbolLocation) {
	sort.Slice(locs, func(i, j int) bool {
		if locs[i].Path != locs[j].Path {
			return locs[i].Path < locs[j].Path
		}
		if locs[i].StartLine != locs[j].StartLine {
			return locs[i].StartLine < locs[j].StartLine
		}
		return locs[i].StartCol < locs[j].StartCol
	})
}

func (s *ShardStore) putGzipJSON(ctx context.Context, key string, v any) (int64, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return 0, err
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()
		return 0, err
	}
	if err := gw.Close(); err != nil {
		return 0, err
	}
	if err := s.objects.Put(ctx, key, bytes.NewReader(buf.Bytes())); err != nil {
		return 0, err
	}
	return int64(buf.Len()), nil
}

func (s *ShardStore) getGzipJSON(ctx context.Context, key string, out any) error {
	rc, err := s.objects.Get(ctx, key, 0, 0)
	if err != nil {
		return err
	}
	defer rc.Close()

	gr, err := gzip.NewReader(rc)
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
