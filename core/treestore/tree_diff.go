package treestore

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
)

type diffPair struct {
	oldID, newID, path string
}

// DiffTree returns what changed under p from oldRootTreeID to newRootTreeID,
// as ListTree would list it: changed holds every entry of the new listing
// that the old one lacks or differs in (kind, mode, content), and removed the
// paths of the old listing the new one lacks, topmost only (a removed
// directory stands for everything under it). A path whose kind changed is in
// both. Directories and v2 Prolly-tree chunks whose tree id is the same on
// both sides are not read, so the cost follows the change, not the size of the
// tree or directory.
//
// ok is false when p is not a directory on both sides (missing, or a file);
// the caller then compares the two listings itself.
func (s *Store) DiffTree(ctx context.Context, oldRootTreeID, newRootTreeID, p string) (changed []TreeEntry, removed []string, ok bool, err error) {
	parts, err := splitPath(p)
	if err != nil {
		return nil, nil, false, err
	}
	start := diffPair{oldID: oldRootTreeID, newID: newRootTreeID}
	if len(parts) > 0 {
		oldEntry, oldErr := s.entryAt(ctx, oldRootTreeID, parts)
		newEntry, newErr := s.entryAt(ctx, newRootTreeID, parts)
		for _, e := range []error{oldErr, newErr} {
			if e != nil && !errors.Is(e, ErrNotFound) {
				return nil, nil, false, e
			}
		}
		if oldErr != nil || newErr != nil || oldEntry.Kind != "directory" || newEntry.Kind != "directory" {
			return nil, nil, false, nil
		}
		start = diffPair{oldID: oldEntry.TreeID, newID: newEntry.TreeID, path: "/" + strings.Join(parts, "/")}
	}
	var mu sync.Mutex
	level := []diffPair{start}
	for len(level) > 0 {
		prefetchIDs := make([]string, 0, len(level)*2)
		for _, d := range level {
			if d.oldID == d.newID {
				continue
			}
			if d.oldID != "" {
				prefetchIDs = append(prefetchIDs, d.oldID)
			}
			if d.newID != "" {
				prefetchIDs = append(prefetchIDs, d.newID)
			}
		}
		s.prefetchTreeIDs(ctx, prefetchIDs)

		var next []diffPair
		group, groupCtx := errgroup.WithContext(ctx)
		group.SetLimit(treeListConcurrency)
		for _, d := range level {
			d := d
			if d.oldID == d.newID {
				continue
			}
			group.Go(func() error {
				var oldNode Node
				if d.oldID != "" {
					var err error
					oldNode, err = s.readSharedNode(groupCtx, d.oldID)
					if err != nil {
						return err
					}
				}
				newNode, err := s.readSharedNode(groupCtx, d.newID)
				if err != nil {
					return err
				}
				dirChanged, dirRemoved, children, err := s.diffDirNodes(groupCtx, oldNode, newNode, d.path)
				if err != nil {
					return err
				}
				mu.Lock()
				changed = append(changed, dirChanged...)
				removed = append(removed, dirRemoved...)
				next = append(next, children...)
				mu.Unlock()
				return nil
			})
		}
		if err := group.Wait(); err != nil {
			return nil, nil, false, err
		}
		level = next
	}
	sort.Slice(changed, func(i, j int) bool { return changed[i].Path < changed[j].Path })
	sort.Strings(removed)
	return changed, removed, true, nil
}

func (s *Store) diffDirNodes(ctx context.Context, oldNode, newNode Node, dirPath string) (changed []TreeEntry, removed []string, children []diffPair, err error) {
	if !oldNode.isInternal() && !newNode.isInternal() {
		return diffFlatEntries(oldNode.Entries, newNode.Entries, dirPath), diffFlatRemoved(oldNode.Entries, newNode.Entries, dirPath), diffFlatChildren(oldNode.Entries, newNode.Entries, dirPath), nil
	}
	if oldNode.isInternal() && newNode.isInternal() && oldNode.height == newNode.height {
		// Batch-prefetch differing top-level chunk keys before streaming.
		s.prefetchDifferingChunks(ctx, oldNode.chunks, newNode.chunks)
	}
	return s.diffProllyNodes(ctx, oldNode, newNode, dirPath)
}

