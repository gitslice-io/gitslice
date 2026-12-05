package treestore

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
)

func (s *Store) GetFile(ctx context.Context, rootTreeID, p string) (*FileEntry, error) {
	parts, err := splitPath(p)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, ErrNotFound
	}
	entry, err := s.entryAt(ctx, rootTreeID, parts)
	if err != nil {
		return nil, err
	}
	if entry.Kind != "file" {
		return nil, ErrNotFound
	}
	return &FileEntry{
		Path:        "/" + strings.Join(parts, "/"),
		BlobID:      entry.BlobID,
		ContentHash: entry.ContentHash,
		Mode:        entry.Mode,
		Size:        entry.Size,
	}, nil
}

func (s *Store) GetEntry(ctx context.Context, rootTreeID, p string) (*TreeEntry, error) {
	parts, err := splitPath(p)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return &TreeEntry{Path: "/", Name: "/", Kind: "directory", TreeID: rootTreeID}, nil
	}
	entry, err := s.entryAt(ctx, rootTreeID, parts)
	if err != nil {
		return nil, err
	}
	fullPath := "/" + strings.Join(parts, "/")
	out := treeEntryFromNodeEntry(fullPath, entry)
	return &out, nil
}

func (s *Store) ListDirectory(ctx context.Context, rootTreeID, p string) ([]TreeEntry, error) {
	parts, err := splitPath(p)
	if err != nil {
		return nil, err
	}
	treeID := rootTreeID
	prefix := "/"
	if len(parts) > 0 {
		entry, err := s.entryAt(ctx, rootTreeID, parts)
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		fullPath := "/" + strings.Join(parts, "/")
		if entry.Kind == "file" {
			return []TreeEntry{treeEntryFromNodeEntry(fullPath, entry)}, nil
		}
		if entry.Kind != "directory" {
			return nil, nil
		}
		treeID = entry.TreeID
		prefix = fullPath
	}
	node, err := s.readSharedNode(ctx, treeID)
	if err != nil {
		return nil, err
	}
	out := make([]TreeEntry, 0, len(node.Entries))
	for _, entry := range node.Entries {
		childPath := strings.TrimRight(prefix, "/") + "/" + entry.Name
		if prefix == "/" {
			childPath = "/" + entry.Name
		}
		out = append(out, treeEntryFromNodeEntry(childPath, entry))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

const treeListConcurrency = 16

// ListTree lists everything under p, files and directories, sorted by path.
// It reads the tree a level at a time, each level's directories
// concurrently, so a cold listing costs about the tree's depth in object
// reads rather than its number of directories.
func (s *Store) ListTree(ctx context.Context, rootTreeID, p string) ([]TreeEntry, error) {
	parts, err := splitPath(p)
	if err != nil {
		return nil, err
	}
	type dir struct{ treeID, path string }
	level := []dir{{treeID: rootTreeID, path: ""}}
	if len(parts) > 0 {
		entry, err := s.entryAt(ctx, rootTreeID, parts)
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		fullPath := "/" + strings.Join(parts, "/")
		switch entry.Kind {
		case "file":
			return []TreeEntry{treeEntryFromNodeEntry(fullPath, entry)}, nil
		case "directory":
			level = []dir{{treeID: entry.TreeID, path: fullPath}}
		default:
			return nil, nil
		}
	}
	var mu sync.Mutex
	var out []TreeEntry
	for len(level) > 0 {
		var next []dir
		group, groupCtx := errgroup.WithContext(ctx)
		group.SetLimit(treeListConcurrency)
		for _, d := range level {
			group.Go(func() error {
				node, err := s.readSharedNode(groupCtx, d.treeID)
				if err != nil {
					return err
				}
				entries := make([]TreeEntry, 0, len(node.Entries))
				var children []dir
				for _, entry := range node.Entries {
					childPath := d.path + "/" + entry.Name
					entries = append(entries, treeEntryFromNodeEntry(childPath, entry))
					if entry.Kind == "directory" {
						children = append(children, dir{treeID: entry.TreeID, path: childPath})
					}
				}
				mu.Lock()
				out = append(out, entries...)
				next = append(next, children...)
				mu.Unlock()
				return nil
			})
		}
		if err := group.Wait(); err != nil {
			return nil, err
		}
		level = next
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (s *Store) ListFiles(ctx context.Context, rootTreeID, prefix string) ([]FileEntry, error) {
	entries, err := s.ListTree(ctx, rootTreeID, prefix)
	if err != nil {
		return nil, err
	}
	var out []FileEntry
	for _, entry := range entries {
		if entry.Kind != "file" {
			continue
		}
		out = append(out, FileEntry{
			Path:        entry.Path,
			BlobID:      entry.BlobID,
			ContentHash: entry.ContentHash,
			Mode:        entry.Mode,
			Size:        entry.Size,
		})
	}
	return out, nil
}

// WalkTree visits entries under prefix in canonical sorted path order,
// starting strictly after afterPath when non-empty. It streams directly from
// tree nodes while holding only O(depth) frames in memory and seeks past
// afterPath in O(depth) using binary search on each directory's sorted entries.
// Returning cont=false from visit stops the walk cleanly without error.
func (s *Store) WalkTree(ctx context.Context, rootTreeID, prefix, afterPath string, visit func(TreeEntry) (bool, error)) error {
	if visit == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	parts, err := splitPath(prefix)
	if err != nil {
		return err
	}
	treeID := rootTreeID
	dirPath := ""
	if len(parts) > 0 {
		entry, err := s.entryAt(ctx, rootTreeID, parts)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		fullPath := "/" + strings.Join(parts, "/")
		switch entry.Kind {
		case "file":
			if afterPath == "" || fullPath > afterPath {
				_, err := visit(treeEntryFromNodeEntry(fullPath, entry))
				return err
			}
			return nil
		case "directory":
			treeID = entry.TreeID
			dirPath = fullPath
		default:
			return nil
		}
	}
	_, err = s.walkDir(ctx, treeID, dirPath, afterPath, visit)
	return err
}

func (s *Store) walkDir(ctx context.Context, treeID, dirPath, afterPath string, visit func(TreeEntry) (bool, error)) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	dirPrefix := dirPath + "/"
	relAfter := ""
	if afterPath != "" {
		if strings.HasPrefix(afterPath, dirPrefix) {
			relAfter = afterPath[len(dirPrefix):]
		} else if afterPath > dirPrefix {
			return true, nil
		}
	}

	node, err := s.readSharedNode(ctx, treeID)
	if err != nil {
		return false, err
	}
	entries := node.Entries
	if len(entries) == 0 {
		return true, nil
	}

	var pendingDirs []int
	startIdx := 0
	if relAfter != "" {
		startIdx = sort.Search(len(entries), func(i int) bool {
			return entries[i].Name > relAfter
		})
		// A directory entry e at index < startIdx (so e.Name <= relAfter) can
		// still contain descendants > relAfter iff e.Name is a prefix of the
		// first path segment of relAfter and the following byte is <= '/' (or
		// e.Name == relAfter). Collecting matches in increasing length order
		// builds a LIFO stack ordered by ascending Name + "/".
		seg := relAfter
		if slash := strings.IndexByte(relAfter, '/'); slash >= 0 {
			seg = relAfter[:slash]
		}
		for k := 1; k <= len(seg); k++ {
			if k < len(seg) && seg[k] >= '/' {
				continue
			}
			cand := seg[:k]
			idx := sort.Search(startIdx, func(i int) bool {
				return entries[i].Name >= cand
			})
			if idx < startIdx && entries[idx].Name == cand && entries[idx].Kind == "directory" {
				pendingDirs = append(pendingDirs, idx)
			}
		}
	}

	descendPending := func(idx int) (bool, error) {
		e := entries[idx]
		return s.walkDir(ctx, e.TreeID, dirPrefix+e.Name, afterPath, visit)
	}

	for i := startIdx; i < len(entries); i++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		e := entries[i]
		for len(pendingDirs) > 0 {
			topIdx := pendingDirs[len(pendingDirs)-1]
			if !dirPrefixLess(entries[topIdx].Name, e.Name) {
				break
			}
			pendingDirs = pendingDirs[:len(pendingDirs)-1]
			cont, err := descendPending(topIdx)
			if err != nil || !cont {
				return cont, err
			}
		}
		cont, err := visit(treeEntryFromNodeEntry(dirPrefix+e.Name, e))
		if err != nil || !cont {
			return cont, err
		}
		if e.Kind == "directory" {
			pendingDirs = append(pendingDirs, i)
		}
	}

	for len(pendingDirs) > 0 {
		topIdx := pendingDirs[len(pendingDirs)-1]
		pendingDirs = pendingDirs[:len(pendingDirs)-1]
		cont, err := descendPending(topIdx)
		if err != nil || !cont {
			return cont, err
		}
	}
	return true, nil
}

// dirPrefixLess reports whether dirName+"/" < otherName without allocating.
func dirPrefixLess(dirName, otherName string) bool {
	if len(otherName) < len(dirName) {
		return dirName[:len(otherName)] < otherName
	}
	if dirName != otherName[:len(dirName)] {
		return dirName < otherName[:len(dirName)]
	}
	if len(otherName) == len(dirName) {
		return false
	}
	return '/' < otherName[len(dirName)]
}

func (s *Store) entryAt(ctx context.Context, treeID string, parts []string) (Entry, error) {
	node, err := s.readSharedNode(ctx, treeID)
	if err != nil {
		return Entry{}, err
	}
	entry, ok := findEntry(node.Entries, parts[0])
	if !ok {
		return Entry{}, ErrNotFound
	}
	if len(parts) == 1 {
		return entry, nil
	}
	if entry.Kind != "directory" {
		return Entry{}, ErrNotFound
	}
	return s.entryAt(ctx, entry.TreeID, parts[1:])
}
