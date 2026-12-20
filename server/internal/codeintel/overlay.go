package codeintel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/paths"
)

const (
	// maxOverlayBytes bounds both compressed reads and zstd-decompressed overlay
	// payloads to guard against corrupt or hostile objects exhausting RAM.
	maxOverlayBytes         = maxCASShardBytes // 64 MiB
	maxOverlayDirBytes      = 4 << 20          // 4 MiB
	maxOverlaysPerTree      = 64
	overlayFormatVersion    = 1
	overlayDirFormatVersion = 1
)

// SCIPOverlay is an immutable, Zstd-compressed incremental SCIP shard scoped
// to a specific (SliceID, RootTreeID) — such as a draft changeset patchset's
// ResultTreeId — so edited files immediately receive compiler-grade code intel
// without mutating or repacking the base commit's index.
type SCIPOverlay struct {
	Version         int                      `json:"v"`
	SliceID         string                   `json:"slice_id"`
	RootTreeID      string                   `json:"root_tree_id"`
	BaseIndexID     string                   `json:"base_index_id,omitempty"`
	BaseCommitID    string                   `json:"base_commit_id,omitempty"`
	IndexerName     string                   `json:"indexer_name,omitempty"`
	IndexerVersion  string                   `json:"indexer_version,omitempty"`
	PathPrefix      string                   `json:"path_prefix,omitempty"`
	CreatedAtUnix   int64                    `json:"created_at_unix"`
	Files           map[string]*FileShard    `json:"files,omitempty"`
	Symbols         map[string]*SymbolRecord `json:"symbols,omitempty"`
	DeletedPaths    []string                 `json:"deleted_paths,omitempty"`
	DocumentCount   int32                    `json:"document_count"`
	SymbolCount     int32                    `json:"symbol_count"`
	OccurrenceCount int32                    `json:"occurrence_count"`
}

type overlayDirectory struct {
	Version int                     `json:"v"`
	Entries []overlayDirectoryEntry `json:"entries"`
}

type overlayDirectoryEntry struct {
	Key           string   `json:"key"`
	PathPrefix    string   `json:"path_prefix,omitempty"`
	IndexerName   string   `json:"indexer_name,omitempty"`
	Files         []string `json:"files,omitempty"`
	DeletedPaths  []string `json:"deleted_paths,omitempty"`
	UpdatedAtUnix int64    `json:"updated_at_unix"`
}

func safeOverlaySegment(raw string) string {
	s := strings.TrimSpace(raw)
	if s != "" && s != "." && s != ".." && len(s) <= 128 {
		valid := true
		for i := 0; i < len(s); i++ {
			c := s[i]
			ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.'
			if !ok {
				valid = false
				break
			}
		}
		if valid && !strings.Contains(s, "..") {
			return s
		}
	}
	sum := sha256.Sum256([]byte(s))
	return "h_" + hex.EncodeToString(sum[:16])
}

func overlayTreePrefix(sliceID, rootTreeID string) string {
	return "codeintel/overlays/" + safeOverlaySegment(sliceID) + "/" + safeOverlaySegment(rootTreeID)
}

func overlayDirectoryKey(sliceID, rootTreeID string) string {
	return overlayTreePrefix(sliceID, rootTreeID) + "/index.json.zst"
}

// OverlayObjectKey returns the deterministic ObjectStore key for an overlay
// scoped to (sliceID, rootTreeID, pathPrefix, indexerName).
func OverlayObjectKey(sliceID, rootTreeID, pathPrefix, indexerName string) string {
	normPrefix := NormalizeManifestPathPrefix(pathPrefix)
	normIndexer := strings.ToLower(strings.TrimSpace(indexerName))
	sum := sha256.Sum256([]byte(normPrefix + "|" + normIndexer))
	return overlayTreePrefix(sliceID, rootTreeID) + "/" + hex.EncodeToString(sum[:16]) + ".zst"
}