func diffFlatEntries(oldEntries, newEntries []Entry, dirPath string) []TreeEntry {
	var out []TreeEntry
	oi, ni := 0, 0
	for oi < len(oldEntries) && ni < len(newEntries) {
		oe, ne := oldEntries[oi], newEntries[ni]
		switch {
		case oe.Name < ne.Name:
			oi++
		case ne.Name < oe.Name:
			out = append(out, treeEntryFromNodeEntry(dirPath+"/"+ne.Name, ne))
			ni++
		default:
			if oe.Kind == "directory" && ne.Kind == "directory" {
				// Directory changes are reported via child diffs, not the dir entry itself.
			} else if oe.Kind != ne.Kind || oe.Mode != ne.Mode || oe.ContentHash != ne.ContentHash || oe.BlobID != ne.BlobID || oe.Size != ne.Size {
				out = append(out, treeEntryFromNodeEntry(dirPath+"/"+ne.Name, ne))
			}
			oi++
			ni++
		}
	}
	for ; ni < len(newEntries); ni++ {
		ne := newEntries[ni]
		out = append(out, treeEntryFromNodeEntry(dirPath+"/"+ne.Name, ne))
	}
	return out
}

func diffFlatRemoved(oldEntries, newEntries []Entry, dirPath string) []string {
	var out []string
	oi, ni := 0, 0
	for oi < len(oldEntries) && ni < len(newEntries) {
		oe, ne := oldEntries[oi], newEntries[ni]
		switch {
		case oe.Name < ne.Name:
			out = append(out, dirPath+"/"+oe.Name)
			oi++
		case ne.Name < oe.Name:
			ni++
		default:
			if oe.Kind != ne.Kind {
				out = append(out, dirPath+"/"+oe.Name)
			}
			oi++
			ni++
		}
	}
	for ; oi < len(oldEntries); oi++ {
		out = append(out, dirPath+"/"+oldEntries[oi].Name)
	}
	return out
}

func diffFlatChildren(oldEntries, newEntries []Entry, dirPath string) []diffPair {
	var out []diffPair
	oi, ni := 0, 0
	for oi < len(oldEntries) && ni < len(newEntries) {
		oe, ne := oldEntries[oi], newEntries[ni]
		switch {
		case oe.Name < ne.Name:
			oi++
		case ne.Name < oe.Name:
			if ne.Kind == "directory" {
				out = append(out, diffPair{newID: ne.TreeID, path: dirPath + "/" + ne.Name})
			}
			ni++
		default:
			if oe.Kind == "directory" && ne.Kind == "directory" {
				if oe.TreeID != ne.TreeID {
					out = append(out, diffPair{oldID: oe.TreeID, newID: ne.TreeID, path: dirPath + "/" + ne.Name})
				}
			} else if ne.Kind == "directory" {
				out = append(out, diffPair{newID: ne.TreeID, path: dirPath + "/" + ne.Name})
			}
			oi++
			ni++
		}
	}
	for ; ni < len(newEntries); ni++ {
		ne := newEntries[ni]
		if ne.Kind == "directory" {
			out = append(out, diffPair{newID: ne.TreeID, path: dirPath + "/" + ne.Name})
		}
	}
	return out
}

func (s *Store) prefetchDifferingChunks(ctx context.Context, oldChunks, newChunks []ChunkPtr) {
	oldSet := make(map[string]struct{}, len(oldChunks))
	for i := range oldChunks {
		oldSet[oldChunks[i].ChunkTreeID] = struct{}{}
	}
	newSet := make(map[string]struct{}, len(newChunks))
	for i := range newChunks {
		newSet[newChunks[i].ChunkTreeID] = struct{}{}
	}
	var ids []string
	for i := range oldChunks {
		if _, same := newSet[oldChunks[i].ChunkTreeID]; !same {
			ids = append(ids, oldChunks[i].ChunkTreeID)
		}
	}
	for i := range newChunks {
		if _, same := oldSet[newChunks[i].ChunkTreeID]; !same {
			ids = append(ids, newChunks[i].ChunkTreeID)
		}
	}
	s.prefetchTreeIDs(ctx, ids)
}

type diffCursorFrame struct {
	node Node
	idx  int
}

type prollyCursor struct {
	store  *Store
	frames []diffCursorFrame
}

