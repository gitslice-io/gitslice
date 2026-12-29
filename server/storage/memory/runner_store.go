package memory

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/protobuf/proto"
)

// RunnerStore is the in-memory implementation of storage.RunnerStore.
type RunnerStore struct{ b *backend }

func nowRFC() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (s *RunnerStore) RegisterRunner(ctx context.Context, in storage.RunnerInput) (*corev1.Runner, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	now := nowRFC()
	meta := storage.NormalizeRunnerMetadata(in.Metadata)
	for _, r := range s.b.runners {
		if r.Name == in.Name && r.Account == in.Account {
			r.Runtime = in.Runtime
			r.Version = in.Version
			r.Status = "online"
			r.LastSeenAt = now
			if meta != nil {
				r.Metadata = meta
			}
			delete(s.b.runnerStandby, r.Id)
			return s.b.cloneRunner(r), nil
		}
	}
	id, err := objectid.RandomID("runner")
	if err != nil {
		return nil, err
	}
	r := &corev1.Runner{
		Id:         id,
		Account:    in.Account,
		Name:       in.Name,
		Runtime:    in.Runtime,
		Version:    in.Version,
		Status:     "online",
		LastSeenAt: now,
		CreatedAt:  now,
		Metadata:   meta,
	}
	s.b.runners[id] = r
	s.b.runnerOwner[id] = in.SubjectID
	return s.b.cloneRunner(r), nil
}

func (s *RunnerStore) SetRunnerStatus(ctx context.Context, runnerID, status string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	r, ok := s.b.runners[runnerID]
	if !ok {
		return storage.ErrNotFound
	}
	r.Status = status
	r.LastSeenAt = nowRFC()
	if status == "offline" {
		delete(s.b.runnerStandby, runnerID)
	}
	return nil
}

func (s *RunnerStore) SetRunnerStandby(ctx context.Context, runnerID string, until time.Time) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if until.IsZero() {
		delete(s.b.runnerStandby, runnerID)
	} else {
		s.b.runnerStandby[runnerID] = until
	}
	return nil
}

func (s *RunnerStore) GetRunner(ctx context.Context, runnerID string) (*corev1.Runner, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	r, ok := s.b.runners[runnerID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return s.b.cloneRunner(r), nil
}

func (s *RunnerStore) GetRunnersByIDs(ctx context.Context, runnerIDs []string) (map[string]*corev1.Runner, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	out := make(map[string]*corev1.Runner, len(runnerIDs))
	for _, raw := range runnerIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := out[id]; ok {
			continue
		}
		if r, ok := s.b.runners[id]; ok {
			out[id] = s.b.cloneRunner(r)
		}
	}
	return out, nil
}

