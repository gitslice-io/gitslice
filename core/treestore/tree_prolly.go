package treestore

import (
	"context"
	"sort"
)

type dirMutationKind uint8

const (
	dirMutUpsert dirMutationKind = 1
	dirMutDelete dirMutationKind = 2
)

type dirEntryMutation struct {
	name  string
	kind  dirMutationKind
	entry Entry
}

type chunkSpanReplacement struct {
	oldStartMax string
	oldEndMax   string
	newPtrs     []ChunkPtr
}

// findEntryInTree looks up a direct child entry by name in treeID in O(log_B N)
// across v1 flat, v2 leaf, and v2 chunked internal nodes.
func (s *Store) findEntryInTree(ctx context.Context, treeID, name string) (Entry, bool, error) {
	node, err := s.readSharedNode(ctx, treeID)
	if err != nil {
		return Entry{}, false, err
	}
	return s.findEntryInNode(ctx, node, name)
}

func (s *Store) findEntryInNode(ctx context.Context, node Node, name string) (Entry, bool, error) {
	for node.isInternal() {
		idx := sort.Search(len(node.chunks), func(i int) bool {
			return node.chunks[i].MaxName >= name
		})
		if idx >= len(node.chunks) || name < node.chunks[idx].MinName {
			return Entry{}, false, nil
		}
		var err error
		node, err = s.readSharedNode(ctx, node.chunks[idx].ChunkTreeID)
		if err != nil {
			return Entry{}, false, err
		}
	}
	e, ok := findEntry(node.Entries, name)
	return e, ok, nil
}

// flattenNode materializes every Entry in node (leaf or chunked internal) in
// canonical sorted order, prefetching packed chunk locations in batches.
func (s *Store) flattenNode(ctx context.Context, node Node) ([]Entry, error) {
	if !node.isInternal() {
		return append([]Entry(nil), node.Entries...), nil
	}
	out := make([]Entry, 0, int(node.totalEntries))
	if err := s.appendFlattenedNode(ctx, node, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) appendFlattenedNode(ctx context.Context, node Node, dst *[]Entry) error {
	if !node.isInternal() {
		*dst = append(*dst, node.Entries...)
		return nil
	}
	s.prefetchChunkPtrs(ctx, node.chunks)
	for _, ch := range node.chunks {
		child, err := s.readSharedNode(ctx, ch.ChunkTreeID)
		if err != nil {
			return err
		}
		if err := s.appendFlattenedNode(ctx, child, dst); err != nil {
			return err
		}
	}
	return nil
}

// walkNodeEntriesAfter streams every Entry in node with Name > relAfter in
// canonical sorted order, seeking directly to the matching chunk in O(log_B N)
// without loading skipped chunks.
func (s *Store) walkNodeEntriesAfter(ctx context.Context, node Node, relAfter string, fn func(Entry) (bool, error)) (bool, error) {
	if !node.isInternal() {
		entries := node.Entries
		startIdx := 0
		if relAfter != "" {
			startIdx = sort.Search(len(entries), func(i int) bool {
				return entries[i].Name > relAfter
			})
		}
		for i := startIdx; i < len(entries); i++ {
			cont, err := fn(entries[i])
			if err != nil || !cont {
				return cont, err
			}
		}
		return true, nil
	}

	startChunk := 0
	if relAfter != "" {
		startChunk = sort.Search(len(node.chunks), func(i int) bool {
			return node.chunks[i].MaxName > relAfter
		})
	}
	for ci := startChunk; ci < len(node.chunks); ci++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		ch := node.chunks[ci]
		child, err := s.readSharedNode(ctx, ch.ChunkTreeID)
		if err != nil {
			return false, err
		}
		chunkAfter := ""
		if ci == startChunk && relAfter != "" && relAfter >= ch.MinName {
			chunkAfter = relAfter
		}
		cont, err := s.walkNodeEntriesAfter(ctx, child, chunkAfter, fn)
		if err != nil || !cont {
			return cont, err
		}
	}
	return true, nil
}

// walkNodeEntries streams every Entry in node in sorted order lazily, stopping
// immediately when fn returns cont=false without loading remaining chunks.
func (s *Store) walkNodeEntries(ctx context.Context, node Node, fn func(Entry) (bool, error)) (bool, error) {
	return s.walkNodeEntriesAfter(ctx, node, "", fn)
}