func newProllyCursor(store *Store, root Node) *prollyCursor {
	c := &prollyCursor{store: store}
	if root.isInternal() && len(root.chunks) > 0 {
		c.frames = append(c.frames, diffCursorFrame{node: root, idx: 0})
	} else if !root.isInternal() && len(root.Entries) > 0 {
		c.frames = append(c.frames, diffCursorFrame{node: root, idx: 0})
	}
	return c
}

func (c *prollyCursor) valid() bool {
	return len(c.frames) > 0
}

func (c *prollyCursor) isChunk() bool {
	return c.frames[len(c.frames)-1].node.isInternal()
}

func (c *prollyCursor) currentChunk() ChunkPtr {
	top := &c.frames[len(c.frames)-1]
	return top.node.chunks[top.idx]
}

func (c *prollyCursor) currentEntry() Entry {
	top := &c.frames[len(c.frames)-1]
	return top.node.Entries[top.idx]
}

func (c *prollyCursor) chunkChildHeight() uint8 {
	return c.frames[len(c.frames)-1].node.height - 1
}

func (c *prollyCursor) minKey() string {
	if c.isChunk() {
		return c.currentChunk().MinName
	}
	return c.currentEntry().Name
}

func (c *prollyCursor) maxKey() string {
	if c.isChunk() {
		return c.currentChunk().MaxName
	}
	return c.currentEntry().Name
}

func (c *prollyCursor) advance() {
	for len(c.frames) > 0 {
		top := &c.frames[len(c.frames)-1]
		top.idx++
		limit := len(top.node.Entries)
		if top.node.isInternal() {
			limit = len(top.node.chunks)
		}
		if top.idx < limit {
			return
		}
		c.frames = c.frames[:len(c.frames)-1]
	}
}

func (c *prollyCursor) expand(ctx context.Context) error {
	ch := c.currentChunk()
	child, err := c.store.readSharedNode(ctx, ch.ChunkTreeID)
	if err != nil {
		return err
	}
	if child.isInternal() && len(child.chunks) > 0 {
		c.frames = append(c.frames, diffCursorFrame{node: child, idx: 0})
		return nil
	}
	if !child.isInternal() && len(child.Entries) > 0 {
		c.frames = append(c.frames, diffCursorFrame{node: child, idx: 0})
		return nil
	}
	c.advance()
	return nil
}

func emitAddedEntry(e Entry, dirPath string, changed *[]TreeEntry, children *[]diffPair) {
	childPath := dirPath + "/" + e.Name
	*changed = append(*changed, treeEntryFromNodeEntry(childPath, e))
	if e.Kind == "directory" {
		*children = append(*children, diffPair{newID: e.TreeID, path: childPath})
	}
}

func (s *Store) emitAddedChunk(ctx context.Context, ch ChunkPtr, dirPath string, changed *[]TreeEntry, children *[]diffPair) error {
	node, err := s.readSharedNode(ctx, ch.ChunkTreeID)
	if err != nil {
		return err
	}
	_, err = s.walkNodeEntries(ctx, node, func(e Entry) (bool, error) {
		emitAddedEntry(e, dirPath, changed, children)
		return true, nil
	})
	return err
}

func (s *Store) emitRemovedChunk(ctx context.Context, ch ChunkPtr, dirPath string, removed *[]string) error {
	node, err := s.readSharedNode(ctx, ch.ChunkTreeID)
	if err != nil {
		return err
	}
	_, err = s.walkNodeEntries(ctx, node, func(e Entry) (bool, error) {
		*removed = append(*removed, dirPath+"/"+e.Name)
		return true, nil
	})
	return err
}