func (s *RunnerStore) ListRunners(ctx context.Context, subjectID string) ([]*corev1.Runner, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []*corev1.Runner
	for id, r := range s.b.runners {
		if s.b.runnerOwner[id] == subjectID {
			out = append(out, s.b.cloneRunner(r))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func (s *RunnerStore) ListRunnersForAccounts(ctx context.Context, accounts []string) ([]*corev1.Runner, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	wanted := map[string]bool{}
	for _, account := range accounts {
		wanted[account] = true
	}
	var out []*corev1.Runner
	for _, r := range s.b.runners {
		if wanted[r.Account] {
			out = append(out, s.b.cloneRunner(r))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func (s *RunnerStore) RunnerSubject(ctx context.Context, runnerID string) (string, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if _, ok := s.b.runners[runnerID]; !ok {
		return "", storage.ErrNotFound
	}
	return s.b.runnerOwner[runnerID], nil
}

func (s *RunnerStore) RunnerSubjects(ctx context.Context, runnerIDs []string) (map[string]string, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	out := make(map[string]string, len(runnerIDs))
	for _, raw := range runnerIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if owner, ok := s.b.runnerOwner[id]; ok {
			out[id] = owner
		}
	}
	return out, nil
}

func (s *RunnerStore) RenameRunner(ctx context.Context, runnerID, displayName string) (*corev1.Runner, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	r, ok := s.b.runners[runnerID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	if displayName != "" {
		for id, other := range s.b.runners {
			shown := other.DisplayName
			if shown == "" {
				shown = other.Name
			}
			if id != runnerID && other.Account == r.Account && strings.EqualFold(shown, displayName) {
				return nil, storage.ErrConflict
			}
		}
	}
	r.DisplayName = displayName
	return s.b.cloneRunner(r), nil
}

func (s *RunnerStore) SetRunnerLabels(ctx context.Context, runnerID string, labels []string) (*corev1.Runner, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	r, ok := s.b.runners[runnerID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	r.Labels = storage.NormalizeDaemonLabels(labels)
	return s.b.cloneRunner(r), nil
}

func (s *RunnerStore) ExposeRunner(ctx context.Context, runnerID, sliceID, exposedBy string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if s.b.runnerExposures[runnerID] == nil {
		s.b.runnerExposures[runnerID] = map[string]bool{}
	}
	s.b.runnerExposures[runnerID][sliceID] = true
	return nil
}

func (s *RunnerStore) UnexposeRunner(ctx context.Context, runnerID, sliceID string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	delete(s.b.runnerExposures[runnerID], sliceID)
	return nil
}

func (s *RunnerStore) RunnerExposedTo(ctx context.Context, runnerID, sliceID string) (bool, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	return s.b.runnerExposures[runnerID][sliceID], nil
}

func (s *RunnerStore) ListRunnerExposures(ctx context.Context, runnerIDs []string) (map[string][]string, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	out := map[string][]string{}
	for _, id := range runnerIDs {
		for sliceID := range s.b.runnerExposures[id] {
			out[id] = append(out[id], sliceID)
		}
		sort.Strings(out[id])
	}
	return out, nil
}

func (s *RunnerStore) ListRunnersExposedToSlice(ctx context.Context, sliceID string) ([]*corev1.Runner, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []*corev1.Runner
	for id, exposed := range s.b.runnerExposures {
		if r := s.b.runners[id]; r != nil && exposed[sliceID] {
			out = append(out, s.b.cloneRunner(r))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func (s *RunnerStore) ListRunnersExposedToSlices(ctx context.Context, sliceIDs []string) ([]*corev1.Runner, error) {
	if len(sliceIDs) == 0 {
		return nil, nil
	}
	wanted := make(map[string]bool, len(sliceIDs))
	for _, id := range sliceIDs {
		if id != "" {
			wanted[id] = true
		}
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []*corev1.Runner
	for id, exposed := range s.b.runnerExposures {
		r := s.b.runners[id]
		if r == nil {
			continue
		}
		for sliceID := range wanted {
			if exposed[sliceID] {
				out = append(out, s.b.cloneRunner(r))
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func (s *RunnerStore) GetAccountRunnerPool(ctx context.Context, account string) ([]string, []string, error) {
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return nil, nil, fmt.Errorf("%w: account is required", storage.ErrInvalid)
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	pool := append([]string(nil), s.b.accountRunnerPools[account]...)
	names := make([]string, len(pool))
	for i, id := range pool {
		names[i] = s.b.runnerNameLocked(id)
	}
	return pool, names, nil
}

func (s *RunnerStore) SetAccountRunnerPool(ctx context.Context, account string, runnerIDs []string) ([]string, []string, error) {
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return nil, nil, fmt.Errorf("%w: account is required", storage.ErrInvalid)
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	pool := storage.NormalizeRunnerPool(runnerIDs)
	if len(pool) == 0 {
		delete(s.b.accountRunnerPools, account)
	} else {
		s.b.accountRunnerPools[account] = pool
	}
	names := make([]string, len(pool))
	for i, id := range pool {
		names[i] = s.b.runnerNameLocked(id)
	}
	return append([]string(nil), pool...), names, nil
}

func (s *RunnerStore) ListAccountsByRunnerPool(ctx context.Context, runnerIDs []string) (map[string][]string, error) {
	if len(runnerIDs) == 0 {
		return nil, nil
	}
	wanted := map[string]bool{}
	for _, id := range runnerIDs {
		wanted[id] = true
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	out := map[string][]string{}
	for account, pool := range s.b.accountRunnerPools {
		for _, id := range pool {
			if wanted[id] {
				out[id] = append(out[id], account)
			}
		}
	}
	for id := range out {
		sort.Strings(out[id])
	}
	return out, nil
}

func (s *RunnerStore) GetSliceRunnerPool(ctx context.Context, sliceID string) ([]string, []string, error) {
	sliceID = strings.TrimSpace(sliceID)
	if sliceID == "" {
		return nil, nil, storage.ErrInvalid
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	pool := append([]string(nil), s.b.sliceRunnerPools[sliceID]...)
	names := make([]string, len(pool))
	for i, id := range pool {
		names[i] = s.b.runnerNameLocked(id)
	}
	return pool, names, nil
}

func (s *RunnerStore) SetSliceRunnerPool(ctx context.Context, sliceID string, runnerIDs []string) ([]string, []string, error) {
	sliceID = strings.TrimSpace(sliceID)
	if sliceID == "" {
		return nil, nil, storage.ErrInvalid
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if s.b.slices[sliceID] == nil || s.b.retiredSlices[sliceID] {
		return nil, nil, storage.ErrNotFound
	}
	pool := storage.NormalizeRunnerPool(runnerIDs)
	if len(pool) == 0 {
		delete(s.b.sliceRunnerPools, sliceID)
	} else {
		s.b.sliceRunnerPools[sliceID] = pool
	}
	names := make([]string, len(pool))
	for i, id := range pool {
		names[i] = s.b.runnerNameLocked(id)
	}
	return append([]string(nil), pool...), names, nil
}

func (s *RunnerStore) ListSliceIDsByRunnerPool(ctx context.Context, runnerIDs []string) (map[string][]string, error) {
	if len(runnerIDs) == 0 {
		return nil, nil
	}
	wanted := map[string]bool{}
	for _, id := range runnerIDs {
		wanted[id] = true
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	out := map[string][]string{}
	for sliceID, pool := range s.b.sliceRunnerPools {
		if s.b.retiredSlices[sliceID] {
			continue
		}
		for _, id := range pool {
			if wanted[id] {
				out[id] = append(out[id], sliceID)
			}
		}
	}
	for id := range out {
		sort.Strings(out[id])
	}
	return out, nil
}

func (b *backend) runnerNameLocked(id string) string {
	if r := b.runners[id]; r != nil {
		if r.DisplayName != "" {
			return r.DisplayName
		}
		if r.Name != "" {
			return r.Name
		}
	}
	return id
}

func (b *backend) cloneRunner(r *corev1.Runner) *corev1.Runner {
	if r == nil {
		return nil
	}
	out := proto.Clone(r).(*corev1.Runner)
	if seen, err := time.Parse(time.RFC3339Nano, out.LastSeenAt); err == nil {
		out.Status = storage.EffectiveDaemonStatus(out.Status, seen, b.runnerStandby[r.Id], time.Now())
	}
	return out
}
