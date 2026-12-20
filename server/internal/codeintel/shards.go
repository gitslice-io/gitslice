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

	defaultManifestCacheBytes = 16 << 20 // 16 MiB
	defaultFileCacheBytes     = 32 << 20 // 32 MiB
	defaultBucketCacheBytes   = 32 << 20 // 32 MiB

	packFileName = "index.pack"
)

// PackEntry records the byte range of a gzipped JSON shard inside index.pack.
type PackEntry struct {
	Offset int64 `json:"o"`
	Length int64 `json:"l"`
}

// Manifest summarizes a compiled SCIP index stored under a root ObjectStore key.
type Manifest struct {
	Version         int                  `json:"v"`
	IndexerName     string               `json:"indexer_name,omitempty"`
	IndexerVersion  string               `json:"indexer_version,omitempty"`
	PathPrefix      string               `json:"path_prefix,omitempty"`
	DocumentCount   int32                `json:"document_count"`
	SymbolCount     int32                `json:"symbol_count"`
	OccurrenceCount int32                `json:"occurrence_count"`
	BucketCount     int                  `json:"bucket_count"`
	TotalBytes      int64                `json:"total_bytes"`
	PackFile        string               `json:"pack_file,omitempty"`
	FileOffsets     map[string]PackEntry `json:"file_offsets,omitempty"`
	BucketOffsets   map[int]PackEntry    `json:"bucket_offsets,omitempty"`
}

// IsPacked reports whether this manifest describes a v2+ packed index.pack.
func (m *Manifest) IsPacked() bool {
	return m.isPacked()
}

func (m *Manifest) isPacked() bool {
	if m == nil {
		return false
	}
	return m.Version >= 2 || m.PackFile != "" || len(m.FileOffsets) > 0 || len(m.BucketOffsets) > 0
}

func (m *Manifest) packKey(rootKey string) string {
	if m != nil && m.PackFile != "" && !strings.Contains(m.PackFile, "/") && !strings.Contains(m.PackFile, "..") {
		return rootKey + "/" + m.PackFile
	}
	return packObjectKey(rootKey)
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
	PathPrefix      string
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

func packObjectKey(rootKey string) string {
	return rootKey + "/" + packFileName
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
			lru.WithMaxBytes(defaultManifestCacheBytes, estimateManifestBytes),
		),
		fileCache: lru.New[string, *FileShard](2048,
			lru.WithMaxBytes(defaultFileCacheBytes, estimateFileShardBytes),
		),
		bucketCache: lru.New[string, *SymbolBucket](256,
			lru.WithMaxBytes(defaultBucketCacheBytes, estimateSymbolBucketBytes),
		),
	}
}

func estimateManifestBytes(m *Manifest) int64 {
	if m == nil {
		return 64
	}
	total := int64(256 + len(m.IndexerName) + len(m.IndexerVersion) + len(m.PackFile))
	for p := range m.FileOffsets {
		total += int64(len(p) + 48)
	}
	total += int64(len(m.BucketOffsets)) * 40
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

// NormalizeManifestPathPrefix canonicalizes an optional path prefix stored in
// a compiled SCIP manifest so multi-prefix retention and lookup compare keys
// consistently regardless of leading/trailing slashes or backslashes.
func NormalizeManifestPathPrefix(raw string) string {
	p := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return ""
	}
	cleaned := strings.Trim(path.Clean("/"+p), "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

type scipCompiler struct {
	opts             CompileOptions
	indexerName      string
	indexerVersion   string
	symMeta          map[string]*SymbolRecord
	implLinks        map[string][]string
	fileShards       map[string]*FileShard
	totalOccurrences int64
}

func newSCIPCompiler(opts CompileOptions) *scipCompiler {
	return &scipCompiler{
		opts:           opts,
		indexerName:    strings.TrimSpace(opts.IndexerName),
		indexerVersion: strings.TrimSpace(opts.IndexerVersion),
		symMeta:        make(map[string]*SymbolRecord, 1024),
		implLinks:      make(map[string][]string),
		fileShards:     make(map[string]*FileShard, 256),
	}
}

func (c *scipCompiler) applyMetadata(meta SCIPMetadata) {
	if c.indexerName == "" {
		c.indexerName = strings.TrimSpace(meta.ToolName)
	}
	if c.indexerVersion == "" {
		c.indexerVersion = strings.TrimSpace(meta.ToolVersion)
	}
}

func (c *scipCompiler) ensureSym(symID string) *SymbolRecord {
	rec, ok := c.symMeta[symID]
	if !ok {
		rec = &SymbolRecord{Symbol: symID}
		c.symMeta[symID] = rec
	}
	return rec
}

func (c *scipCompiler) applySymInfo(symID string, info SCIPSymbolInfo, docLang string) {
	rec := c.ensureSym(symID)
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
			c.implLinks[rel.Symbol] = append(c.implLinks[rel.Symbol], symID)
		}
	}
}