func (s *Store) diffProllyNodes(ctx context.Context, oldNode, newNode Node, dirPath string) (dirChanged []TreeEntry, dirRemoved []string, children []diffPair, err error) {
	oldCur := newProllyCursor(s, oldNode)
	newCur := newProllyCursor(s, newNode)

	for oldCur.valid() || newCur.valid() {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		if !oldCur.valid() {
			if newCur.isChunk() {
				if err := s.emitAddedChunk(ctx, newCur.currentChunk(), dirPath, &dirChanged, &children); err != nil {
					return nil, nil, nil, err
				}
			} else {
				emitAddedEntry(newCur.currentEntry(), dirPath, &dirChanged, &children)
			}
			newCur.advance()
			continue
		}
		if !newCur.valid() {
			if oldCur.isChunk() {
				if err := s.emitRemovedChunk(ctx, oldCur.currentChunk(), dirPath, &dirRemoved); err != nil {
					return nil, nil, nil, err
				}
			} else {
				dirRemoved = append(dirRemoved, dirPath+"/"+oldCur.currentEntry().Name)
			}
			oldCur.advance()
			continue
		}

		// Skip identical subtrees/chunks in O(1) with zero object reads.
		if oldCur.isChunk() && newCur.isChunk() && oldCur.currentChunk().ChunkTreeID == newCur.currentChunk().ChunkTreeID {
			oldCur.advance()
			newCur.advance()
			continue
		}

		// Disjoint key ranges: consume the strictly earlier item without reading the other side.
		if oldCur.maxKey() < newCur.minKey() {
			if oldCur.isChunk() {
				if err := s.emitRemovedChunk(ctx, oldCur.currentChunk(), dirPath, &dirRemoved); err != nil {
					return nil, nil, nil, err
				}
			} else {
				dirRemoved = append(dirRemoved, dirPath+"/"+oldCur.currentEntry().Name)
			}
			oldCur.advance()
			continue
		}
		if newCur.maxKey() < oldCur.minKey() {
			if newCur.isChunk() {
				if err := s.emitAddedChunk(ctx, newCur.currentChunk(), dirPath, &dirChanged, &children); err != nil {
					return nil, nil, nil, err
				}
			} else {
				emitAddedEntry(newCur.currentEntry(), dirPath, &dirChanged, &children)
			}
			newCur.advance()
			continue
		}

		// Overlapping ranges with at least one unopened chunk: descend into the
		// taller/earlier chunk (or both when aligned at the same height and MinName).
		if oldCur.isChunk() || newCur.isChunk() {
			switch {
			case oldCur.isChunk() && !newCur.isChunk():
				if err := oldCur.expand(ctx); err != nil {
					return nil, nil, nil, err
				}
			case !oldCur.isChunk() && newCur.isChunk():
				if err := newCur.expand(ctx); err != nil {
					return nil, nil, nil, err
				}
			default:
				oh, nh := oldCur.chunkChildHeight(), newCur.chunkChildHeight()
				switch {
				case oh > nh:
					if err := oldCur.expand(ctx); err != nil {
						return nil, nil, nil, err
					}
				case nh > oh:
					if err := newCur.expand(ctx); err != nil {
						return nil, nil, nil, err
					}
				case oldCur.minKey() < newCur.minKey():
					if err := oldCur.expand(ctx); err != nil {
						return nil, nil, nil, err
					}
				case newCur.minKey() < oldCur.minKey():
					if err := newCur.expand(ctx); err != nil {
						return nil, nil, nil, err
					}
				default:
					if err := oldCur.expand(ctx); err != nil {
						return nil, nil, nil, err
					}
					if err := newCur.expand(ctx); err != nil {
						return nil, nil, nil, err
					}
				}
			}
			continue
		}

		oldE := oldCur.currentEntry()
		newE := newCur.currentEntry()
		switch {
		case oldE.Name < newE.Name:
			dirRemoved = append(dirRemoved, dirPath+"/"+oldE.Name)
			oldCur.advance()
		case newE.Name < oldE.Name:
			emitAddedEntry(newE, dirPath, &dirChanged, &children)
			newCur.advance()
		default:
			childPath := dirPath + "/" + newE.Name
			switch {
			case oldE.Kind == "directory" && newE.Kind == "directory":
				if oldE.TreeID != newE.TreeID {
					children = append(children, diffPair{oldID: oldE.TreeID, newID: newE.TreeID, path: childPath})
				}
			case oldE.Kind == newE.Kind:
				if oldE.Mode != newE.Mode || oldE.ContentHash != newE.ContentHash || oldE.BlobID != newE.BlobID || oldE.Size != newE.Size {
					dirChanged = append(dirChanged, treeEntryFromNodeEntry(childPath, newE))
				}
			default:
				dirRemoved = append(dirRemoved, childPath)
				emitAddedEntry(newE, dirPath, &dirChanged, &children)
			}
			oldCur.advance()
			newCur.advance()
		}
	}
	return dirChanged, dirRemoved, children, nil
}
