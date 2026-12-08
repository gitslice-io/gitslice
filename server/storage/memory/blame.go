package memory

import (
	"context"

	"gitslice.io/gitslice/server/storage"
)

// BlameStore is the in-memory storage.BlameStore.
type BlameStore struct {
	b *backend
}

func (s *BlameStore) BlameSnapshots(ctx context.Context, commitIDs []string) (map[string]map[string]*storage.BlameSnapshot, error) {
	return s.BlameSnapshotsForPaths(ctx, commitIDs, nil)
}

func (s *BlameStore) BlameSnapshotsForPaths(ctx context.Context, commitIDs, paths []string) (map[string]map[string]*storage.BlameSnapshot, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var pathFilter map[string]struct{}
	if len(paths) > 0 {
		pathFilter = make(map[string]struct{}, len(paths))
		for _, p := range paths {
			pathFilter[p] = struct{}{}
		}
	}
	out := map[string]map[string]*storage.BlameSnapshot{}
	for _, id := range commitIDs {
		for p, snapshot := range s.b.blameSnapshots[id] {
			if pathFilter != nil {
				if _, ok := pathFilter[p]; !ok {
					continue
				}
			}
			if out[id] == nil {
				out[id] = map[string]*storage.BlameSnapshot{}
			}
			copied := snapshot
			copied.Owners = append([]string(nil), snapshot.Owners...)
			out[id][p] = &copied
		}
	}
	return out, nil
}

func (s *BlameStore) BlameSnapshot(ctx context.Context, commitID, p string) (*storage.BlameSnapshot, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	snapshot, ok := s.b.blameSnapshots[commitID][p]
	if !ok {
		return nil, nil
	}
	copied := snapshot
	copied.Owners = append([]string(nil), snapshot.Owners...)
	return &copied, nil
}

func (s *BlameStore) PutBlameSnapshot(ctx context.Context, snapshot storage.BlameSnapshot) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if s.b.blameSnapshots[snapshot.CommitID] == nil {
		s.b.blameSnapshots[snapshot.CommitID] = map[string]storage.BlameSnapshot{}
	}
	if _, ok := s.b.blameSnapshots[snapshot.CommitID][snapshot.Path]; ok {
		return nil
	}
	snapshot.Owners = append([]string(nil), snapshot.Owners...)
	s.b.blameSnapshots[snapshot.CommitID][snapshot.Path] = snapshot
	return nil
}
