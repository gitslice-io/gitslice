package storage

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"gitslice.io/gitslice/core/cdc"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
)

const (
	cdcManifestProbeBytes = 64
	// minCDCManifestBytes is the smallest valid encoded CDC manifest size:
	// binary magic (8) + raw hash kind/len/1B (3) + total_size (1) +
	// chunk_count (1) + CRC32C (4) = 17 bytes. JSON manifests are >= 90 bytes.
	// Any 0-byte or smaller blob cannot be a CDC manifest and is skipped
	// without issuing an R2 GetObject (eliminating HTTP 416 InvalidRange).
	minCDCManifestBytes = 17
	// cdcManifestFullReadThreshold switches small blobs (<= 64 KiB) from
	// ranged 64-byte probes (which bypass RAM/SSD caches on miss and require
	// a second GetObject when a manifest matches) to full cached reads.
	cdcManifestFullReadThreshold = 64 << 10
	maxCDCManifestBytes          = 64 << 20
	maxTreeNodeBytes             = 64 << 20

	// Binary gitslice.tree.v2 header/flag constants matching core/treestore.
	treeV2Magic                 = "GST2"
	treeVersionV1               = "gitslice.tree.v1"
	treeV2NodeKindLeaf    uint8 = 1
	treeV2NodeKindInt     uint8 = 2
	treeV2EntryKindOther  uint8 = 0
	treeV2EntryKindFile   uint8 = 1
	treeV2EntryKindDir    uint8 = 2
	treeV2FlagHasTreeID   uint8 = 1 << 0
	treeV2FlagTreeIDRaw32 uint8 = 1 << 1
	treeV2FlagHasBlobID   uint8 = 1 << 2
	treeV2FlagBlobIDRaw32 uint8 = 1 << 3
	treeV2FlagHasContent  uint8 = 1 << 4
	treeV2FlagContentRaw  uint8 = 1 << 5
	treeV2FlagContentEqB  uint8 = 1 << 6
	treeV2FlagKnownMask   uint8 = (1 << 7) - 1
)

