package memory

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/server/storage"
)

// ProjectorStore is the in-memory mirror of postgres.ProjectorStore.
type ProjectorStore struct {
	mu          sync.Mutex
	checkpoints map[string]storage.ProjectorCheckpoint
}

func NewProjectorStore() *ProjectorStore {
	return &ProjectorStore{
		checkpoints: map[string]storage.ProjectorCheckpoint{},
	}
}

func projectorCheckpointKey(name, ref string) string {
	return name + "\x00" + ref
}

func (s *ProjectorStore) GetProjectorCheckpoint(_ context.Context, projectorName, ref string) (*storage.ProjectorCheckpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp, ok := s.checkpoints[projectorCheckpointKey(strings.TrimSpace(projectorName), strings.TrimSpace(ref))]
	if !ok {
		return nil, storage.ErrNotFound
	}
	cpCopy := cp
	return &cpCopy, nil
}

func (s *ProjectorStore) UpsertProjectorCheckpoint(_ context.Context, cp storage.ProjectorCheckpoint) error {
	cp.ProjectorName = strings.TrimSpace(cp.ProjectorName)
	cp.Ref = strings.TrimSpace(cp.Ref)
	if cp.ProjectorName == "" || cp.Ref == "" {
		return nil
	}
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = time.Now().UTC()
	} else {
		cp.UpdatedAt = cp.UpdatedAt.UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkpoints[projectorCheckpointKey(cp.ProjectorName, cp.Ref)] = cp
	return nil
}

func (s *ProjectorStore) DeleteProjectorCheckpoint(_ context.Context, projectorName, ref string) error {
	projectorName = strings.TrimSpace(projectorName)
	ref = strings.TrimSpace(ref)
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectorName != "" && ref != "" {
		delete(s.checkpoints, projectorCheckpointKey(projectorName, ref))
		return nil
	}
	for k, cp := range s.checkpoints {
		if (projectorName != "" && cp.ProjectorName == projectorName) || (ref != "" && cp.Ref == ref) {
			delete(s.checkpoints, k)
		}
	}
	return nil
}

func (s *ProjectorStore) ListProjectorCheckpoints(_ context.Context, projectorName string) ([]storage.ProjectorCheckpoint, error) {
	projectorName = strings.TrimSpace(projectorName)
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.ProjectorCheckpoint
	for _, cp := range s.checkpoints {
		if projectorName != "" && cp.ProjectorName != projectorName {
			continue
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ProjectorName != out[j].ProjectorName {
			return out[i].ProjectorName < out[j].ProjectorName
		}
		return out[i].Ref < out[j].Ref
	})
	return out, nil
}