func (s *Store) prefetchTreeIDs(ctx context.Context, treeIDs []string) {
	if len(treeIDs) <= 1 {
		return
	}
	pf, ok := s.objects.(interface {
		PrefetchLocations(context.Context, []string) error
	})
	if !ok {
		return
	}
	keys := make([]string, 0, len(treeIDs))
	for _, id := range treeIDs {
		if id == "" || id == EmptyRootID() {
			continue
		}
		if s.staged != nil {
			if _, ok := s.staged[id]; ok {
				continue
			}
		}
		if s.nodes != nil && s.nodes.contains(id) {
			continue
		}
		keys = append(keys, Key(id))
	}
	if len(keys) > 1 {
		_ = pf.PrefetchLocations(ctx, keys)
	}
}

func (s *Store) prefetchChunkPtrs(ctx context.Context, chunks []ChunkPtr) {
	if len(chunks) <= 1 {
		return
	}
	ids := make([]string, len(chunks))
	for i := range chunks {
		ids[i] = chunks[i].ChunkTreeID
	}
	s.prefetchTreeIDs(ctx, ids)
}

// writeDirectoryEntries persists a complete sorted directory entry slice in the
// store's configured format (v1 JSON, v2 flat leaf, or v2 chunked Prolly-tree).
func (s *Store) writeDirectoryEntries(ctx context.Context, entries []Entry) (string, error) {
	sortEntries(entries)
	if len(entries) == 0 {
		return s.writeV1Node(ctx, nil)
	}
	cfg := s.config()
	if cfg.treeFormat == TreeFormatV1 || len(entries) <= cfg.maxFlatLeafEntries {
		if cfg.treeFormat == TreeFormatV2 {
			return s.writeV2LeafNode(ctx, entries)
		}
		return s.writeV1Node(ctx, entries)
	}
	return s.buildProllyTreeFromEntries(ctx, entries)
}

func (s *Store) writeV2LeafChunkPtr(ctx context.Context, entries []Entry) (ChunkPtr, error) {
	id, err := s.writeV2LeafNode(ctx, entries)
	if err != nil {
		return ChunkPtr{}, err
	}
	return ChunkPtr{
		MinName:     entries[0].Name,
		MaxName:     entries[len(entries)-1].Name,
		ChunkTreeID: id,
		EntryCount:  uint64(len(entries)),
	}, nil
}

func (s *Store) writeV2InternalChunkPtr(ctx context.Context, height uint8, chunks []ChunkPtr) (ChunkPtr, error) {
	id, total, err := s.writeV2InternalNode(ctx, height, chunks)
	if err != nil {
		return ChunkPtr{}, err
	}
	return ChunkPtr{
		MinName:     chunks[0].MinName,
		MaxName:     chunks[len(chunks)-1].MaxName,
		ChunkTreeID: id,
		EntryCount:  total,
	}, nil
}

func (s *Store) buildProllyTreeFromEntries(ctx context.Context, entries []Entry) (string, error) {
	cfg := s.config()
	var ptrs []ChunkPtr
	start := 0
	for i := 0; i < len(entries); i++ {
		if cfg.isBoundary(0, entries[i].Name, i-start+1) {
			ptr, err := s.writeV2LeafChunkPtr(ctx, entries[start:i+1])
			if err != nil {
				return "", err
			}
			ptrs = append(ptrs, ptr)
			start = i + 1
		}
	}
	if start < len(entries) {
		ptr, err := s.writeV2LeafChunkPtr(ctx, entries[start:])
		if err != nil {
			return "", err
		}
		ptrs = append(ptrs, ptr)
	}

	height := uint8(1)
	for len(ptrs) > cfg.maxChunkEntries {
		var parents []ChunkPtr
		pStart := 0
		for i := 0; i < len(ptrs); i++ {
			if cfg.isBoundary(height, ptrs[i].MaxName, i-pStart+1) {
				p, err := s.writeV2InternalChunkPtr(ctx, height, ptrs[pStart:i+1])
				if err != nil {
					return "", err
				}
				parents = append(parents, p)
				pStart = i + 1
			}
		}
		if pStart < len(ptrs) {
			p, err := s.writeV2InternalChunkPtr(ctx, height, ptrs[pStart:])
			if err != nil {
				return "", err
			}
			parents = append(parents, p)
		}
		ptrs = parents
		height++
	}
	rootID, _, err := s.writeV2InternalNode(ctx, height, ptrs)
	return rootID, err
}

