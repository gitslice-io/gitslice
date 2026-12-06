package searchshard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/core/objectstore"
)

// InputFile is a source file passed to BuildShard or BuildShardedIndex (or a
// commit delta overlay).
type InputFile struct {
	Path        string
	ContentHash string
	Content     []byte
	Language    string
}

// BuildOptions configures shard partitioning and indexing behavior.
// Zero values use sensible defaults (full trigram + symbol + ref indexing).
type BuildOptions struct {
	TargetShardBytes      int64
	MaxFilesPerShard      int
	FileBlockSize         int
	MaxIndexableFileBytes int
	SkipSymbols           bool
	StoreBlobs            bool
	Concurrency           int
}

func (o BuildOptions) normalized() BuildOptions {
	if o.TargetShardBytes <= 0 {
		o.TargetShardBytes = DefaultTargetShardBytes
	}
	if o.MaxFilesPerShard <= 0 {
		o.MaxFilesPerShard = DefaultMaxFilesPerShard
	}
	if o.FileBlockSize <= 0 {
		o.FileBlockSize = DefaultFileBlockSize
	}
	if o.MaxIndexableFileBytes <= 0 {
		o.MaxIndexableFileBytes = DefaultMaxIndexableFileBytes
	}
	if o.Concurrency <= 0 {
		o.Concurrency = runtime.GOMAXPROCS(0)
		if o.Concurrency < 1 {
			o.Concurrency = 1
		}
	}
	return o
}

// BuildShard constructs one immutable (.gidx + .toc) shard from files and
// writes both objects into objects.
func BuildShard(ctx context.Context, objects objectstore.Store, files []InputFile, opts BuildOptions) (ShardMeta, error) {
	return buildShard(ctx, objects, files, opts, false)
}