// CompileAndStoreOverlay streams scipData into a compact Zstd-compressed
// SCIPOverlay bound to (sliceID, rootTreeID), writes it to ObjectStore, and
// updates the (sliceID, rootTreeID) overlay directory pointer so multiple
// indexers and path prefixes coexist on the same tree.
func (s *ShardStore) CompileAndStoreOverlay(
	ctx context.Context,
	sliceID, rootTreeID, baseIndexID, baseCommitID string,
	scipData []byte,
	opts DeltaCompileOptions,
) (*SCIPOverlay, int64, error) {
	if s == nil || s.objects == nil {
		return nil, 0, errors.New("codeintel: object store is not configured")
	}
	sliceID = strings.TrimSpace(sliceID)
	rootTreeID = strings.TrimSpace(rootTreeID)
	if sliceID == "" || rootTreeID == "" {
		return nil, 0, fmt.Errorf("%w: slice_id and root_tree_id are required for overlay", ErrInvalidSCIP)
	}
	if len(opts.DeletedPaths) > MaxDeletedPathsPerDelta {
		return nil, 0, fmt.Errorf("%w: deleted path count exceeds %d", ErrPayloadTooLarge, MaxDeletedPathsPerDelta)
	}

	c := newSCIPCompiler(opts.CompileOptions, false)
	if err := streamSCIPIntoCompiler(ctx, scipData, c); err != nil {
		return nil, 0, err
	}

	effectivePrefix := NormalizeManifestPathPrefix(opts.PathPrefix)
	allow := defaultAllowPath(opts.CompileOptions)

	deletedSet := make(map[string]struct{}, len(opts.DeletedPaths))
	for _, rawDel := range opts.DeletedPaths {
		canonical, ok, derr := normalizeDeletedPath(rawDel, opts.CompileOptions, effectivePrefix, allow, nil)
		if derr != nil {
			return nil, 0, derr
		}
		if !ok {
			continue
		}
		if _, replaced := c.fileShards[canonical]; replaced {
			// A recreated file in the overlay supersedes its deletion entry.
			continue
		}
		deletedSet[canonical] = struct{}{}
	}
	deletedPaths := make([]string, 0, len(deletedSet))
	for p := range deletedSet {
		deletedPaths = append(deletedPaths, p)
	}
	sort.Strings(deletedPaths)

	c.wireImplementations()
	filePaths := make([]string, 0, len(c.fileShards))
	for p, fsShard := range c.fileShards {
		sortFileOccurrences(fsShard.Occurrences)
		filePaths = append(filePaths, p)
	}
	sort.Strings(filePaths)

	for symID, rec := range c.symMeta {
		if isEmptySymbolRecord(rec) {
			delete(c.symMeta, symID)
			continue
		}
		finalizeSymbolRecord(rec)
	}

	nowUnix := time.Now().Unix()
	overlay := &SCIPOverlay{
		Version:         overlayFormatVersion,
		SliceID:         sliceID,
		RootTreeID:      rootTreeID,
		BaseIndexID:     strings.TrimSpace(baseIndexID),
		BaseCommitID:    strings.TrimSpace(baseCommitID),
		IndexerName:     c.indexerName,
		IndexerVersion:  c.indexerVersion,
		PathPrefix:      effectivePrefix,
		CreatedAtUnix:   nowUnix,
		Files:           c.fileShards,
		Symbols:         c.symMeta,
		DeletedPaths:    deletedPaths,
		DocumentCount:   int32(len(c.fileShards)),
		SymbolCount:     int32(len(c.symMeta)),
		OccurrenceCount: int32(c.totalOccurrences),
	}

	key := OverlayObjectKey(sliceID, rootTreeID, effectivePrefix, c.indexerName)
	rawJSON, err := json.Marshal(overlay)
	if err != nil {
		return nil, 0, fmt.Errorf("codeintel: marshal overlay: %w", err)
	}
	compressed, err := compressZstd(rawJSON, maxOverlayBytes)
	if err != nil {
		return nil, 0, fmt.Errorf("codeintel: compress overlay: %w", err)
	}
	if err := s.objects.Put(ctx, key, bytes.NewReader(compressed)); err != nil {
		return nil, 0, fmt.Errorf("codeintel: store overlay %s: %w", key, err)
	}

	// Update the per-(sliceID, rootTreeID) directory pointer so multiple
	// languages/prefixes coexist cleanly on the same draft tree.
	dirKey := overlayDirectoryKey(sliceID, rootTreeID)
	dir, err := s.readOverlayDirectory(ctx, dirKey)
	if err != nil {
		return nil, 0, err
	}
	if dir == nil {
		dir = &overlayDirectory{Version: overlayDirFormatVersion}
	}
	newEntry := overlayDirectoryEntry{
		Key:           key,
		PathPrefix:    effectivePrefix,
		IndexerName:   c.indexerName,
		Files:         filePaths,
		DeletedPaths:  deletedPaths,
		UpdatedAtUnix: nowUnix,
	}
	updated := false
	for i := range dir.Entries {
		if dir.Entries[i].Key == key {
			dir.Entries[i] = newEntry
			updated = true
			break
		}
	}
	if !updated {
		if len(dir.Entries) >= maxOverlaysPerTree {
			return nil, 0, fmt.Errorf("%w: overlay count on tree exceeds %d", ErrPayloadTooLarge, maxOverlaysPerTree)
		}
		dir.Entries = append(dir.Entries, newEntry)
	}
	sort.Slice(dir.Entries, func(i, j int) bool {
		return dir.Entries[i].Key < dir.Entries[j].Key
	})

	dirJSON, err := json.Marshal(dir)
	if err != nil {
		return nil, 0, fmt.Errorf("codeintel: marshal overlay directory: %w", err)
	}
	dirCompressed, err := compressZstd(dirJSON, maxOverlayDirBytes)
	if err != nil {
		return nil, 0, fmt.Errorf("codeintel: compress overlay directory: %w", err)
	}
	if err := s.objects.Put(ctx, dirKey, bytes.NewReader(dirCompressed)); err != nil {
		return nil, 0, fmt.Errorf("codeintel: store overlay directory %s: %w", dirKey, err)
	}

	return overlay, int64(len(compressed)), nil
}

