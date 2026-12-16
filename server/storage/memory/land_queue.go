package memory

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/server/storage"
)

// LandQueueStore is the in-memory implementation of storage.LandQueueStore
// used by unit tests and crash-recovery / multi-replica tests.
type LandQueueStore struct {
	mu      sync.Mutex
	entries map[string]storage.LandQueueEntry
}

var _ storage.LandQueueStore = (*LandQueueStore)(nil)

// NewLandQueueStore constructs an empty in-memory LandQueueStore.
func NewLandQueueStore() *LandQueueStore {
	return &LandQueueStore{
		entries: make(map[string]storage.LandQueueEntry),
	}
}

func cloneLandQueueEntry(in storage.LandQueueEntry) storage.LandQueueEntry {
	out := in
	if len(in.EditedPaths) > 0 {
		out.EditedPaths = append([]string(nil), in.EditedPaths...)
	} else {
		out.EditedPaths = nil
	}
	if in.FinishedAt != nil {
		t := in.FinishedAt.UTC()
		out.FinishedAt = &t
	}
	return out
}

func (s *LandQueueStore) UpsertLandQueueEntry(ctx context.Context, entry storage.LandQueueEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entry.ID = strings.TrimSpace(entry.ID)
	entry.Account = strings.TrimSpace(entry.Account)
	entry.SliceName = strings.TrimSpace(entry.SliceName)
	entry.TargetRef = strings.TrimSpace(entry.TargetRef)
	if entry.TargetRef == "" {
		entry.TargetRef = storage.DefaultTargetRef
	}
	entry.ChangesetID = strings.TrimSpace(entry.ChangesetID)
	entry.ExpectedPatchsetID = strings.TrimSpace(entry.ExpectedPatchsetID)
	entry.SubmittedBy = strings.TrimSpace(entry.SubmittedBy)
	entry.State = strings.TrimSpace(entry.State)
	entry.BatchID = strings.TrimSpace(entry.BatchID)
	entry.CommitID = strings.TrimSpace(entry.CommitID)
	entry.FailureReason = strings.TrimSpace(entry.FailureReason)
	entry.LastError = strings.TrimSpace(entry.LastError)
	if entry.ID == "" || entry.Account == "" || entry.SliceName == "" || entry.ChangesetID == "" || entry.State == "" {
		return fmt.Errorf("%w: id, account, slice_name, changeset_id, and state are required", storage.ErrInvalid)
	}
	now := time.Now().UTC()
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	} else {
		entry.CreatedAt = entry.CreatedAt.UTC()
	}
	if entry.UpdatedAt.IsZero() {
		entry.UpdatedAt = entry.CreatedAt
	} else {
		entry.UpdatedAt = entry.UpdatedAt.UTC()
	}
	if entry.FinishedAt != nil && entry.FinishedAt.IsZero() {
		entry.FinishedAt = nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]storage.LandQueueEntry)
	}
	if existing, ok := s.entries[entry.ID]; ok && !existing.CreatedAt.IsZero() && entry.CreatedAt.IsZero() {
		entry.CreatedAt = existing.CreatedAt
	}
	s.entries[entry.ID] = cloneLandQueueEntry(entry)
	return nil
}

func (s *LandQueueStore) GetLandQueueEntry(ctx context.Context, id string) (storage.LandQueueEntry, error) {
	if err := ctx.Err(); err != nil {
		return storage.LandQueueEntry{}, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return storage.LandQueueEntry{}, storage.ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[id]
	if !ok {
		return storage.LandQueueEntry{}, storage.ErrNotFound
	}
	return cloneLandQueueEntry(entry), nil
}

func (s *LandQueueStore) GetLatestLandQueueEntryByChangeset(ctx context.Context, changesetID string) (storage.LandQueueEntry, error) {
	if err := ctx.Err(); err != nil {
		return storage.LandQueueEntry{}, err
	}
	csID := strings.TrimSpace(changesetID)
	if csID == "" {
		return storage.LandQueueEntry{}, storage.ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		found bool
		best  storage.LandQueueEntry
	)
	for _, entry := range s.entries {
		if entry.ChangesetID != csID {
			continue
		}
		if !found ||
			entry.CreatedAt.After(best.CreatedAt) ||
			(entry.CreatedAt.Equal(best.CreatedAt) && entry.UpdatedAt.After(best.UpdatedAt)) ||
			(entry.CreatedAt.Equal(best.CreatedAt) && entry.UpdatedAt.Equal(best.UpdatedAt) && entry.ID > best.ID) {
			best = entry
			found = true
		}
	}
	if !found {
		return storage.LandQueueEntry{}, storage.ErrNotFound
	}
	return cloneLandQueueEntry(best), nil
}

func (s *LandQueueStore) ListLandQueueEntries(ctx context.Context, account, sliceName, targetRef string, includeTerminal bool, limit int) ([]storage.LandQueueEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	account = strings.TrimSpace(account)
	sliceName = strings.TrimSpace(sliceName)
	targetRef = strings.TrimSpace(targetRef)

	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]storage.LandQueueEntry, 0, len(s.entries))
	for _, entry := range s.entries {
		if account != "" && entry.Account != account {
			continue
		}
		if sliceName != "" && entry.SliceName != sliceName {
			continue
		}
		if targetRef != "" && entry.TargetRef != targetRef {
			continue
		}
		if !includeTerminal && storage.IsTerminalLandQueueState(entry.State) {
			continue
		}
		out = append(out, cloneLandQueueEntry(entry))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *LandQueueStore) ListActiveLandQueueEntries(ctx context.Context) ([]storage.LandQueueEntry, error) {
	return s.ListLandQueueEntries(ctx, "", "", "", false, 0)
}

func (s *LandQueueStore) PruneTerminalLandQueueEntries(ctx context.Context, before time.Time, limit int) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if before.IsZero() || limit <= 0 {
		return 0, nil
	}
	cutoff := before.UTC()

	s.mu.Lock()
	defer s.mu.Unlock()
	type candidate struct {
		id         string
		finishedAt time.Time
	}
	var candidates []candidate
	for _, entry := range s.entries {
		if !storage.IsTerminalLandQueueState(entry.State) {
			continue
		}
		if entry.FinishedAt == nil || !entry.FinishedAt.Before(cutoff) {
			continue
		}
		candidates = append(candidates, candidate{id: entry.ID, finishedAt: *entry.FinishedAt})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].finishedAt.Equal(candidates[j].finishedAt) {
			return candidates[i].finishedAt.Before(candidates[j].finishedAt)
		}
		return candidates[i].id < candidates[j].id
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	var deleted int64
	for _, c := range candidates {
		delete(s.entries, c.id)
		deleted++
	}
	return deleted, nil
}
