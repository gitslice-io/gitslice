package treestore

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	"gitslice.io/gitslice/core/objectid"
)

type VerificationReport struct {
	RootTreeID string
	TreeCount  int
	FileCount  int
	MaxDepth   int
}

func (s *Store) VerifyReachable(ctx context.Context, rootTreeID string) (VerificationReport, error) {
	if rootTreeID == "" {
		rootTreeID = EmptyRootID()
	}
	report := VerificationReport{RootTreeID: rootTreeID}
	seen := map[string]bool{}
	if err := s.verifyTree(ctx, rootTreeID, "", 0, seen, &report); err != nil {
		return report, err
	}
	return report, nil
}

func (s *Store) verifyTree(ctx context.Context, treeID, prefix string, depth int, seen map[string]bool, report *VerificationReport) error {
	if seen[treeID] {
		return nil
	}
	seen[treeID] = true
	node, raw, err := s.readNodeStrict(ctx, treeID)
	if err != nil {
		return err
	}
	if err := verifyNodeHash(treeID, node, raw); err != nil {
		return err
	}
	report.TreeCount++
	if depth > report.MaxDepth {
		report.MaxDepth = depth
	}
	if node.isInternal() {
		return s.verifyInternalChunks(ctx, treeID, node, prefix, depth, seen, report)
	}
	return s.verifyLeafEntries(ctx, treeID, node.Entries, prefix, depth, seen, report)
}