// collectLiveCDCChunkKeys inspects live blob keys in mark.liveObjectKeys for
// FastCDC manifests and marks every referenced chunk key live in
// mark.liveChunkKeys.
//
// When listedBlobSizes is provided (from ListObjects("blobs/")), 0-byte blobs
// and blobs strictly smaller than minCDCManifestBytes are skipped with zero
// object-store reads (avoiding R2 HTTP 416 InvalidRange + fallback GetObject),
// and small blobs (<= cdcManifestFullReadThreshold) are read in a single full
// cached Get so RAM/SSD caches absorb repeat GC passes and manifests avoid a
// second GetObject.
//
// Returns (true, nil) only when every candidate live blob was successfully
// inspected. If any live blob cannot be read or has an unreadable/corrupt CDC
// manifest, returns (false, nil) so the caller aborts sweeping "blobs/chunks/"
// safely rather than risking data loss. Context cancellation returns (false, err).
func collectLiveCDCChunkKeys(ctx context.Context, objects objectstore.Store, mark *objectGCMarkState, listedBlobSizes map[string]int64) (bool, error) {
	if objects == nil {
		return false, nil
	}
	liveBlobKeys := make([]string, 0, len(mark.liveObjectKeys))
	for key := range mark.liveObjectKeys {
		if !isSafeSweepableLooseBlobKey(key) {
			continue
		}
		liveBlobKeys = append(liveBlobKeys, key)
	}
	sort.Strings(liveBlobKeys)

	for _, key := range liveBlobKeys {
		if err := ctx.Err(); err != nil {
			return false, err
		}

		listedSize, hasListed := listedBlobSizes[key]
		if hasListed {
			// Physical size from R2 ListObjects is authoritative: anything
			// smaller than minCDCManifestBytes (including all 0-byte files)
			// cannot possibly be a binary or JSON FastCDC manifest.
			if listedSize < minCDCManifestBytes {
				continue
			}
		} else {
			if listedBlobSizes != nil {
				if _, isLeafChunk := mark.leafChunkBlobKeys[key]; isLeafChunk {
					continue
				}
			}
			if dbSize, hasDB := mark.liveBlobDBSizes[key]; hasDB && dbSize == 0 {
				continue
			}
		}

		// For small blobs whose listed physical size fits comfortably in cache,
		// issue a single full Get(0, 0) through the cached object store so
		// RAM/SSD caches serve subsequent GC passes without touching R2, and
		// any matching CDC manifest is decoded directly without a 2nd GetObject.
		if hasListed && listedSize <= cdcManifestFullReadThreshold {
			rc, err := objects.Get(ctx, key, 0, 0)
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				if _, isLeafChunk := mark.leafChunkBlobKeys[key]; isLeafChunk && isObjectDeleteNotFound(err) {
					continue
				}
				slog.Warn("aborting FastCDC chunk sweep: failed to read live blob", "key", key, "error", err)
				return false, nil
			}
			raw, readErr := io.ReadAll(io.LimitReader(rc, maxCDCManifestBytes+1))
			_ = rc.Close()
			if readErr != nil || len(raw) > maxCDCManifestBytes {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				slog.Warn("aborting FastCDC chunk sweep: failed to load live blob", "key", key, "error", readErr, "bytes", len(raw))
				return false, nil
			}
			if !cdc.HasManifestPrefix(raw) {
				continue
			}
			manifest, decErr := cdc.DecodeManifest(raw)
			if decErr != nil {
				slog.Warn("aborting FastCDC chunk sweep: failed to decode live CDC manifest", "key", key, "error", decErr)
				return false, nil
			}
			for _, ch := range manifest.Chunks {
				mark.markChunkHash(ch.Hash)
			}
			continue
		}

		rc, err := objects.Get(ctx, key, 0, cdcManifestProbeBytes)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if _, isLeafChunk := mark.leafChunkBlobKeys[key]; isLeafChunk && isObjectDeleteNotFound(err) {
				continue
			}
			// R2/S3 returns HTTP 416 InvalidRange for ranged reads (bytes=0-63)
			// on 0-byte objects when size metadata wasn't available. Fall back
			// to an unranged Get limited to cdcManifestProbeBytes before aborting.
			if !isObjectDeleteNotFound(err) {
				rc, err = objects.Get(ctx, key, 0, 0)
			}
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				slog.Warn("aborting FastCDC chunk sweep: failed to probe live blob manifest", "key", key, "error", err)
				return false, nil
			}
		}
		probe, readErr := io.ReadAll(io.LimitReader(rc, cdcManifestProbeBytes))
		_ = rc.Close()
		if readErr != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			slog.Warn("aborting FastCDC chunk sweep: failed to read live blob manifest probe", "key", key, "error", readErr)
			return false, nil
		}
		if !cdc.HasManifestPrefix(probe) {
			continue
		}

		fullRC, err := objects.Get(ctx, key, 0, 0)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			slog.Warn("aborting FastCDC chunk sweep: failed to read live CDC manifest", "key", key, "error", err)
			return false, nil
		}
		raw, readErr := io.ReadAll(io.LimitReader(fullRC, maxCDCManifestBytes+1))
		_ = fullRC.Close()
		if readErr != nil || len(raw) > maxCDCManifestBytes {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			slog.Warn("aborting FastCDC chunk sweep: failed to load live CDC manifest", "key", key, "error", readErr, "bytes", len(raw))
			return false, nil
		}
		manifest, decErr := cdc.DecodeManifest(raw)
		if decErr != nil {
			slog.Warn("aborting FastCDC chunk sweep: failed to decode live CDC manifest", "key", key, "error", decErr)
			return false, nil
		}
		for _, ch := range manifest.Chunks {
			mark.markChunkHash(ch.Hash)
		}
	}
	return true, nil
}