func buildShard(ctx context.Context, objects objectstore.Store, files []InputFile, opts BuildOptions, releaseInput bool) (ShardMeta, error) {
	if objects == nil {
		return ShardMeta{}, errors.New("searchshard: nil object store")
	}
	if len(files) == 0 {
		return ShardMeta{}, errors.New("searchshard: cannot build empty shard")
	}
	opts = opts.normalized()

	var sorted []InputFile
	if releaseInput {
		sorted = files[:0]
	} else {
		sorted = make([]InputFile, 0, len(files))
	}
	for i := range files {
		f := files[i]
		if releaseInput {
			files[i] = InputFile{}
		}
		np := NormalizePath(f.Path)
		if np == "" {
			continue
		}
		f.Path = np
		if f.ContentHash == "" {
			sum := sha256.Sum256(f.Content)
			f.ContentHash = hex.EncodeToString(sum[:])
		}
		if f.Language == "" {
			f.Language = inferLanguage(np)
		}
		sorted = append(sorted, f)
	}
	if len(sorted) == 0 {
		return ShardMeta{}, errors.New("searchshard: no valid paths in shard")
	}
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Path < sorted[j].Path
	})
	docCount := len(sorted)
	minPath := sorted[0].Path
	maxPath := sorted[docCount-1].Path

	var gidx bytes.Buffer
	// Write fixed .gidx header.
	var hdr [dataHeaderSize]byte
	copy(hdr[0:8], DataMagic)
	binary.LittleEndian.PutUint32(hdr[8:12], FormatVersion)
	binary.LittleEndian.PutUint32(hdr[12:16], 0)
	gidx.Write(hdr[:])

	// Section 1: Zstd-compressed file-table blocks.
	blockSize := opts.FileBlockSize
	numBlocks := (len(sorted) + blockSize - 1) / blockSize
	fileBlocks := make([]BlockLoc, 0, numBlocks)
	var totalRawBytes int64

	storedBlobs := make(map[string]struct{})
	for start := 0; start < len(sorted); start += blockSize {
		end := min(start+blockSize, len(sorted))
		metas := make([]FileMeta, 0, end-start)
		for _, f := range sorted[start:end] {
			totalRawBytes += int64(len(f.Content))
			metas = append(metas, FileMeta{
				Path:        f.Path,
				ContentHash: f.ContentHash,
				Language:    f.Language,
				RawSize:     uint64(len(f.Content)),
			})
			if opts.StoreBlobs {
				if _, done := storedBlobs[f.ContentHash]; !done {
					storedBlobs[f.ContentHash] = struct{}{}
					if err := objects.Put(ctx, objectstore.BlobKey(f.ContentHash), bytes.NewReader(f.Content)); err != nil {
						return ShardMeta{}, fmt.Errorf("searchshard: store blob %s: %w", f.Path, err)
					}
				}
			}
		}
		encoded := encodeFileBlock(metas)
		off := uint64(gidx.Len())
		gidx.Write(encoded)
		fileBlocks = append(fileBlocks, BlockLoc{
			Offset: off,
			Length: uint32(len(encoded)),
		})
	}

	// Extract trigrams, symbols, and references across documents.
	triPostings := make(map[uint32][]uint32, 4096)
	symPostings := make(map[uint64][]SymbolPosting)
	refPostings := make(map[uint64][]RefPosting)

	// Shard postings omit inline snippets and delta-encode docIDs, so we can
	// retain much higher per-symbol and per-file caps without bloating .gidx.
	shardLimits := codesearch.AnalysisLimits{
		MaxSymbols:       1024,
		MaxImports:       512,
		MaxRefsPerFile:   4096,
		MaxRefsPerSymbol: 256,
	}

	for docIdx, f := range sorted {
		if err := ctx.Err(); err != nil {
			return ShardMeta{}, err
		}
		docID := uint32(docIdx)
		if len(f.Content) > 0 && len(f.Content) <= opts.MaxIndexableFileBytes && !IsLikelyBinary(f.Content) {
			for _, tri := range ExtractUniqueTrigrams(f.Content) {
				triPostings[tri] = append(triPostings[tri], docID)
			}
			if !opts.SkipSymbols && codesearch.SupportsSymbols(f.Path) {
				analysis := codesearch.AnalyzeFileWithLimits(f.Path, f.Content, shardLimits)
				for _, sym := range analysis.Symbols {
					if sym.Name == "" {
						continue
					}
					h := HashName(sym.Name)
					line := uint32(max(sym.Line, 0))
					symPostings[h] = append(symPostings[h], SymbolPosting{
						DocID:     docID,
						Line:      line,
						Kind:      sym.Kind,
						Name:      sym.Name,
						Signature: sym.Signature,
					})
					refPostings[h] = append(refPostings[h], RefPosting{
						DocID:   docID,
						Line:    line,
						RefKind: RefKindDecl,
						Name:    sym.Name,
					})
				}
				for _, imp := range analysis.Imports {
					if imp.Name == "" {
						continue
					}
					h := HashName(imp.Name)
					refPostings[h] = append(refPostings[h], RefPosting{
						DocID:   docID,
						Line:    uint32(max(imp.Line, 0)),
						Column:  uint32(max(imp.Column, 0)),
						RefKind: RefKindImport,
						Name:    imp.Name,
						Target:  imp.Target,
					})
				}
				for _, ref := range analysis.References {
					if ref.Name == "" {
						continue
					}
					h := HashName(ref.Name)
					refPostings[h] = append(refPostings[h], RefPosting{
						DocID:   docID,
						Line:    uint32(max(ref.Line, 0)),
						Column:  uint32(max(ref.Column, 0)),
						RefKind: stringToRefKind(ref.Kind),
						Name:    ref.Name,
						Target:  ref.Target,
					})
				}
			}
		}
		if releaseInput {
			sorted[docIdx] = InputFile{}
		}
	}
	sorted = nil
	storedBlobs = nil

	// Section 2: Sorted trigram postings.
	triKeys := make([]uint32, 0, len(triPostings))
	for k := range triPostings {
		triKeys = append(triKeys, k)
	}
	sort.Slice(triKeys, func(i, j int) bool { return triKeys[i] < triKeys[j] })

	triEntries := make([]TrigramEntry, 0, len(triKeys))
	for _, tri := range triKeys {
		docs := triPostings[tri]
		encoded := encodeDocPostings(docs)
		off := uint32(gidx.Len())
		gidx.Write(encoded)
		triEntries = append(triEntries, TrigramEntry{
			Tri:    tri,
			Offset: off,
			Length: uint32(len(encoded)),
			DF:     uint32(len(docs)),
		})
	}
	triPostings = nil
	triKeys = nil

	// Section 3: Sorted symbol declaration postings.
	symHashes := make([]uint64, 0, len(symPostings))
	for h := range symPostings {
		symHashes = append(symHashes, h)
	}
	sort.Slice(symHashes, func(i, j int) bool { return symHashes[i] < symHashes[j] })

	symEntries := make([]HashEntry, 0, len(symHashes))
	for _, h := range symHashes {
		entries := symPostings[h]
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].DocID != entries[j].DocID {
				return entries[i].DocID < entries[j].DocID
			}
			if entries[i].Line != entries[j].Line {
				return entries[i].Line < entries[j].Line
			}
			return entries[i].Name < entries[j].Name
		})
		encoded := encodeSymbolPostings(entries)
		off := uint32(gidx.Len())
		gidx.Write(encoded)
		symEntries = append(symEntries, HashEntry{
			Hash:   h,
			Offset: off,
			Length: uint32(len(encoded)),
		})
	}
	symPostings = nil
	symHashes = nil

	// Section 4: Sorted identifier reference postings.
	refHashes := make([]uint64, 0, len(refPostings))
	for h := range refPostings {
		refHashes = append(refHashes, h)
	}
	sort.Slice(refHashes, func(i, j int) bool { return refHashes[i] < refHashes[j] })

	refEntries := make([]HashEntry, 0, len(refHashes))
	for _, h := range refHashes {
		entries := refPostings[h]
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].DocID != entries[j].DocID {
				return entries[i].DocID < entries[j].DocID
			}
			if entries[i].Line != entries[j].Line {
				return entries[i].Line < entries[j].Line
			}
			return entries[i].Column < entries[j].Column
		})
		encoded := encodeRefPostings(entries)
		off := uint32(gidx.Len())
		gidx.Write(encoded)
		refEntries = append(refEntries, HashEntry{
			Hash:   h,
			Offset: off,
			Length: uint32(len(encoded)),
		})
	}
	refPostings = nil
	refHashes = nil

	gidxBytes := gidx.Bytes()
	gidxSum := sha256.Sum256(gidxBytes)
	shardID := "sha256:" + hex.EncodeToString(gidxSum[:])

	toc := &ShardTOC{
		Version:       FormatVersion,
		DocCount:      uint32(docCount),
		FileBlockSize: uint32(blockSize),
		MinPath:       minPath,
		MaxPath:       maxPath,
		FileBlocks:    fileBlocks,
		Trigrams:      triEntries,
		Symbols:       symEntries,
		Refs:          refEntries,
	}
	tocBytes, err := EncodeTOC(toc)
	if err != nil {
		return ShardMeta{}, err
	}
	toc = nil
	fileBlocks = nil
	triEntries = nil
	symEntries = nil
	refEntries = nil

	// Persist .gidx before .toc so a published .toc always has a backing payload.
	if err := objects.Put(ctx, ShardDataKey(shardID), bytes.NewReader(gidxBytes)); err != nil {
		return ShardMeta{}, fmt.Errorf("searchshard: put shard data %s: %w", shardID, err)
	}
	if err := objects.Put(ctx, ShardTOCKey(shardID), bytes.NewReader(tocBytes)); err != nil {
		return ShardMeta{}, fmt.Errorf("searchshard: put shard toc %s: %w", shardID, err)
	}

	return ShardMeta{
		ShardID:   shardID,
		MinPath:   minPath,
		MaxPath:   maxPath,
		DocCount:  docCount,
		RawBytes:  totalRawBytes,
		TOCBytes:  int64(len(tocBytes)),
		DataBytes: int64(len(gidxBytes)),
	}, nil
}