// applyDirMutations applies sorted, deduplicated single-level entry mutations to
// directory node (flat v1/v2 or chunked v2 Prolly-tree of any height) in
// O(K * log_B N) chunk rewrites while preserving bit-for-bit history-independent
// TreeIDs identical to building from scratch.
func (s *Store) applyDirMutations(ctx context.Context, treeID string, node Node, muts []dirEntryMutation) (string, int, error) {
	if len(muts) == 0 {
		return treeID, node.entryCount(), nil
	}
	sortDirMutations(muts)
	cfg := s.config()

	if !node.isInternal() {
		merged := mergeEntriesWithMutations(node.Entries, muts)
		if entriesEqual(node.Entries, merged) {
			return treeID, len(merged), nil
		}
		newID, err := s.writeDirectoryEntries(ctx, merged)
		if err != nil {
			return "", 0, err
		}
		return newID, len(merged), nil
	}

	// If explicitly forced back to legacy v1 format, flatten and write v1 JSON.
	if cfg.treeFormat == TreeFormatV1 {
		flat, err := s.flattenNode(ctx, node)
		if err != nil {
			return "", 0, err
		}
		merged := mergeEntriesWithMutations(flat, muts)
		newID, err := s.writeDirectoryEntries(ctx, merged)
		if err != nil {
			return "", 0, err
		}
		return newID, len(merged), nil
	}

	// Fast path for height-1 Prolly trees (directories up to ~500k entries).
	if node.height == 1 {
		newPtrs, changed, err := s.mutateLeafChunksFlat(ctx, node.chunks, muts)
		if err != nil {
			return "", 0, err
		}
		if !changed {
			return treeID, int(node.totalEntries), nil
		}
		return s.finishProllyRoot(ctx, 1, newPtrs)
	}

	// General multi-level path (height >= 2): update level 0 via cursor, then
	// propagate disjoint chunk-span replacements up through levels 1..H-1.
	repls, err := s.mutateLeafChunksCursor(ctx, node, muts)
	if err != nil {
		return "", 0, err
	}
	if len(repls) == 0 {
		return treeID, int(node.totalEntries), nil
	}
	for level := uint8(1); level < node.height; level++ {
		repls, err = s.propagateInternalReplacements(ctx, node, level, repls)
		if err != nil {
			return "", 0, err
		}
		if len(repls) == 0 {
			return treeID, int(node.totalEntries), nil
		}
	}
	newRootPtrs := spliceChunkReplacements(node.chunks, repls)
	return s.finishProllyRoot(ctx, node.height, newRootPtrs)
}

func (s *Store) mutateLeafChunksFlat(ctx context.Context, ptrs []ChunkPtr, muts []dirEntryMutation) ([]ChunkPtr, bool, error) {
	cfg := s.config()
	outPtrs := make([]ChunkPtr, 0, len(ptrs))
	changed := false
	mutIdx := 0
	ci := 0

	for mutIdx < len(muts) {
		target := ci + sort.Search(len(ptrs)-ci, func(off int) bool {
			return ptrs[ci+off].MaxName >= muts[mutIdx].name
		})
		if target >= len(ptrs) {
			target = len(ptrs) - 1
		}
		outPtrs = append(outPtrs, ptrs[ci:target]...)
		ci = target

		var pending []Entry
		for ci < len(ptrs) {
			ch := ptrs[ci]
			isLast := ci == len(ptrs)-1
			mutEnd := mutIdx
			if isLast {
				mutEnd = len(muts)
			} else {
				for mutEnd < len(muts) && muts[mutEnd].name <= ch.MaxName {
					mutEnd++
				}
			}
			chunkMuts := muts[mutIdx:mutEnd]
			mutIdx = mutEnd

			leafNode, err := s.readSharedNode(ctx, ch.ChunkTreeID)
			if err != nil {
				return nil, false, err
			}
			merged := mergeEntriesWithMutations(leafNode.Entries, chunkMuts)

			if len(pending) == 0 && entriesEqual(leafNode.Entries, merged) {
				outPtrs = append(outPtrs, ch)
				ci++
				break
			}
			changed = true

			if len(pending) == 0 {
				pending = merged
			} else {
				pending = append(pending, merged...)
			}

			start := 0
			for j := 0; j < len(pending); j++ {
				if cfg.isBoundary(0, pending[j].Name, j-start+1) {
					ptr, err := s.writeV2LeafChunkPtr(ctx, pending[start:j+1])
					if err != nil {
						return nil, false, err
					}
					outPtrs = append(outPtrs, ptr)
					start = j + 1
				}
			}
			if start == len(pending) {
				pending = nil
			} else if start > 0 {
				pending = append([]Entry(nil), pending[start:]...)
			}
			ci++

			if len(pending) == 0 {
				break
			}
		}

		if len(pending) > 0 {
			ptr, err := s.writeV2LeafChunkPtr(ctx, pending)
			if err != nil {
				return nil, false, err
			}
			outPtrs = append(outPtrs, ptr)
			changed = true
		}
	}
	outPtrs = append(outPtrs, ptrs[ci:]...)
	return outPtrs, changed, nil
}