// collectLiveTreeNodeKeys walks every marked live tree object key (BFS over
// both v1 JSON and v2 binary Prolly-tree nodes) to mark all referenced internal
// chunk nodes and child directory trees live in mark.liveTreeKeys.
//
// Returns (true, nil) only when every live tree node (other than an absent
// canonical empty root tree) was successfully read and decoded. If any live
// tree node cannot be read or has an unrecognized/corrupt payload, returns
// (false, nil) so the caller aborts all tree sweeping safely for this pass.
// Context cancellation returns (false, err).
func collectLiveTreeNodeKeys(ctx context.Context, objects objectstore.Store, fallback ObjectReader, mark *objectGCMarkState) (bool, error) {
	emptyRootKey := treestore.Key(treestore.EmptyRootID())
	queue := make([]string, 0, len(mark.liveTreeKeys))
	enqueued := make(map[string]struct{}, len(mark.liveTreeKeys))
	for key := range mark.liveTreeKeys {
		if !isSafeSweepableTreeKey(key) {
			continue
		}
		queue = append(queue, key)
		enqueued[key] = struct{}{}
	}
	if len(queue) == 0 {
		return true, nil
	}
	sort.Strings(queue)

	if objects == nil && fallback == nil {
		for _, key := range queue {
			if key == emptyRootKey {
				continue
			}
			slog.Warn("aborting tree sweep: no object reader available to verify live tree node", "key", key)
			return false, nil
		}
		return true, nil
	}

	walkCtx, walkCancel := context.WithCancel(ctx)
	defer walkCancel()

	var (
		mu       sync.Mutex
		cond     = sync.NewCond(&mu)
		active   int
		aborted  bool
		fatalErr error
	)
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-walkCtx.Done():
			mu.Lock()
			cond.Broadcast()
			mu.Unlock()
		case <-stopWatch:
		}
	}()

	workers := min(objectGCTreeWalkConcurrency, len(queue))
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for len(queue) == 0 && active > 0 && !aborted && fatalErr == nil && walkCtx.Err() == nil {
					cond.Wait()
				}
				if aborted || fatalErr != nil || walkCtx.Err() != nil || (len(queue) == 0 && active == 0) {
					mu.Unlock()
					return
				}
				key := queue[len(queue)-1]
				queue = queue[:len(queue)-1]
				active++
				mu.Unlock()

				var (
					rc  io.ReadCloser
					err error
				)
				if objects != nil {
					rc, err = objects.Get(walkCtx, key, 0, 0)
					if err != nil && isObjectDeleteNotFound(err) && fallback != nil {
						rc, err = fallback.Get(walkCtx, key, 0, 0)
					}
				} else {
					rc, err = fallback.Get(walkCtx, key, 0, 0)
				}
				if err != nil {
					mu.Lock()
					active--
					if ctx.Err() != nil {
						if fatalErr == nil {
							fatalErr = ctx.Err()
						}
						walkCancel()
						cond.Broadcast()
						mu.Unlock()
						return
					}
					if key == emptyRootKey && isObjectDeleteNotFound(err) {
						if len(queue) > 0 || active == 0 {
							cond.Broadcast()
						}
						mu.Unlock()
						continue
					}
					if !aborted {
						slog.Warn("aborting tree sweep: failed to read live tree node", "key", key, "error", err)
						aborted = true
						walkCancel()
					}
					cond.Broadcast()
					mu.Unlock()
					return
				}
				raw, readErr := io.ReadAll(io.LimitReader(rc, maxTreeNodeBytes+1))
				_ = rc.Close()
				if readErr != nil || len(raw) > maxTreeNodeBytes {
					mu.Lock()
					active--
					if ctx.Err() != nil {
						if fatalErr == nil {
							fatalErr = ctx.Err()
						}
						walkCancel()
						cond.Broadcast()
						mu.Unlock()
						return
					}
					if !aborted {
						slog.Warn("aborting tree sweep: failed to load live tree node", "key", key, "error", readErr, "bytes", len(raw))
						aborted = true
						walkCancel()
					}
					cond.Broadcast()
					mu.Unlock()
					return
				}
				childTreeIDs, decErr := decodeTreeNodeChildIDs(raw)
				if decErr != nil {
					mu.Lock()
					active--
					if !aborted {
						slog.Warn("aborting tree sweep: failed to decode live tree node", "key", key, "error", decErr)
						aborted = true
						walkCancel()
					}
					cond.Broadcast()
					mu.Unlock()
					return
				}

				mu.Lock()
				active--
				for _, childID := range childTreeIDs {
					mark.markTreeID(childID)
					childKey := childID
					if !strings.HasPrefix(childKey, "trees/") {
						childKey = treestore.Key(childID)
					}
					if !isSafeSweepableTreeKey(childKey) {
						continue
					}
					if _, seen := enqueued[childKey]; !seen {
						enqueued[childKey] = struct{}{}
						queue = append(queue, childKey)
					}
				}
				if len(queue) > 0 || active == 0 {
					cond.Broadcast()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	close(stopWatch)
	if fatalErr != nil {
		return false, fatalErr
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if aborted {
		return false, nil
	}
	return true, nil
}

// decodeTreeNodeChildIDs validates a raw treestore object payload (v1 JSON or
// v2 binary leaf/internal Prolly-tree node) and returns all child tree IDs
// referenced by it (v2 internal ChunkTreeIDs or leaf directory entry TreeIDs).
func decodeTreeNodeChildIDs(data []byte) ([]string, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty tree node payload")
	}
	if len(data) >= len(treeV2Magic) && string(data[:len(treeV2Magic)]) == treeV2Magic {
		return decodeTreeV2ChildIDs(data)
	}
	trimmed := data
	for len(trimmed) > 0 && (trimmed[0] == ' ' || trimmed[0] == '\t' || trimmed[0] == '\r' || trimmed[0] == '\n') {
		trimmed = trimmed[1:]
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("unrecognized tree payload magic")
	}
	var node treestore.Node
	if err := json.Unmarshal(data, &node); err != nil {
		return nil, err
	}
	if node.Version != "" && node.Version != treeVersionV1 {
		return nil, fmt.Errorf("unsupported json tree version %q", node.Version)
	}
	var children []string
	for _, entry := range node.Entries {
		if entry.Kind == "directory" {
			if tid := strings.TrimSpace(entry.TreeID); tid != "" {
				children = append(children, tid)
			}
		}
	}
	return children, nil
}