// BuildShardedIndex partitions files by sorted path order into contiguous
// shards, builds them concurrently, persists the Manifest, and returns both
// the Manifest and its content-addressed manifestID.
func BuildShardedIndex(ctx context.Context, objects objectstore.Store, commitHash string, files []InputFile, opts BuildOptions) (*Manifest, string, error) {
	if objects == nil {
		return nil, "", errors.New("searchshard: nil object store")
	}
	opts = opts.normalized()

	sorted := make([]InputFile, 0, len(files))
	for _, f := range files {
		np := NormalizePath(f.Path)
		if np == "" {
			continue
		}
		f.Path = np
		sorted = append(sorted, f)
	}
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Path < sorted[j].Path
	})

	// Partition into path-contiguous shards.
	var partitions [][]InputFile
	start := 0
	var curBytes int64
	for i, f := range sorted {
		fileSize := int64(len(f.Content))
		if i > start && (curBytes+fileSize > opts.TargetShardBytes || i-start >= opts.MaxFilesPerShard) {
			partitions = append(partitions, sorted[start:i])
			start = i
			curBytes = 0
		}
		curBytes += fileSize
	}
	if start < len(sorted) {
		partitions = append(partitions, sorted[start:])
	}

	metas := make([]ShardMeta, len(partitions))
	var firstErr error
	var errOnce sync.Once
	workCh := make(chan int, len(partitions))
	for idx := range partitions {
		workCh <- idx
	}
	close(workCh)

	workers := min(opts.Concurrency, len(partitions))
	if workers < 1 {
		workers = 1
	}
	buildCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range workCh {
				if buildCtx.Err() != nil {
					return
				}
				meta, err := BuildShard(buildCtx, objects, partitions[idx], opts)
				if err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
				metas[idx] = meta
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, "", firstErr
	}

	var totalRaw int64
	for _, m := range metas {
		totalRaw += m.RawBytes
	}

	manifest := &Manifest{
		FormatVersion: FormatVersion,
		CommitHash:    commitHash,
		CreatedAt:     time.Now().UTC(),
		TotalFiles:    len(sorted),
		TotalRawBytes: totalRaw,
		Shards:        metas,
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return nil, "", fmt.Errorf("searchshard: marshal manifest: %w", err)
	}
	sum := sha256.Sum256(raw)
	manifestID := "sha256:" + hex.EncodeToString(sum[:])
	if err := objects.Put(ctx, ManifestKey(manifestID), bytes.NewReader(raw)); err != nil {
		return nil, "", fmt.Errorf("searchshard: put manifest %s: %w", manifestID, err)
	}
	return manifest, manifestID, nil
}