type levelCursorFrame struct {
	node Node
	idx  int
}

// levelCursor traverses ChunkPtrs at a fixed targetHeight (0 = leaf chunks,
// 1 = height-1 internal chunks, ...) inside a multi-level Prolly-tree.
type levelCursor struct {
	store        *Store
	root         Node
	targetHeight uint8
	frames       []levelCursorFrame
	ok           bool
}

func newLevelCursor(store *Store, root Node, targetHeight uint8) *levelCursor {
	return &levelCursor{
		store:        store,
		root:         root,
		targetHeight: targetHeight,
		frames:       make([]levelCursorFrame, 0, int(root.height-targetHeight)),
	}
}

func (c *levelCursor) seek(ctx context.Context, key string) error {
	c.frames = c.frames[:0]
	c.ok = false
	node := c.root
	for {
		if !node.isInternal() || len(node.chunks) == 0 {
			return nil
		}
		idx := sort.Search(len(node.chunks), func(i int) bool {
			return node.chunks[i].MaxName >= key
		})
		if idx >= len(node.chunks) {
			idx = len(node.chunks) - 1
		}
		c.frames = append(c.frames, levelCursorFrame{node: node, idx: idx})
		if node.height-1 == c.targetHeight {
			c.ok = true
			return nil
		}
		var err error
		node, err = c.store.readSharedNode(ctx, node.chunks[idx].ChunkTreeID)
		if err != nil {
			return err
		}
	}
}

func (c *levelCursor) valid() bool {
	return c.ok && len(c.frames) > 0
}

func (c *levelCursor) current() ChunkPtr {
	top := &c.frames[len(c.frames)-1]
	return top.node.chunks[top.idx]
}

func (c *levelCursor) isLast() bool {
	if !c.valid() {
		return true
	}
	for i := range c.frames {
		if c.frames[i].idx != len(c.frames[i].node.chunks)-1 {
			return false
		}
	}
	return true
}

func (c *levelCursor) next(ctx context.Context) error {
	if !c.valid() {
		return nil
	}
	for len(c.frames) > 0 {
		top := &c.frames[len(c.frames)-1]
		if top.idx+1 < len(top.node.chunks) {
			top.idx++
			node := top.node
			for node.height-1 > c.targetHeight {
				cur := &c.frames[len(c.frames)-1]
				child, err := c.store.readSharedNode(ctx, cur.node.chunks[cur.idx].ChunkTreeID)
				if err != nil {
					c.ok = false
					return err
				}
				c.frames = append(c.frames, levelCursorFrame{node: child, idx: 0})
				node = child
			}
			c.ok = true
			return nil
		}
		c.frames = c.frames[:len(c.frames)-1]
	}
	c.ok = false
	return nil
}

