package memory

import (
	"context"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/protobuf/proto"
)

// AgentStore is the in-memory implementation of storage.AgentStore used by tests
// and the memory-backed server. See design/16_bring_your_own_agent.md.
type AgentStore struct{ b *backend }

func nowRFC() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (s *AgentStore) RegisterDaemon(ctx context.Context, in storage.AgentDaemonInput) (*corev1.AgentDaemon, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	now := nowRFC()
	meta := storage.NormalizeRunnerMetadata(in.Metadata)
	// Reuse an existing daemon for the same account+name so a restart keeps its id.
	for _, d := range s.b.agentDaemons {
		if d.Name == in.Name && d.Account == in.Account {
			d.Runtime = in.Runtime
			d.Version = in.Version
			d.Status = "online"
			d.LastSeenAt = now
			if meta != nil {
				d.Metadata = meta
			}
			delete(s.b.daemonStandby, d.Id)
			return s.b.cloneDaemon(d), nil
		}
	}
	id, err := objectid.RandomID("agent")
	if err != nil {
		return nil, err
	}
	d := &corev1.AgentDaemon{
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
	s.b.agentDaemons[id] = d
	s.b.agentDaemonOwner[id] = in.SubjectID
	return s.b.cloneDaemon(d), nil
}

func (s *AgentStore) SetDaemonStatus(ctx context.Context, daemonID, status string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	d, ok := s.b.agentDaemons[daemonID]
	if !ok {
		return storage.ErrNotFound
	}
	d.Status = status
	d.LastSeenAt = nowRFC()
	if status == "offline" {
		delete(s.b.daemonStandby, daemonID)
	}
	return nil
}

func (s *AgentStore) SetDaemonStandby(ctx context.Context, daemonID string, until time.Time) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if until.IsZero() {
		delete(s.b.daemonStandby, daemonID)
	} else {
		s.b.daemonStandby[daemonID] = until
	}
	return nil
}

func (s *AgentStore) GetDaemon(ctx context.Context, daemonID string) (*corev1.AgentDaemon, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	d, ok := s.b.agentDaemons[daemonID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return s.b.cloneDaemon(d), nil
}

func (s *AgentStore) GetDaemonsByIDs(ctx context.Context, daemonIDs []string) (map[string]*corev1.AgentDaemon, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	out := make(map[string]*corev1.AgentDaemon, len(daemonIDs))
	for _, raw := range daemonIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := out[id]; ok {
			continue
		}
		if d, ok := s.b.agentDaemons[id]; ok {
			out[id] = s.b.cloneDaemon(d)
		}
	}
	return out, nil
}

func (s *AgentStore) ListDaemons(ctx context.Context, subjectID string) ([]*corev1.AgentDaemon, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []*corev1.AgentDaemon
	for id, d := range s.b.agentDaemons {
		if s.b.agentDaemonOwner[id] == subjectID {
			out = append(out, s.b.cloneDaemon(d))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func (s *AgentStore) ListDaemonsForAccounts(ctx context.Context, accounts []string) ([]*corev1.AgentDaemon, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	wanted := map[string]bool{}
	for _, account := range accounts {
		wanted[account] = true
	}
	var out []*corev1.AgentDaemon
	for _, d := range s.b.agentDaemons {
		if wanted[d.Account] {
			out = append(out, s.b.cloneDaemon(d))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func (s *AgentStore) ExposeDaemon(ctx context.Context, daemonID, sliceID, exposedBy string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if s.b.daemonExposures[daemonID] == nil {
		s.b.daemonExposures[daemonID] = map[string]bool{}
	}
	s.b.daemonExposures[daemonID][sliceID] = true
	return nil
}

func (s *AgentStore) UnexposeDaemon(ctx context.Context, daemonID, sliceID string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	delete(s.b.daemonExposures[daemonID], sliceID)
	return nil
}

func (s *AgentStore) DaemonExposedTo(ctx context.Context, daemonID, sliceID string) (bool, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	return s.b.daemonExposures[daemonID][sliceID], nil
}

func (s *AgentStore) ListDaemonExposures(ctx context.Context, daemonIDs []string) (map[string][]string, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	out := map[string][]string{}
	for _, id := range daemonIDs {
		for sliceID := range s.b.daemonExposures[id] {
			out[id] = append(out[id], sliceID)
		}
		sort.Strings(out[id])
	}
	return out, nil
}

func (s *AgentStore) ListDaemonsExposedToSlice(ctx context.Context, sliceID string) ([]*corev1.AgentDaemon, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []*corev1.AgentDaemon
	for id, exposed := range s.b.daemonExposures {
		if d := s.b.agentDaemons[id]; d != nil && exposed[sliceID] {
			out = append(out, s.b.cloneDaemon(d))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func (s *AgentStore) ListDaemonsExposedToSlices(ctx context.Context, sliceIDs []string) ([]*corev1.AgentDaemon, error) {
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
	var out []*corev1.AgentDaemon
	for id, exposed := range s.b.daemonExposures {
		d := s.b.agentDaemons[id]
		if d == nil {
			continue
		}
		matched := false
		for sliceID := range wanted {
			if exposed[sliceID] {
				matched = true
				break
			}
		}
		if matched {
			out = append(out, s.b.cloneDaemon(d))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func (s *AgentStore) DaemonSubject(ctx context.Context, daemonID string) (string, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if _, ok := s.b.agentDaemons[daemonID]; !ok {
		return "", storage.ErrNotFound
	}
	return s.b.agentDaemonOwner[daemonID], nil
}

func (s *AgentStore) DaemonSubjects(ctx context.Context, daemonIDs []string) (map[string]string, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	out := make(map[string]string, len(daemonIDs))
	for _, raw := range daemonIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if owner, ok := s.b.agentDaemonOwner[id]; ok {
			out[id] = owner
		}
	}
	return out, nil
}

func (s *AgentStore) SetDaemonLabels(ctx context.Context, daemonID string, labels []string) (*corev1.AgentDaemon, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	d, ok := s.b.agentDaemons[daemonID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	d.Labels = storage.NormalizeDaemonLabels(labels)
	return s.b.cloneDaemon(d), nil
}

func (s *AgentStore) RenameDaemon(ctx context.Context, daemonID, displayName string) (*corev1.AgentDaemon, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	d, ok := s.b.agentDaemons[daemonID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	if displayName != "" {
		for id, other := range s.b.agentDaemons {
			shown := other.DisplayName
			if shown == "" {
				shown = other.Name
			}
			if id != daemonID && other.Account == d.Account && strings.EqualFold(shown, displayName) {
				return nil, storage.ErrConflict
			}
		}
	}
	d.DisplayName = displayName
	return s.b.cloneDaemon(d), nil
}

// cloneDaemon clones a daemon with the status it is shown with, counting
// its wait on the doorbell.
func (b *backend) cloneDaemon(d *corev1.AgentDaemon) *corev1.AgentDaemon {
	if d == nil {
		return nil
	}
	return cloneDaemonUntil(d, b.daemonStandby[d.Id])
}

func cloneDaemonUntil(d *corev1.AgentDaemon, standbyUntil time.Time) *corev1.AgentDaemon {
	if d == nil {
		return nil
	}
	out := proto.Clone(d).(*corev1.AgentDaemon)
	if seen, err := time.Parse(time.RFC3339Nano, out.LastSeenAt); err == nil {
		out.Status = storage.EffectiveDaemonStatus(out.Status, seen, standbyUntil, time.Now())
	}
	return out
}