func decodeTreeV2ChildIDs(data []byte) ([]string, error) {
	if len(data) < 5 {
		return nil, fmt.Errorf("truncated tree v2 header")
	}
	kind := data[4]
	rem := data[5:]
	switch kind {
	case treeV2NodeKindLeaf:
		return decodeTreeV2LeafChildIDs(rem)
	case treeV2NodeKindInt:
		return decodeTreeV2InternalChildIDs(rem)
	default:
		return nil, fmt.Errorf("unsupported tree v2 node kind %d", kind)
	}
}

func decodeTreeV2LeafChildIDs(rem []byte) ([]string, error) {
	count, rem, err := gcReadUvarint(rem)
	if err != nil {
		return nil, fmt.Errorf("tree v2 leaf count: %w", err)
	}
	if count > uint64(len(rem))/5 {
		return nil, fmt.Errorf("tree v2 leaf count %d exceeds payload length %d", count, len(rem))
	}
	var (
		prevName string
		children []string
	)
	for i := 0; i < int(count); i++ {
		var name string
		name, rem, err = gcReadLenString(rem)
		if err != nil {
			return nil, fmt.Errorf("tree v2 entry %d name: %w", i, err)
		}
		if i > 0 && name <= prevName {
			return nil, fmt.Errorf("tree v2 leaf entries out of order or duplicate at %q", name)
		}
		prevName = name
		if len(rem) < 1 {
			return nil, fmt.Errorf("tree v2 entry %d truncated kind", i)
		}
		kindByte := rem[0]
		rem = rem[1:]
		var entryKind string
		switch kindByte {
		case treeV2EntryKindFile:
			entryKind = "file"
		case treeV2EntryKindDir:
			entryKind = "directory"
		case treeV2EntryKindOther:
			entryKind, rem, err = gcReadLenString(rem)
			if err != nil {
				return nil, fmt.Errorf("tree v2 entry %d custom kind: %w", i, err)
			}
		default:
			return nil, fmt.Errorf("tree v2 entry %d unknown kind byte %d", i, kindByte)
		}
		var mode uint64
		mode, rem, err = gcReadUvarint(rem)
		if err != nil {
			return nil, fmt.Errorf("tree v2 entry %d mode: %w", i, err)
		}
		if mode > uint64(^uint32(0)) {
			return nil, fmt.Errorf("tree v2 entry %d mode overflow", i)
		}
		_, rem, err = gcReadVarint(rem)
		if err != nil {
			return nil, fmt.Errorf("tree v2 entry %d size: %w", i, err)
		}
		if len(rem) < 1 {
			return nil, fmt.Errorf("tree v2 entry %d truncated flags", i)
		}
		flags := rem[0]
		rem = rem[1:]
		if flags&^treeV2FlagKnownMask != 0 {
			return nil, fmt.Errorf("tree v2 entry %d unknown flags 0x%02x", i, flags)
		}
		var treeID string
		if flags&treeV2FlagHasTreeID != 0 {
			treeID, rem, err = gcReadDigestOrString(rem, flags&treeV2FlagTreeIDRaw32 != 0)
			if err != nil {
				return nil, fmt.Errorf("tree v2 entry %d tree_id: %w", i, err)
			}
		}
		if flags&treeV2FlagHasBlobID != 0 {
			_, rem, err = gcReadDigestOrString(rem, flags&treeV2FlagBlobIDRaw32 != 0)
			if err != nil {
				return nil, fmt.Errorf("tree v2 entry %d blob_id: %w", i, err)
			}
		}
		if flags&treeV2FlagHasContent != 0 {
			if flags&treeV2FlagContentEqB != 0 {
				if flags&treeV2FlagHasBlobID == 0 {
					return nil, fmt.Errorf("tree v2 entry %d sets content_hash==blob_id without blob_id", i)
				}
			} else {
				_, rem, err = gcReadDigestOrString(rem, flags&treeV2FlagContentRaw != 0)
				if err != nil {
					return nil, fmt.Errorf("tree v2 entry %d content_hash: %w", i, err)
				}
			}
		}
		if entryKind == "directory" {
			if tid := strings.TrimSpace(treeID); tid != "" {
				children = append(children, tid)
			}
		}
	}
	if len(rem) != 0 {
		return nil, fmt.Errorf("tree v2 leaf has %d trailing bytes", len(rem))
	}
	return children, nil
}