func (s *Store) verifyInternalChunks(ctx context.Context, parentID string, node Node, prefix string, depth int, seen map[string]bool, report *VerificationReport) error {
	for i, ch := range node.chunks {
		if ch.ChunkTreeID == "" {
			return fmt.Errorf("tree %s chunk %d has empty tree id", parentID, i)
		}
		if seen[ch.ChunkTreeID] {
			continue
		}
		seen[ch.ChunkTreeID] = true
		child, raw, err := s.readNodeStrict(ctx, ch.ChunkTreeID)
		if err != nil {
			return err
		}
		if err := verifyNodeHash(ch.ChunkTreeID, child, raw); err != nil {
			return err
		}
		if child.Version != treeVersionV2 {
			return fmt.Errorf("tree %s chunk %d (%s) has version %q, want %s", parentID, i, ch.ChunkTreeID, child.Version, treeVersionV2)
		}
		expectedChildHeight := node.height - 1
		if expectedChildHeight == 0 {
			if child.isInternal() {
				return fmt.Errorf("tree %s chunk %d (%s) expected leaf chunk, got internal height %d", parentID, i, ch.ChunkTreeID, child.height)
			}
			if uint64(len(child.Entries)) != ch.EntryCount {
				return fmt.Errorf("tree %s chunk %d (%s) entry count %d != pointer %d", parentID, i, ch.ChunkTreeID, len(child.Entries), ch.EntryCount)
			}
			if len(child.Entries) == 0 || child.Entries[0].Name != ch.MinName || child.Entries[len(child.Entries)-1].Name != ch.MaxName {
				return fmt.Errorf("tree %s chunk %d (%s) name bounds mismatch", parentID, i, ch.ChunkTreeID)
			}
		} else {
			if !child.isInternal() || child.height != expectedChildHeight {
				return fmt.Errorf("tree %s chunk %d (%s) height mismatch: got internal=%v height=%d, want %d", parentID, i, ch.ChunkTreeID, child.isInternal(), child.height, expectedChildHeight)
			}
			if child.totalEntries != ch.EntryCount {
				return fmt.Errorf("tree %s chunk %d (%s) total entries %d != pointer %d", parentID, i, ch.ChunkTreeID, child.totalEntries, ch.EntryCount)
			}
			if len(child.chunks) == 0 || child.chunks[0].MinName != ch.MinName || child.chunks[len(child.chunks)-1].MaxName != ch.MaxName {
				return fmt.Errorf("tree %s chunk %d (%s) internal bounds mismatch", parentID, i, ch.ChunkTreeID)
			}
		}
		report.TreeCount++
		if child.isInternal() {
			if err := s.verifyInternalChunks(ctx, ch.ChunkTreeID, child, prefix, depth, seen, report); err != nil {
				return err
			}
		} else {
			if err := s.verifyLeafEntries(ctx, ch.ChunkTreeID, child.Entries, prefix, depth, seen, report); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) verifyLeafEntries(ctx context.Context, treeID string, entries []Entry, prefix string, depth int, seen map[string]bool, report *VerificationReport) error {
	names := map[string]bool{}
	for _, entry := range entries {
		if entry.Name == "" || strings.Contains(entry.Name, "/") || entry.Name == "." || entry.Name == ".." {
			return fmt.Errorf("tree %s has invalid entry name %q", treeID, entry.Name)
		}
		if names[entry.Name] {
			return fmt.Errorf("tree %s has duplicate entry %q", treeID, entry.Name)
		}
		names[entry.Name] = true
		switch entry.Kind {
		case "file":
			if entry.BlobID == "" || entry.ContentHash == "" {
				return fmt.Errorf("file %s/%s has incomplete blob metadata", prefix, entry.Name)
			}
			if entry.Mode == 0 {
				return fmt.Errorf("file %s/%s has empty mode", prefix, entry.Name)
			}
			report.FileCount++
		case "directory":
			if entry.TreeID == "" {
				return fmt.Errorf("directory %s/%s has empty tree id", prefix, entry.Name)
			}
			childPrefix := strings.TrimSuffix(prefix+"/"+entry.Name, "/")
			if err := s.verifyTree(ctx, entry.TreeID, childPrefix, depth+1, seen, report); err != nil {
				return err
			}
		default:
			return fmt.Errorf("tree %s has unsupported entry kind %q", treeID, entry.Kind)
		}
	}
	return nil
}

func verifyNodeHash(treeID string, node Node, raw []byte) error {
	if node.Version == treeVersionV2 {
		computed := computeTreeV2ID(raw)
		if computed != treeID {
			return fmt.Errorf("tree %s content hash mismatch: computed %s", treeID, computed)
		}
		if node.isInternal() {
			_, canonical, _, err := encodeV2InternalNodeAndID(node.height, node.chunks)
			if err != nil {
				return fmt.Errorf("tree %s canonical re-encode: %w", treeID, err)
			}
			if !bytes.Equal(canonical, raw) {
				return fmt.Errorf("tree %s has non-canonical v2 internal encoding", treeID)
			}
		} else {
			_, canonical := encodeV2LeafNodeAndID(node.Entries)
			if !bytes.Equal(canonical, raw) {
				return fmt.Errorf("tree %s has non-canonical v2 leaf encoding", treeID)
			}
		}
		return nil
	}
	if computed := treeIDForNode(node); computed != treeID {
		return fmt.Errorf("tree %s content hash mismatch: computed %s", treeID, computed)
	}
	return nil
}

func (s *Store) readNodeStrict(ctx context.Context, treeID string) (Node, []byte, error) {
	if treeID == "" {
		return Node{}, nil, fmt.Errorf("tree id is required")
	}
	rc, err := s.objects.Get(ctx, Key(treeID), 0, 0)
	if err != nil {
		return Node{}, nil, fmt.Errorf("read tree %s: %w", treeID, err)
	}
	defer rc.Close()
	// Read to the end so the object cache keeps it (see readNode).
	data, err := io.ReadAll(rc)
	if err != nil {
		return Node{}, nil, fmt.Errorf("read tree %s: %w", treeID, err)
	}
	node, err := decodeTreeBytes(data)
	if err != nil {
		return Node{}, nil, fmt.Errorf("decode tree %s: %w", treeID, err)
	}
	return node, data, nil
}

func treeIDForNode(node Node) string {
	sortEntries(node.Entries)
	entries := make([]objectid.TreeEntry, 0, len(node.Entries))
	for _, entry := range node.Entries {
		entries = append(entries, objectid.TreeEntry{
			Name:        entry.Name,
			Kind:        entry.Kind,
			Mode:        entry.Mode,
			TreeID:      entry.TreeID,
			BlobID:      entry.BlobID,
			Size:        entry.Size,
			ContentHash: entry.ContentHash,
		})
	}
	return objectid.TreeID(entries)
}