func (s *Store) mutateLeafChunksCursor(ctx context.Context, root Node, muts []dirEntryMutation) ([]chunkSpanReplacement, error) {
	cfg := s.config()
	cur := newLevelCursor(s, root, 0)
	var replacements []chunkSpanReplacement
	mutIdx := 0

	for mutIdx < len(muts) {
		if err := cur.seek(ctx, muts[mutIdx].name); err != nil {
			return nil, err
		}
		if !cur.valid() {
			break
		}
		firstChunk := cur.current()
		oldStartMax := firstChunk.MaxName
		oldEndMax := firstChunk.MaxName
		var emitted []ChunkPtr
		var pending []Entry

		for cur.valid() {
			ch := cur.current()
			oldEndMax = ch.MaxName
			isLast := cur.isLast()

			mutEnd := mutIdx
			if isLast {
				mutEnd = len(muts)
			} else {
				for mutEnd < len(muts) && muts[mutEnd].name <= ch.MaxName {
					mutEnd++
				}
			}
			chunkMuts := muts[mutIdx:mutEnd]
			mutIdx = mutEnd

			leafNode, err := s.readSharedNode(ctx, ch.ChunkTreeID)
			if err != nil {
				return nil, err
			}
			merged := mergeEntriesWithMutations(leafNode.Entries, chunkMuts)

			if len(pending) == 0 && entriesEqual(leafNode.Entries, merged) {
				emitted = append(emitted, ch)
				break
			}

			if len(pending) == 0 {
				pending = merged
			} else {
				pending = append(pending, merged...)
			}

			start := 0
			for j := 0; j < len(pending); j++ {
				if cfg.isBoundary(0, pending[j].Name, j-start+1) {
					ptr, err := s.writeV2LeafChunkPtr(ctx, pending[start:j+1])
					if err != nil {
						return nil, err
					}
					emitted = append(emitted, ptr)
					start = j + 1
				}
			}
			if start == len(pending) {
				pending = nil
			} else if start > 0 {
				pending = append([]Entry(nil), pending[start:]...)
			}

			if len(pending) == 0 {
				break
			}
			if isLast {
				ptr, err := s.writeV2LeafChunkPtr(ctx, pending)
				if err != nil {
					return nil, err
				}
				emitted = append(emitted, ptr)
				pending = nil
				break
			}
			if err := cur.next(ctx); err != nil {
				return nil, err
			}
		}

		if oldStartMax == oldEndMax && len(emitted) == 1 && emitted[0] == firstChunk {
			continue
		}
		replacements = append(replacements, chunkSpanReplacement{
			oldStartMax: oldStartMax,
			oldEndMax:   oldEndMax,
			newPtrs:     emitted,
		})
	}
	return replacements, nil
}

func (s *Store) propagateInternalReplacements(
	ctx context.Context,
	root Node,
	level uint8,
	childRepls []chunkSpanReplacement,
) ([]chunkSpanReplacement, error) {
	cfg := s.config()
	cur := newLevelCursor(s, root, level)
	var outRepls []chunkSpanReplacement
	replIdx := 0

	for replIdx < len(childRepls) {
		if err := cur.seek(ctx, childRepls[replIdx].oldStartMax); err != nil {
			return nil, err
		}
		if !cur.valid() {
			break
		}
		firstChunk := cur.current()
		oldStartMax := firstChunk.MaxName
		oldEndMax := firstChunk.MaxName
		var emitted []ChunkPtr
		var pending []ChunkPtr

		for cur.valid() {
			ch := cur.current()
			oldEndMax = ch.MaxName
			isLast := cur.isLast()

			intNode, err := s.readSharedNode(ctx, ch.ChunkTreeID)
			if err != nil {
				return nil, err
			}

			for _, p := range intNode.chunks {
				if replIdx < len(childRepls) {
					r := &childRepls[replIdx]
					if p.MaxName < r.oldStartMax {
						pending = append(pending, p)
						continue
					}
					if p.MaxName >= r.oldStartMax && p.MaxName <= r.oldEndMax {
						if p.MaxName == r.oldEndMax {
							pending = append(pending, r.newPtrs...)
							replIdx++
						}
						continue
					}
				}
				pending = append(pending, p)
			}

			// If a child replacement started in or before this node and finishes
			// in a subsequent sibling node, keep consuming before checking resync.
			inSpan := replIdx < len(childRepls) && childRepls[replIdx].oldStartMax <= ch.MaxName

			start := 0
			for j := 0; j < len(pending); j++ {
				if cfg.isBoundary(level, pending[j].MaxName, j-start+1) {
					ptr, err := s.writeV2InternalChunkPtr(ctx, level, pending[start:j+1])
					if err != nil {
						return nil, err
					}
					emitted = append(emitted, ptr)
					start = j + 1
				}
			}
			if start == len(pending) {
				pending = nil
			} else if start > 0 {
				pending = append([]ChunkPtr(nil), pending[start:]...)
			}

			if !inSpan && len(pending) == 0 {
				break
			}
			if isLast {
				if len(pending) > 0 {
					ptr, err := s.writeV2InternalChunkPtr(ctx, level, pending)
					if err != nil {
						return nil, err
					}
					emitted = append(emitted, ptr)
					pending = nil
				}
				break
			}
			if err := cur.next(ctx); err != nil {
				return nil, err
			}
		}

		if oldStartMax == oldEndMax && len(emitted) == 1 && emitted[0] == firstChunk {
			continue
		}
		outRepls = append(outRepls, chunkSpanReplacement{
			oldStartMax: oldStartMax,
			oldEndMax:   oldEndMax,
			newPtrs:     emitted,
		})
	}
	return outRepls, nil
}