func (c *scipCompiler) addExternalSymbol(extSym SCIPSymbolInfo) {
	if strings.TrimSpace(extSym.Symbol) == "" {
		return
	}
	c.applySymInfo(extSym.Symbol, extSym, "")
}

func (c *scipCompiler) addDocument(doc SCIPDocument) error {
	canonicalPath, ok := NormalizeDocumentPath(doc.RelativePath, c.opts)
	if !ok {
		// Strip documents outside the slice/folder boundary immediately without
		// retaining them in RAM or counting them against per-index caps.
		return nil
	}
	fs, exists := c.fileShards[canonicalPath]
	if !exists {
		if len(c.fileShards) >= MaxDocumentsPerIndex {
			return fmt.Errorf("%w: document count exceeds %d", ErrPayloadTooLarge, MaxDocumentsPerIndex)
		}
		fs = &FileShard{
			Path:     canonicalPath,
			Language: doc.Language,
		}
		c.fileShards[canonicalPath] = fs
	}

	if c.totalOccurrences+int64(len(doc.Occurrences)) > MaxOccurrencesPerIndex {
		return fmt.Errorf("%w: occurrence count exceeds %d", ErrPayloadTooLarge, MaxOccurrencesPerIndex)
	}

	for _, info := range doc.Symbols {
		if strings.TrimSpace(info.Symbol) == "" {
			continue
		}
		ns := namespaceSymbol(canonicalPath, info.Symbol)
		c.applySymInfo(ns, info, doc.Language)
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
		c.totalOccurrences++

		rec := c.ensureSym(ns)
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
	return nil
}

// CompileAndStoreSCIP stream-decodes raw or gzip-compressed SCIP bytes directly
// into per-file occurrence shards, 64 sharded inverted symbol buckets, and a
// manifest under rootKey in ObjectStore without materializing the full
// decompressed SCIP protobuf or out-of-slice documents in RAM.
func (s *ShardStore) CompileAndStoreSCIP(ctx context.Context, rootKey string, scipData []byte, opts CompileOptions) (*CompileResult, error) {
	if s == nil || s.objects == nil {
		return nil, errors.New("codeintel: object store is not configured")
	}
	c := newSCIPCompiler(opts)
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
	return s.storeCompiled(ctx, rootKey, c)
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
	c := newSCIPCompiler(opts)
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

func (c *scipCompiler) wireImplementations() {
	// Wire implementation relationships: if concrete symbol C implements
	// interface symbol I, add C's definitions to I.Implementations.
	for ifaceSym, implSyms := range c.implLinks {
		ifaceRec := c.ensureSym(ifaceSym)
		seen := make(map[string]struct{}, len(ifaceRec.Implementations))
		for _, defLoc := range ifaceRec.Implementations {
			seen[fmt.Sprintf("%s:%d:%d", defLoc.Path, defLoc.StartLine, defLoc.StartCol)] = struct{}{}
		}
		for _, implSym := range implSyms {
			implRec := c.symMeta[implSym]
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
}

func (s *ShardStore) storeCompiled(ctx context.Context, rootKey string, c *scipCompiler) (*CompileResult, error) {
	c.wireImplementations()

	// Finalize display names/kinds and partition symbols into 64 hash buckets.
	buckets := make([]*SymbolBucket, SymbolBucketCount)
	for i := 0; i < SymbolBucketCount; i++ {
		buckets[i] = &SymbolBucket{Symbols: make(map[string]*SymbolRecord)}
	}
	var symbolCount int32
	for symID, rec := range c.symMeta {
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

	// Encode per-file occurrence shards (sorted for O(log N) lookup) and non-empty
	// symbol buckets concurrently, then pack them into a single indexed pack object
	// (<rootKey>/index.pack) so an entire SCIP upload uses at most 2 Put calls
	// (index.pack + manifest.json.gz) instead of O(files + buckets) Puts.
	filePaths := make([]string, 0, len(c.fileShards))
	for p := range c.fileShards {
		filePaths = append(filePaths, p)
	}
	sort.Strings(filePaths)

	encodedFiles := make([][]byte, len(filePaths))
	encodedBuckets := make([][]byte, SymbolBucketCount)

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(16)

	for idx, p := range filePaths {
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
				return fmt.Errorf("codeintel: encode file shard %s: %w", p, err)
			}
			encodedFiles[idx] = raw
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
			raw, err := encodeGzipJSON(bkt)
			if err != nil {
				return fmt.Errorf("codeintel: encode symbol bucket %02d: %w", i, err)
			}
			encodedBuckets[i] = raw
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	var packSize int
	for _, b := range encodedFiles {
		packSize += len(b)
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
		if len(filePaths) > 0 {
			fileOffsets = make(map[string]PackEntry, len(filePaths))
		}
		for idx, p := range filePaths {
			raw := encodedFiles[idx]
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
		PathPrefix:      NormalizeManifestPathPrefix(c.opts.PathPrefix),
		DocumentCount:   int32(len(c.fileShards)),
		SymbolCount:     symbolCount,
		OccurrenceCount: int32(c.totalOccurrences),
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
		PathPrefix:      manifest.PathPrefix,
		DocumentCount:   int32(len(c.fileShards)),
		SymbolCount:     symbolCount,
		OccurrenceCount: int32(c.totalOccurrences),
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

// DeleteIndex removes the stored packed index, manifest, and (when the object
// store supports prefix listing) any legacy loose shard objects for rootKey
// from ObjectStore (ignoring not-found errors) and evicts the cached manifest.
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

	var errs []error
	deleted := map[string]struct{}{}
	for _, key := range []string{packObjectKey(rootKey), manifestKey} {
		deleted[key] = struct{}{}
		if err := s.objects.Delete(ctx, key); err != nil && !isObjectNotFound(err) {
			errs = append(errs, fmt.Errorf("codeintel: delete %s: %w", key, err))
		}
	}

	if lister, ok := s.objects.(storage.ObjectLister); ok {
		listed, err := lister.ListObjects(ctx, rootKey+"/")
		if err != nil {
			errs = append(errs, fmt.Errorf("codeintel: list %s: %w", rootKey, err))
		} else if len(listed) > 0 {
			remaining := make([]string, 0, len(listed))
			for _, obj := range listed {
				key := strings.TrimSpace(obj.Key)
				if key == "" {
					continue
				}
				if _, already := deleted[key]; already {
					continue
				}
				remaining = append(remaining, key)
			}
			if len(remaining) > 0 {
				if batchDeleter, ok := s.objects.(storage.ObjectBatchDeleter); ok {
					const chunkSize = 1000
					for start := 0; start < len(remaining); start += chunkSize {
						end := min(start+chunkSize, len(remaining))
						if err := batchDeleter.DeleteBatch(ctx, remaining[start:end]); err != nil {
							errs = append(errs, fmt.Errorf("codeintel: batch delete %s: %w", rootKey, err))
						}
					}
				} else {
					for _, key := range remaining {
						if err := s.objects.Delete(ctx, key); err != nil && !isObjectNotFound(err) {
							errs = append(errs, fmt.Errorf("codeintel: delete %s: %w", key, err))
						}
					}
				}
			}
		}
	}
	return errors.Join(errs...)
}

// HasFile reports whether rootKey contains occurrence data for canonicalPath.
// Packed v2+ indexes answer in O(1) from the LRU-cached manifest without
// reading index.pack; legacy loose-shard indexes fall back to GetFileShard.
func (s *ShardStore) HasFile(ctx context.Context, rootKey, canonicalPath string) (bool, error) {
	if s == nil || s.objects == nil || strings.TrimSpace(rootKey) == "" || strings.TrimSpace(canonicalPath) == "" {
		return false, nil
	}
	manifest, err := s.GetManifest(ctx, rootKey)
	if err != nil {
		if isObjectNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if manifest != nil && manifest.isPacked() {
		entry, ok := manifest.FileOffsets[canonicalPath]
		return ok && entry.Length > 0, nil
	}
	shard, serr := s.GetFileShard(ctx, rootKey, canonicalPath)
	if serr != nil {
		return false, serr
	}
	return shard != nil, nil
}

// GetFileShard reads and caches the occurrence shard for canonicalPath under
// rootKey. Returns (nil, nil) if the file is not present in this index.
func (s *ShardStore) GetFileShard(ctx context.Context, rootKey, canonicalPath string) (*FileShard, error) {
	if s == nil || s.objects == nil {
		return nil, nil
	}
	key := fileShardObjectKey(rootKey, canonicalPath)
	shard, err := s.fileCache.GetOrLoad(ctx, key, key, func(loadCtx context.Context) (*FileShard, time.Time, bool, error) {
		manifest, merr := s.GetManifest(loadCtx, rootKey)
		if merr != nil && !isObjectNotFound(merr) {
			return nil, time.Time{}, false, merr
		}

		var fsShard FileShard
		if manifest != nil && manifest.isPacked() {
			entry, ok := manifest.FileOffsets[canonicalPath]
			if !ok || entry.Length <= 0 {
				return &FileShard{Path: canonicalPath}, time.Time{}, true, nil
			}
			if err := s.getGzipJSONRange(loadCtx, manifest.packKey(rootKey), entry.Offset, entry.Length, &fsShard); err != nil {
				if isObjectNotFound(err) {
					return &FileShard{Path: canonicalPath}, time.Time{}, true, nil
				}
				return nil, time.Time{}, false, err
			}
			return &fsShard, time.Time{}, true, nil
		}

		// Legacy loose-shard fallback for pre-pack indexes.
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

// GetSymbolBucket reads and caches hash bucket [0, SymbolBucketCount) under
// rootKey. Returns (nil, nil) if the bucket is absent or empty.
func (s *ShardStore) GetSymbolBucket(ctx context.Context, rootKey string, bucket int) (*SymbolBucket, error) {
	if s == nil || s.objects == nil || bucket < 0 || bucket >= SymbolBucketCount {
		return nil, nil
	}
	key := symbolBucketObjectKey(rootKey, bucket)
	bkt, err := s.bucketCache.GetOrLoad(ctx, key, key, func(loadCtx context.Context) (*SymbolBucket, time.Time, bool, error) {
		manifest, merr := s.GetManifest(loadCtx, rootKey)
		if merr != nil && !isObjectNotFound(merr) {
			return nil, time.Time{}, false, merr
		}

		var sb SymbolBucket
		if manifest != nil && manifest.isPacked() {
			entry, ok := manifest.BucketOffsets[bucket]
			if !ok || entry.Length <= 0 {
				return &SymbolBucket{}, time.Time{}, true, nil
			}
			if err := s.getGzipJSONRange(loadCtx, manifest.packKey(rootKey), entry.Offset, entry.Length, &sb); err != nil {
				if isObjectNotFound(err) {
					return &SymbolBucket{}, time.Time{}, true, nil
				}
				return nil, time.Time{}, false, err
			}
			return &sb, time.Time{}, true, nil
		}

		// Legacy loose-bucket fallback for pre-pack indexes.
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
	if bkt == nil || len(bkt.Symbols) == 0 {
		return nil, nil
	}
	return bkt, nil
}

// GetSymbol reads and caches the symbol bucket for symbol under rootKey and
// returns its SymbolRecord (or nil if absent).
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
		if !bestFound || span < bestSpan || (span == bestSpan && preferOccurrence(o, best)) {
			best = o
			bestFound = true
			bestSpan = span
		}
	}
	return best, bestFound
}

// preferOccurrence breaks ties between two occurrences covering the exact same
// source span. In JVM/Kotlin SCIP indexes, declarations like `enum class Foo`
// or `data class Bar(val x: Int)` emit both the primary type/property symbol
// (`Foo#`) and compiler-synthesized members (`Foo#<init>().`, `Foo#values().`,
// `Bar#getX().`) on the same span. Prefer definitions, then non-generated
// symbols, then the shorter enclosing symbol name.
func preferOccurrence(cand, cur FileOccurrence) bool {
	if cand.IsDefinition() != cur.IsDefinition() {
		return cand.IsDefinition()
	}
	candGen := cand.SymbolRoles&RoleGenerated != 0
	curGen := cur.SymbolRoles&RoleGenerated != 0
	if candGen != curGen {
		return !candGen
	}
	if len(cand.Symbol) != len(cur.Symbol) {
		return len(cand.Symbol) < len(cur.Symbol)
	}
	return cand.Symbol < cur.Symbol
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

func encodeGzipJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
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
	return s.getGzipJSONRange(ctx, key, 0, 0, out)
}

func (s *ShardStore) getGzipJSONRange(ctx context.Context, key string, offset, length int64, out any) error {
	if offset < 0 || length < 0 {
		return fmt.Errorf("codeintel: invalid byte range offset=%d length=%d", offset, length)
	}
	rc, err := s.objects.Get(ctx, key, offset, length)
	if err != nil {
		return err
	}
	defer rc.Close()

	var reader io.Reader = rc
	if length > 0 {
		reader = io.LimitReader(rc, length)
	}
	gr, err := gzip.NewReader(reader)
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
