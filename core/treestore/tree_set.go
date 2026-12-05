package treestore

import (
	"context"
	"fmt"
)

func (s *Store) setFile(ctx context.Context, treeID string, parts []string, file FileEntry) (string, error) {
	if len(parts) == 0 {
		return "", fmt.Errorf("file path is required")
	}
	node, err := s.readSharedNode(ctx, treeID)
	if err != nil {
		return "", err
	}
	if len(parts) == 1 {
		newTreeID, _, err := s.applyDirMutations(ctx, treeID, node, []dirEntryMutation{{
			name: parts[0],
			kind: dirMutUpsert,
			entry: Entry{
				Name:        parts[0],
				Kind:        "file",
				Mode:        file.Mode,
				BlobID:      file.BlobID,
				ContentHash: file.ContentHash,
				Size:        file.Size,
			},
		}})
		return newTreeID, err
	}
	child, ok, err := s.findEntryInNode(ctx, node, parts[0])
	if err != nil {
		return "", err
	}
	if ok && child.Kind != "directory" {
		return "", fmt.Errorf("%s is not a directory", parts[0])
	}
	childTreeID := EmptyRootID()
	if ok {
		childTreeID = child.TreeID
	}
	newChildTreeID, err := s.setFile(ctx, childTreeID, parts[1:], file)
	if err != nil {
		return "", err
	}
	if ok && newChildTreeID == child.TreeID {
		return treeID, nil
	}
	newTreeID, _, err := s.applyDirMutations(ctx, treeID, node, []dirEntryMutation{{
		name: parts[0],
		kind: dirMutUpsert,
		entry: Entry{
			Name:   parts[0],
			Kind:   "directory",
			TreeID: newChildTreeID,
		},
	}})
	return newTreeID, err
}

func (s *Store) setDirectory(ctx context.Context, treeID string, parts []string) (string, error) {
	if len(parts) == 0 {
		return "", fmt.Errorf("directory path is required")
	}
	node, err := s.readSharedNode(ctx, treeID)
	if err != nil {
		return "", err
	}
	if len(parts) == 1 {
		existing, ok, err := s.findEntryInNode(ctx, node, parts[0])
		if err != nil {
			return "", err
		}
		if ok {
			if existing.Kind != "directory" {
				return "", fmt.Errorf("%s is not a directory", parts[0])
			}
			return treeID, nil
		}
		newTreeID, _, err := s.applyDirMutations(ctx, treeID, node, []dirEntryMutation{{
			name:  parts[0],
			kind:  dirMutUpsert,
			entry: Entry{Name: parts[0], Kind: "directory", TreeID: EmptyRootID()},
		}})
		return newTreeID, err
	}
	child, ok, err := s.findEntryInNode(ctx, node, parts[0])
	if err != nil {
		return "", err
	}
	if ok && child.Kind != "directory" {
		return "", fmt.Errorf("%s is not a directory", parts[0])
	}
	childTreeID := EmptyRootID()
	if ok {
		childTreeID = child.TreeID
	}
	newChildTreeID, err := s.setDirectory(ctx, childTreeID, parts[1:])
	if err != nil {
		return "", err
	}
	if ok && newChildTreeID == child.TreeID {
		return treeID, nil
	}
	newTreeID, _, err := s.applyDirMutations(ctx, treeID, node, []dirEntryMutation{{
		name:  parts[0],
		kind:  dirMutUpsert,
		entry: Entry{Name: parts[0], Kind: "directory", TreeID: newChildTreeID},
	}})
	return newTreeID, err
}

func (s *Store) setEntry(ctx context.Context, treeID string, parts []string, entry Entry) (string, error) {
	if len(parts) == 0 {
		return "", fmt.Errorf("path is required")
	}
	node, err := s.readSharedNode(ctx, treeID)
	if err != nil {
		return "", err
	}
	if len(parts) == 1 {
		entry.Name = parts[0]
		newTreeID, _, err := s.applyDirMutations(ctx, treeID, node, []dirEntryMutation{{
			name:  parts[0],
			kind:  dirMutUpsert,
			entry: entry,
		}})
		return newTreeID, err
	}
	child, ok, err := s.findEntryInNode(ctx, node, parts[0])
	if err != nil {
		return "", err
	}
	if ok && child.Kind != "directory" {
		return "", fmt.Errorf("%s is not a directory", parts[0])
	}
	childTreeID := EmptyRootID()
	if ok {
		childTreeID = child.TreeID
	}
	newChildTreeID, err := s.setEntry(ctx, childTreeID, parts[1:], entry)
	if err != nil {
		return "", err
	}
	if ok && newChildTreeID == child.TreeID {
		return treeID, nil
	}
	newTreeID, _, err := s.applyDirMutations(ctx, treeID, node, []dirEntryMutation{{
		name:  parts[0],
		kind:  dirMutUpsert,
		entry: Entry{Name: parts[0], Kind: "directory", TreeID: newChildTreeID},
	}})
	return newTreeID, err
}

// deletePath removes the entry at parts and reports whether that left the
// node empty. A directory emptied by a delete is removed from its parent, as
// Git has no empty directories, and the removal can empty the parent in turn.
// A delete that removes nothing never empties a node, so an empty directory
// made on purpose (mkdir) stays until something under it is deleted.
func (s *Store) deletePath(ctx context.Context, treeID string, parts []string) (string, bool, error) {
	if len(parts) == 0 {
		return treeID, false, nil
	}
	node, err := s.readSharedNode(ctx, treeID)
	if err != nil {
		return "", false, err
	}
	entry, ok, err := s.findEntryInNode(ctx, node, parts[0])
	if err != nil {
		return "", false, err
	}
	if !ok {
		return treeID, false, nil
	}
	if len(parts) == 1 {
		newTreeID, newCount, err := s.applyDirMutations(ctx, treeID, node, []dirEntryMutation{{
			name: parts[0],
			kind: dirMutDelete,
		}})
		return newTreeID, newCount == 0, err
	}
	if entry.Kind != "directory" {
		return treeID, false, nil
	}
	newChildTreeID, childEmptied, err := s.deletePath(ctx, entry.TreeID, parts[1:])
	if err != nil {
		return "", false, err
	}
	if childEmptied {
		newTreeID, newCount, err := s.applyDirMutations(ctx, treeID, node, []dirEntryMutation{{
			name: parts[0],
			kind: dirMutDelete,
		}})
		return newTreeID, newCount == 0, err
	}
	if newChildTreeID == entry.TreeID {
		return treeID, false, nil
	}
	entry.TreeID = newChildTreeID
	newTreeID, _, err := s.applyDirMutations(ctx, treeID, node, []dirEntryMutation{{
		name:  parts[0],
		kind:  dirMutUpsert,
		entry: entry,
	}})
	return newTreeID, false, err
}
