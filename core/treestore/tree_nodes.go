package treestore

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
)

// ReadNode returns a decoded directory Node for treeID. For legacy callers
// expecting a flat Entries slice, chunked v2 internal directories are
// transparently flattened into sorted Entries. Chunk-native Store operations
// (GetEntry, WalkTree, DiffTree, ReadSubtree, ApplyEdits) use readSharedNode
// directly and never flatten chunked directories unnecessarily.
func (s *Store) ReadNode(ctx context.Context, treeID string) (Node, error) {
	node, err := s.readSharedNode(ctx, treeID)
	if err != nil {
		return Node{}, err
	}
	if !node.isInternal() {
		return Node{
			Version:  node.Version,
			Entries:  append([]Entry(nil), node.Entries...),
			nodeKind: nodeKindLeaf,
		}, nil
	}
	flat, err := s.flattenNode(ctx, node)
	if err != nil {
		return Node{}, err
	}
	return Node{
		Version:  node.Version,
		Entries:  flat,
		nodeKind: nodeKindLeaf,
	}, nil
}

// readNode returns a node its caller may change: writers edit the entries or
// chunks of the node they read to build its replacement.
func (s *Store) readNode(ctx context.Context, treeID string) (Node, error) {
	node, err := s.readSharedNode(ctx, treeID)
	if err != nil || (s.nodes == nil && s.staged == nil) {
		return node, err
	}
	if node.isInternal() {
		node.chunks = append([]ChunkPtr(nil), node.chunks...)
	} else {
		node.Entries = append([]Entry(nil), node.Entries...)
	}
	return node, nil
}

// readSharedNode returns a node that may be shared with other readers, so its
// caller must not change it. A path lookup reads a node from the cache
// instead of decoding it again: decoding a directory for every file in it
// made reading many files of one directory quadratic.
func (s *Store) readSharedNode(ctx context.Context, treeID string) (Node, error) {
	if treeID == "" {
		treeID = EmptyRootID()
	}
	if s.staged != nil {
		if node, ok := s.staged[treeID]; ok {
			return node, nil
		}
	}
	if s.nodes != nil {
		if node, ok := s.nodes.get(treeID); ok {
			return node, nil
		}
	}
	node, err := s.decodeNode(ctx, treeID)
	if err != nil {
		return Node{}, err
	}
	if s.staged != nil {
		s.staged[treeID] = node
	} else if s.nodes != nil {
		s.nodes.add(treeID, node)
	}
	return node, nil
}

func (s *Store) decodeNode(ctx context.Context, treeID string) (Node, error) {
	if treeID == EmptyRootID() {
		return Node{Version: treeVersionV1, nodeKind: nodeKindLeaf}, nil
	}
	rc, err := s.objects.Get(ctx, Key(treeID), 0, 0)
	if err != nil {
		return Node{}, err
	}
	defer rc.Close()
	// Read to the end before decoding: the object cache keeps an object only
	// once it has been read to EOF, which a JSON decoder stops short of.
	data, err := io.ReadAll(rc)
	if err != nil {
		return Node{}, err
	}
	return decodeTreeBytes(data)
}

func (s *Store) writeNode(ctx context.Context, node Node) (string, error) {
	if node.isInternal() {
		id, _, err := s.writeV2InternalNode(ctx, node.height, node.chunks)
		return id, err
	}
	return s.writeDirectoryEntries(ctx, node.Entries)
}

func (s *Store) writeV1Node(ctx context.Context, entries []Entry) (string, error) {
	sortEntries(entries)
	treeID, payload := encodeTreeNodeAndID(entries)
	cached := Node{
		Version:  treeVersionV1,
		Entries:  append([]Entry(nil), entries...),
		nodeKind: nodeKindLeaf,
	}
	return s.persistEncodedNode(ctx, treeID, payload, cached)
}