// FindOverlayForPath loads the (sliceID, rootTreeID) overlay directory pointer
// and returns the best matching overlay covering canonicalPath (either present
// in Files or DeletedPaths, or matching PathPrefix), or (nil, nil) if none exists.
func (s *ShardStore) FindOverlayForPath(ctx context.Context, sliceID, rootTreeID, canonicalPath string) (*SCIPOverlay, error) {
	if s == nil || s.objects == nil {
		return nil, nil
	}
	sliceID = strings.TrimSpace(sliceID)
	rootTreeID = strings.TrimSpace(rootTreeID)
	canonicalPath = strings.TrimSpace(canonicalPath)
	if sliceID == "" || rootTreeID == "" || canonicalPath == "" {
		return nil, nil
	}
	if cleaned, err := paths.Canonical(canonicalPath); err == nil {
		canonicalPath = cleaned
	}

	dir, err := s.readOverlayDirectory(ctx, overlayDirectoryKey(sliceID, rootTreeID))
	if err != nil || dir == nil || len(dir.Entries) == 0 {
		return nil, err
	}

	type candidate struct {
		entry     overlayDirectoryEntry
		tier      int // 2 = exact Files/DeletedPaths hit, 1 = non-empty PathPrefix match
		prefixLen int
	}
	var cands []candidate
	for _, entry := range dir.Entries {
		if !isValidOverlayKey(sliceID, rootTreeID, entry.Key) {
			continue
		}
		if overlaySliceContains(entry.Files, canonicalPath) || overlaySliceContains(entry.DeletedPaths, canonicalPath) {
			cands = append(cands, candidate{entry: entry, tier: 2, prefixLen: len(entry.PathPrefix)})
			continue
		}
		if entry.PathPrefix != "" && overlayPrefixCoversPath(entry.PathPrefix, canonicalPath) {
			cands = append(cands, candidate{entry: entry, tier: 1, prefixLen: len(entry.PathPrefix)})
		}
	}
	if len(cands) == 0 {
		return nil, nil
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].tier != cands[j].tier {
			return cands[i].tier > cands[j].tier
		}
		if cands[i].prefixLen != cands[j].prefixLen {
			return cands[i].prefixLen > cands[j].prefixLen
		}
		if cands[i].entry.UpdatedAtUnix != cands[j].entry.UpdatedAtUnix {
			return cands[i].entry.UpdatedAtUnix > cands[j].entry.UpdatedAtUnix
		}
		return cands[i].entry.Key < cands[j].entry.Key
	})

	for _, cand := range cands {
		ov, err := s.readOverlayObject(ctx, cand.entry.Key)
		if err != nil {
			if isObjectNotFound(err) {
				continue
			}
			return nil, err
		}
		if ov != nil {
			return ov, nil
		}
	}
	return nil, nil
}

// ListOverlays loads all active overlays recorded for (sliceID, rootTreeID).
func (s *ShardStore) ListOverlays(ctx context.Context, sliceID, rootTreeID string) ([]*SCIPOverlay, error) {
	if s == nil || s.objects == nil {
		return nil, nil
	}
	sliceID = strings.TrimSpace(sliceID)
	rootTreeID = strings.TrimSpace(rootTreeID)
	if sliceID == "" || rootTreeID == "" {
		return nil, nil
	}
	dir, err := s.readOverlayDirectory(ctx, overlayDirectoryKey(sliceID, rootTreeID))
	if err != nil || dir == nil || len(dir.Entries) == 0 {
		return nil, err
	}
	out := make([]*SCIPOverlay, 0, len(dir.Entries))
	for _, entry := range dir.Entries {
		if !isValidOverlayKey(sliceID, rootTreeID, entry.Key) {
			continue
		}
		ov, err := s.readOverlayObject(ctx, entry.Key)
		if err != nil {
			if isObjectNotFound(err) {
				continue
			}
			return nil, err
		}
		if ov != nil {
			out = append(out, ov)
		}
	}
	return out, nil
}