func decodeTreeV2InternalChildIDs(rem []byte) ([]string, error) {
	if len(rem) < 1 {
		return nil, fmt.Errorf("tree v2 internal truncated height")
	}
	height := rem[0]
	rem = rem[1:]
	if height == 0 {
		return nil, fmt.Errorf("tree v2 internal height must be >= 1")
	}
	totalEntries, rem, err := gcReadUvarint(rem)
	if err != nil {
		return nil, fmt.Errorf("tree v2 internal total entries: %w", err)
	}
	chunkCount, rem, err := gcReadUvarint(rem)
	if err != nil {
		return nil, fmt.Errorf("tree v2 internal chunk count: %w", err)
	}
	if chunkCount == 0 {
		return nil, fmt.Errorf("tree v2 internal has 0 chunks")
	}
	if chunkCount > uint64(len(rem))/35 {
		return nil, fmt.Errorf("tree v2 internal chunk count %d exceeds payload length %d", chunkCount, len(rem))
	}
	children := make([]string, 0, int(chunkCount))
	var (
		prevMaxName string
		sumEntries  uint64
	)
	for i := 0; i < int(chunkCount); i++ {
		var minName, maxName string
		minName, rem, err = gcReadLenString(rem)
		if err != nil {
			return nil, fmt.Errorf("tree v2 chunk %d min_name: %w", i, err)
		}
		maxName, rem, err = gcReadLenString(rem)
		if err != nil {
			return nil, fmt.Errorf("tree v2 chunk %d max_name: %w", i, err)
		}
		if minName == "" || maxName == "" || minName > maxName {
			return nil, fmt.Errorf("tree v2 chunk %d invalid range [%q, %q]", i, minName, maxName)
		}
		if i > 0 && minName <= prevMaxName {
			return nil, fmt.Errorf("tree v2 chunk %d overlaps previous chunk (%q <= %q)", i, minName, prevMaxName)
		}
		prevMaxName = maxName
		if len(rem) < sha256.Size {
			return nil, fmt.Errorf("tree v2 chunk %d truncated hash", i)
		}
		chunkID := "sha256:" + hex.EncodeToString(rem[:sha256.Size])
		rem = rem[sha256.Size:]
		var entryCount uint64
		entryCount, rem, err = gcReadUvarint(rem)
		if err != nil {
			return nil, fmt.Errorf("tree v2 chunk %d entry_count: %w", i, err)
		}
		if entryCount == 0 {
			return nil, fmt.Errorf("tree v2 chunk %d has zero entry_count", i)
		}
		if sumEntries+entryCount < sumEntries {
			return nil, fmt.Errorf("tree v2 internal entry_count overflow")
		}
		sumEntries += entryCount
		children = append(children, chunkID)
	}
	if len(rem) != 0 {
		return nil, fmt.Errorf("tree v2 internal has %d trailing bytes", len(rem))
	}
	if sumEntries != totalEntries {
		return nil, fmt.Errorf("tree v2 internal entry count mismatch: header=%d sum=%d", totalEntries, sumEntries)
	}
	return children, nil
}

func gcReadUvarint(b []byte) (uint64, []byte, error) {
	v, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, nil, fmt.Errorf("invalid uvarint")
	}
	return v, b[n:], nil
}

func gcReadVarint(b []byte) (int64, []byte, error) {
	v, n := binary.Varint(b)
	if n <= 0 {
		return 0, nil, fmt.Errorf("invalid varint")
	}
	return v, b[n:], nil
}

func gcReadLenString(b []byte) (string, []byte, error) {
	n, rem, err := gcReadUvarint(b)
	if err != nil {
		return "", nil, err
	}
	if n > uint64(len(rem)) {
		return "", nil, fmt.Errorf("string length %d exceeds remaining %d bytes", n, len(rem))
	}
	return string(rem[:int(n)]), rem[int(n):], nil
}

func gcReadDigestOrString(b []byte, raw32 bool) (string, []byte, error) {
	if raw32 {
		if len(b) < sha256.Size {
			return "", nil, fmt.Errorf("truncated 32-byte digest")
		}
		return "sha256:" + hex.EncodeToString(b[:sha256.Size]), b[sha256.Size:], nil
	}
	return gcReadLenString(b)
}
