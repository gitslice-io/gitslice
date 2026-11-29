package memory

import (
	"context"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/internal/objectid"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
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
	// Reuse an existing daemon for the same account+name so a restart keeps its id.
	for _, d := range s.b.agentDaemons {
		if d.Name == in.Name && d.Account == in.Account {
			d.Runtime = in.Runtime
			d.Version = in.Version
			d.Status = "online"
			d.LastSeenAt = now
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

func (s *AgentStore) DaemonSubject(ctx context.Context, daemonID string) (string, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if _, ok := s.b.agentDaemons[daemonID]; !ok {
		return "", storage.ErrNotFound
	}
	return s.b.agentDaemonOwner[daemonID], nil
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

func (s *AgentStore) CreateConversation(ctx context.Context, in storage.ConversationInput) (*corev1.Conversation, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if _, ok := s.b.agentDaemons[in.DaemonID]; !ok {
		return nil, storage.ErrNotFound
	}
	id, err := objectid.RandomID("conv")
	if err != nil {
		return nil, err
	}
	now := nowRFC()
	role, err := storage.NormalizeConversationRole(in.Role)
	if err != nil {
		return nil, err
	}
	c := &corev1.Conversation{
		Id:              id,
		DaemonId:        in.DaemonID,
		SliceId:         in.SliceID,
		Slice:           &corev1.SliceRef{Account: in.Account, Slice: in.SliceName},
		Title:           in.Title,
		Status:          "active",
		Role:            role,
		WorkspaceSubdir: "conversations/" + id,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	s.b.agentConvs[id] = c
	if s.b.agentConvSubject == nil {
		s.b.agentConvSubject = map[string]string{}
	}
	s.b.agentConvSubject[id] = strings.TrimSpace(in.SubjectID)
	s.b.agentConvNextSeq[id] = 1
	return cloneConversation(c), nil
}

func (s *AgentStore) GetConversation(ctx context.Context, conversationID string) (*corev1.Conversation, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	c, ok := s.b.agentConvs[conversationID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return cloneConversation(c), nil
}

func (s *AgentStore) ListConversations(ctx context.Context, filter storage.ConversationFilter) ([]*corev1.Conversation, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []*corev1.Conversation
	for _, c := range s.b.agentConvs {
		if filter.SliceID != "" && c.SliceId != filter.SliceID {
			continue
		}
		if filter.DaemonID != "" && c.DaemonId != filter.DaemonID {
			continue
		}
		if filter.SubjectID != "" && s.b.agentConvSubject[c.Id] != filter.SubjectID {
			continue
		}
		out = append(out, cloneConversation(c))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func (s *AgentStore) SetConversationStatus(ctx context.Context, conversationID, status string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	c, ok := s.b.agentConvs[conversationID]
	if !ok {
		return storage.ErrNotFound
	}
	c.Status = status
	c.UpdatedAt = nowRFC()
	return nil
}

func (s *AgentStore) AppendEvent(ctx context.Context, conversationID, role, eventType, text, dataJSON, itemID string, clientSeq int64) (*corev1.ConversationEvent, bool, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	c, ok := s.b.agentConvs[conversationID]
	if !ok {
		return nil, false, storage.ErrNotFound
	}
	if clientSeq > 0 {
		for _, ev := range s.b.agentEvents[conversationID] {
			if ev.ClientSeq == clientSeq {
				return cloneEvent(ev), false, nil
			}
		}
	}
	seq := s.b.agentConvNextSeq[conversationID]
	if seq == 0 {
		seq = 1
	}
	s.b.agentConvNextSeq[conversationID] = seq + 1
	id, err := objectid.RandomID("ev")
	if err != nil {
		return nil, false, err
	}
	ev := &corev1.ConversationEvent{
		Id:             id,
		ConversationId: conversationID,
		Seq:            seq,
		Role:           role,
		Type:           eventType,
		Text:           text,
		DataJson:       dataJSON,
		CreatedAt:      nowRFC(),
		ItemId:         itemID,
		ClientSeq:      clientSeq,
	}
	s.b.agentEvents[conversationID] = append(s.b.agentEvents[conversationID], ev)
	c.UpdatedAt = ev.CreatedAt
	return cloneEvent(ev), true, nil
}

func (s *AgentStore) ListEvents(ctx context.Context, conversationID string, afterSeq int64) ([]*corev1.ConversationEvent, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []*corev1.ConversationEvent
	for _, ev := range s.b.agentEvents[conversationID] {
		if ev.Seq > afterSeq {
			out = append(out, cloneEvent(ev))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

func (s *AgentStore) UnansweredUserEvents(ctx context.Context, conversationID string) ([]*corev1.ConversationEvent, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var latestNonUserSeq int64
	for _, ev := range s.b.agentEvents[conversationID] {
		if ev.Role != "user" && ev.Seq > latestNonUserSeq {
			latestNonUserSeq = ev.Seq
		}
	}
	var out []*corev1.ConversationEvent
	for _, ev := range s.b.agentEvents[conversationID] {
		if ev.Role == "user" && ev.Type == "message" && ev.Seq > latestNonUserSeq {
			out = append(out, cloneEvent(ev))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

func (s *AgentStore) ListEventsRange(ctx context.Context, conversationID string, afterSeq, beforeSeq, limit int64) ([]*corev1.ConversationEvent, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []*corev1.ConversationEvent
	for _, ev := range s.b.agentEvents[conversationID] {
		if ev.Seq <= afterSeq {
			continue
		}
		if beforeSeq > 0 && ev.Seq > beforeSeq {
			continue
		}
		out = append(out, cloneEvent(ev))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	// With a limit, keep only the newest `limit` events in the window (still in
	// ascending order), mirroring the postgres store's tail behaviour.
	if limit > 0 && int64(len(out)) > limit {
		out = out[int64(len(out))-limit:]
	}
	return out, nil
}

func (s *AgentStore) LatestEventSeq(ctx context.Context, conversationID string) (int64, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var max int64
	for _, ev := range s.b.agentEvents[conversationID] {
		if ev.Seq > max {
			max = ev.Seq
		}
	}
	return max, nil
}

func cloneDaemon(d *corev1.AgentDaemon) *corev1.AgentDaemon {
	return cloneDaemonUntil(d, time.Time{})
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

func cloneConversation(c *corev1.Conversation) *corev1.Conversation {
	if c == nil {
		return nil
	}
	return proto.Clone(c).(*corev1.Conversation)
}

func cloneEvent(e *corev1.ConversationEvent) *corev1.ConversationEvent {
	if e == nil {
		return nil
	}
	return proto.Clone(e).(*corev1.ConversationEvent)
}