// MergeOverlaySymbol performs a pure, side-effect-free merge of a base
// SymbolRecord with an overlay's symbol contributions:
//   - Prunes base definitions, implementations, and references whose Path is
//     replaced (in overlay.Files) or deleted (in overlay.DeletedPaths).
//   - Merges overlay.Symbols[symbol] metadata and locations cleanly.
//   - Recalculates TotalReferences.
//
// Neither base nor overlay is mutated. Returns nil if the merged record has no
// remaining locations or documentation.
func MergeOverlaySymbol(base *SymbolRecord, overlay *SCIPOverlay, symbol string) *SymbolRecord {
	if overlay == nil {
		return cloneSymbolRecord(base)
	}

	affected := make(map[string]struct{}, len(overlay.Files)+len(overlay.DeletedPaths))
	for p := range overlay.Files {
		affected[p] = struct{}{}
	}
	for _, p := range overlay.DeletedPaths {
		affected[p] = struct{}{}
	}

	var ovRec *SymbolRecord
	if overlay.Symbols != nil {
		ovRec = overlay.Symbols[symbol]
	}

	var merged *SymbolRecord
	if base != nil && !localSymbolAffected(symbol, affected) {
		merged = cloneSymbolRecord(base)
		var removedRefs int
		merged.Definitions, _ = pruneLocations(merged.Definitions, affected)
		merged.Implementations, _ = pruneLocations(merged.Implementations, affected)
		merged.References, removedRefs = pruneLocations(merged.References, affected)

		baseTotal := merged.TotalReferences
		if baseTotal < int32(len(base.References)) {
			baseTotal = int32(len(base.References))
		}
		if removedRefs > 0 {
			baseTotal -= int32(removedRefs)
		}
		if baseTotal < int32(len(merged.References)) {
			baseTotal = int32(len(merged.References))
		}
		merged.TotalReferences = baseTotal

		if ovRec == nil && len(merged.Definitions) == 0 && len(merged.Implementations) == 0 && merged.TotalReferences == 0 && len(merged.References) == 0 {
			// All base locations were pruned and overlay contributed nothing.
			return nil
		}
	}

	if ovRec != nil {
		merged = mergeSymbolRecord(merged, ovRec)
	}
	if merged == nil || isEmptySymbolRecord(merged) {
		return nil
	}
	if merged.Symbol == "" {
		merged.Symbol = symbol
	}
	finalizeSymbolRecord(merged)
	return merged
}

func (s *ShardStore) readOverlayZstdJSON(ctx context.Context, key string, maxBytes int, out any) error {
	rc, err := s.objects.Get(ctx, key, 0, 0)
	if err != nil {
		return err
	}
	defer rc.Close()

	compressed, err := io.ReadAll(io.LimitReader(rc, int64(maxBytes)+1))
	if err != nil {
		return fmt.Errorf("codeintel: read overlay object %s: %w", key, err)
	}
	if len(compressed) > maxBytes {
		return fmt.Errorf("%w: overlay object %s exceeds %d bytes", ErrPayloadTooLarge, key, maxBytes)
	}
	raw, err := decompressZstd(compressed, maxBytes)
	if err != nil {
		return fmt.Errorf("codeintel: decompress overlay object %s: %w", key, err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("codeintel: decode overlay object %s: %w", key, err)
	}
	return nil
}

func (s *ShardStore) readOverlayDirectory(ctx context.Context, key string) (*overlayDirectory, error) {
	var dir overlayDirectory
	if err := s.readOverlayZstdJSON(ctx, key, maxOverlayDirBytes, &dir); err != nil {
		if isObjectNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &dir, nil
}

func (s *ShardStore) readOverlayObject(ctx context.Context, key string) (*SCIPOverlay, error) {
	var ov SCIPOverlay
	if err := s.readOverlayZstdJSON(ctx, key, maxOverlayBytes, &ov); err != nil {
		return nil, err
	}
	return &ov, nil
}

func isValidOverlayKey(sliceID, rootTreeID, key string) bool {
	prefix := overlayTreePrefix(sliceID, rootTreeID) + "/"
	if !strings.HasPrefix(key, prefix) || strings.Contains(key, "..") {
		return false
	}
	rest := strings.TrimPrefix(key, prefix)
	return rest != "" && !strings.Contains(rest, "/") && strings.HasSuffix(rest, ".zst")
}

func overlaySliceContains(items []string, target string) bool {
	idx := sort.SearchStrings(items, target)
	return idx < len(items) && items[idx] == target
}

func overlayPrefixCoversPath(prefix, canonicalPath string) bool {
	p := NormalizeManifestPathPrefix(prefix)
	if p == "" {
		return false
	}
	if canonicalPath == "/"+p || strings.HasPrefix(canonicalPath, "/"+p+"/") {
		return true
	}
	if strings.Contains(canonicalPath, "/"+p+"/") || strings.HasSuffix(canonicalPath, "/"+p) {
		return true
	}
	return false
}
