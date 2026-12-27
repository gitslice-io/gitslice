package memory

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/server/storage"
)

// DomainEventStore is the in-memory mirror of postgres.DomainEventStore.
type DomainEventStore struct{ b *backend }

func (s *DomainEventStore) AppendDomainEvent(_ context.Context, ev storage.DomainEvent) (int64, error) {
	ev.Kind = strings.TrimSpace(ev.Kind)
	if ev.Kind == "" {
		return 0, fmt.Errorf("%w: domain event kind is required", storage.ErrInvalid)
	}
	if strings.TrimSpace(ev.ID) == "" {
		id, err := objectid.RandomID("devt")
		if err != nil {
			return 0, err
		}
		ev.ID = id
	}
	ev.Account = strings.ToLower(strings.TrimSpace(ev.Account))
	ev.SliceKey = strings.ToLower(strings.TrimSpace(ev.SliceKey))
	ev.ChangesetID = strings.TrimSpace(ev.ChangesetID)
	ev.RunID = strings.TrimSpace(ev.RunID)
	ev.EntityID = strings.TrimSpace(ev.EntityID)
	ev.RecipientSubjectID = strings.TrimSpace(ev.RecipientSubjectID)
	ev.ActorSubjectID = strings.TrimSpace(ev.ActorSubjectID)
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	} else {
		ev.CreatedAt = ev.CreatedAt.UTC()
	}

	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	s.b.domainEventSeq++
	ev.Seq = s.b.domainEventSeq
	s.b.domainEvents = append(s.b.domainEvents, ev)
	return ev.Seq, nil
}

func (s *DomainEventStore) ListDomainEventsAfter(_ context.Context, afterSeq int64, filter storage.DomainEventFilter, limit int) ([]storage.DomainEvent, error) {
	if filter.Empty() {
		return nil, nil
	}
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	csSet := makeStringSet(filter.ChangesetIDs, false)
	sliceSet := makeStringSet(filter.SliceKeys, true)
	runSet := makeStringSet(filter.RunIDs, false)
	acctSet := makeStringSet(filter.Accounts, true)
	recipient := strings.TrimSpace(filter.RecipientSubjectID)

	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []storage.DomainEvent
	for _, ev := range s.b.domainEvents {
		if ev.Seq <= afterSeq {
			continue
		}
		matched := false
		if ev.ChangesetID != "" {
			if _, ok := csSet[ev.ChangesetID]; ok {
				matched = true
			}
		}
		if !matched && ev.SliceKey != "" {
			if _, ok := sliceSet[ev.SliceKey]; ok {
				matched = true
			}
		}
		if !matched && ev.RunID != "" {
			if _, ok := runSet[ev.RunID]; ok {
				matched = true
			}
		}
		if !matched && ev.Account != "" {
			if _, ok := acctSet[ev.Account]; ok {
				matched = true
			}
		}
		if !matched && recipient != "" && ev.RecipientSubjectID == recipient {
			matched = true
		}
		if !matched {
			continue
		}
		out = append(out, ev)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *DomainEventStore) DomainEventSeqBounds(_ context.Context) (int64, int64, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if len(s.b.domainEvents) == 0 {
		return 0, 0, nil
	}
	return s.b.domainEvents[0].Seq, s.b.domainEvents[len(s.b.domainEvents)-1].Seq, nil
}

func (s *DomainEventStore) PruneDomainEvents(_ context.Context, before time.Time) error {
	cutoff := before.UTC()
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	kept := s.b.domainEvents[:0]
	for _, ev := range s.b.domainEvents {
		if !ev.CreatedAt.Before(cutoff) {
			kept = append(kept, ev)
		}
	}
	s.b.domainEvents = kept
	return nil
}

func makeStringSet(vals []string, lower bool) map[string]struct{} {
	if len(vals) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(vals))
	for _, v := range vals {
		v = strings.TrimSpace(v)
		if lower {
			v = strings.ToLower(v)
		}
		if v != "" {
			out[v] = struct{}{}
		}
	}
	return out
}

var _ storage.DomainEventStore = (*DomainEventStore)(nil)