func (s *Store) writeV2LeafNode(ctx context.Context, entries []Entry) (string, error) {
	sortEntries(entries)
	treeID, payload := encodeV2LeafNodeAndID(entries)
	cached := Node{
		Version:  treeVersionV2,
		Entries:  append([]Entry(nil), entries...),
		nodeKind: nodeKindLeaf,
	}
	return s.persistEncodedNode(ctx, treeID, payload, cached)
}

func (s *Store) writeV2InternalNode(ctx context.Context, height uint8, chunks []ChunkPtr) (string, uint64, error) {
	treeID, payload, totalEntries, err := encodeV2InternalNodeAndID(height, chunks)
	if err != nil {
		return "", 0, err
	}
	cached := Node{
		Version:      treeVersionV2,
		nodeKind:     nodeKindInternal,
		height:       height,
		totalEntries: totalEntries,
		chunks:       append([]ChunkPtr(nil), chunks...),
	}
	id, err := s.persistEncodedNode(ctx, treeID, payload, cached)
	return id, totalEntries, err
}

func (s *Store) persistEncodedNode(ctx context.Context, treeID string, payload []byte, cached Node) (string, error) {
	key := Key(treeID)
	if buf, ok := s.objects.(*bufferingObjectStore); ok {
		buf.putBytes(key, payload)
		if s.staged != nil {
			s.staged[treeID] = cached
			buf.recordTreeWrite(treeID)
		}
		return treeID, nil
	}
	if err := s.objects.Put(ctx, key, bytes.NewReader(payload)); err != nil {
		return "", err
	}
	if s.staged != nil {
		s.staged[treeID] = cached
	} else if s.nodes != nil {
		s.nodes.add(treeID, cached)
	}
	return treeID, nil
}

func splitPath(p string) ([]string, error) {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return nil, nil
	}
	if !strings.HasPrefix(p, "/") {
		return nil, fmt.Errorf("path must be absolute: %s", p)
	}
	cleaned := filepath.ToSlash(filepath.Clean(p))
	if cleaned == "/" {
		return nil, nil
	}
	trimmed := strings.TrimPrefix(cleaned, "/")
	if strings.HasPrefix(trimmed, "../") || trimmed == ".." {
		return nil, fmt.Errorf("invalid path: %s", p)
	}
	return strings.Split(trimmed, "/"), nil
}

func findEntry(entries []Entry, name string) (Entry, bool) {
	i := sort.Search(len(entries), func(i int) bool {
		return entries[i].Name >= name
	})
	if i < len(entries) && entries[i].Name == name {
		return entries[i], true
	}
	return Entry{}, false
}

func upsertEntry(entries []Entry, entry Entry) []Entry {
	i := sort.Search(len(entries), func(i int) bool {
		return entries[i].Name >= entry.Name
	})
	if i < len(entries) && entries[i].Name == entry.Name {
		entries[i] = entry
		return entries
	}
	entries = append(entries, Entry{})
	copy(entries[i+1:], entries[i:])
	entries[i] = entry
	return entries
}

func removeEntry(entries []Entry, name string) []Entry {
	i := sort.Search(len(entries), func(i int) bool {
		return entries[i].Name >= name
	})
	if i < len(entries) && entries[i].Name == name {
		copy(entries[i:], entries[i+1:])
		entries[len(entries)-1] = Entry{}
		return entries[:len(entries)-1]
	}
	return entries
}

func sortEntries(entries []Entry) {
	for i := 1; i < len(entries); i++ {
		if entries[i].Name < entries[i-1].Name {
			sort.Slice(entries, func(a, b int) bool { return entries[a].Name < entries[b].Name })
			return
		}
	}
}

func treeEntryFromNodeEntry(fullPath string, entry Entry) TreeEntry {
	return TreeEntry{
		Path:        fullPath,
		Name:        entry.Name,
		Kind:        entry.Kind,
		Mode:        entry.Mode,
		TreeID:      entry.TreeID,
		BlobID:      entry.BlobID,
		ContentHash: entry.ContentHash,
		Size:        entry.Size,
	}
}