func spliceChunkReplacements(chunks []ChunkPtr, repls []chunkSpanReplacement) []ChunkPtr {
	if len(repls) == 0 {
		return chunks
	}
	out := make([]ChunkPtr, 0, len(chunks))
	replIdx := 0
	for _, p := range chunks {
		if replIdx < len(repls) {
			r := &repls[replIdx]
			if p.MaxName < r.oldStartMax {
				out = append(out, p)
				continue
			}
			if p.MaxName >= r.oldStartMax && p.MaxName <= r.oldEndMax {
				if p.MaxName == r.oldEndMax {
					out = append(out, r.newPtrs...)
					replIdx++
				}
				continue
			}
		}
		out = append(out, p)
	}
	return out
}

func (s *Store) finishProllyRoot(ctx context.Context, height uint8, ptrs []ChunkPtr) (string, int, error) {
	cfg := s.config()
	var totalEntries uint64
	for i := range ptrs {
		totalEntries += ptrs[i].EntryCount
	}
	if totalEntries == 0 {
		id, err := s.writeV1Node(ctx, nil)
		return id, 0, err
	}
	if totalEntries <= uint64(cfg.maxFlatLeafEntries) {
		tmp := Node{
			Version:      treeVersionV2,
			nodeKind:     nodeKindInternal,
			height:       height,
			totalEntries: totalEntries,
			chunks:       ptrs,
		}
		flat, err := s.flattenNode(ctx, tmp)
		if err != nil {
			return "", 0, err
		}
		id, err := s.writeDirectoryEntries(ctx, flat)
		return id, len(flat), err
	}

	// Collapse height while all grandchildren fit inside a single root node.
	for height > 1 {
		if (len(ptrs)-1)*cfg.minChunkEntries+1 > cfg.maxChunkEntries {
			break
		}
		var merged []ChunkPtr
		fits := true
		for _, p := range ptrs {
			child, err := s.readSharedNode(ctx, p.ChunkTreeID)
			if err != nil {
				return "", 0, err
			}
			if len(merged)+len(child.chunks) > cfg.maxChunkEntries {
				fits = false
				break
			}
			merged = append(merged, child.chunks...)
		}
		if !fits {
			break
		}
		ptrs = merged
		height--
	}

	// Grow height while root pointer count exceeds maxChunkEntries.
	for len(ptrs) > cfg.maxChunkEntries {
		var parents []ChunkPtr
		start := 0
		for j := 0; j < len(ptrs); j++ {
			if cfg.isBoundary(height, ptrs[j].MaxName, j-start+1) {
				p, err := s.writeV2InternalChunkPtr(ctx, height, ptrs[start:j+1])
				if err != nil {
					return "", 0, err
				}
				parents = append(parents, p)
				start = j + 1
			}
		}
		if start < len(ptrs) {
			p, err := s.writeV2InternalChunkPtr(ctx, height, ptrs[start:])
			if err != nil {
				return "", 0, err
			}
			parents = append(parents, p)
		}
		ptrs = parents
		height++
	}

	rootID, total, err := s.writeV2InternalNode(ctx, height, ptrs)
	return rootID, int(total), err
}

func sortDirMutations(muts []dirEntryMutation) {
	for i := 1; i < len(muts); i++ {
		if muts[i].name < muts[i-1].name {
			sort.Slice(muts, func(a, b int) bool { return muts[a].name < muts[b].name })
			return
		}
	}
}

func mergeEntriesWithMutations(entries []Entry, muts []dirEntryMutation) []Entry {
	if len(muts) == 0 {
		return entries
	}
	out := make([]Entry, 0, len(entries)+len(muts))
	ei, mi := 0, 0
	for ei < len(entries) && mi < len(muts) {
		e := entries[ei]
		m := muts[mi]
		switch {
		case e.Name < m.name:
			out = append(out, e)
			ei++
		case e.Name > m.name:
			if m.kind == dirMutUpsert {
				out = append(out, m.entry)
			}
			mi++
		default: // e.Name == m.name
			if m.kind == dirMutUpsert {
				out = append(out, m.entry)
			}
			ei++
			mi++
		}
	}
	if ei < len(entries) {
		out = append(out, entries[ei:]...)
	}
	for ; mi < len(muts); mi++ {
		if muts[mi].kind == dirMutUpsert {
			out = append(out, muts[mi].entry)
		}
	}
	return out
}

func entriesEqual(a, b []Entry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