// LoadManifest reads and decodes a Manifest object from objects.
func LoadManifest(ctx context.Context, objects objectstore.Store, manifestID string) (*Manifest, error) {
	if objects == nil {
		return nil, errors.New("searchshard: nil object store")
	}
	rc, err := objects.Get(ctx, ManifestKey(manifestID), 0, 0)
	if err != nil {
		return nil, fmt.Errorf("searchshard: get manifest %s: %w", manifestID, err)
	}
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	if err != nil {
		return nil, fmt.Errorf("searchshard: read manifest %s: %w", manifestID, err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("searchshard: unmarshal manifest %s: %w", manifestID, err)
	}
	if m.FormatVersion != FormatVersion {
		return nil, fmt.Errorf("searchshard: unsupported manifest version %d", m.FormatVersion)
	}
	return &m, nil
}

func inferLanguage(filePath string) string {
	ext := strings.ToLower(path.Ext(filePath))
	switch ext {
	case ".go":
		return "go"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript"
	case ".py":
		return "python"
	case ".rs":
		return "rust"
	case ".java":
		return "java"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hpp":
		return "cpp"
	case ".proto":
		return "proto"
	case ".sql":
		return "sql"
	case ".md":
		return "markdown"
	case ".yaml", ".yml":
		return "yaml"
	case ".json":
		return "json"
	case ".sh":
		return "shell"
	default:
		return strings.TrimPrefix(ext, ".")
	}
}
