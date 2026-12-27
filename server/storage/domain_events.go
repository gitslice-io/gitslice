package storage

import (
	"context"
	"time"
)

// DomainEvent is a durable, monotonically ordered domain state transition used
// for cursor-based watch catch-up (seq:<N>) without wall-clock skew.
type DomainEvent struct {
	Seq                int64
	ID                 string
	Kind               string
	Account            string
	SliceKey           string
	ChangesetID        string
	RunID              string
	EntityID           string
	RecipientSubjectID string
	ActorSubjectID     string
	Data               string
	CreatedAt          time.Time
}

// DomainEventFilter selects durable domain events matching any of the provided
// dimensions (OR across populated dimensions) with Seq > afterSeq.
type DomainEventFilter struct {
	ChangesetIDs       []string
	SliceKeys          []string
	RunIDs             []string
	Accounts           []string
	RecipientSubjectID string
}

// Empty reports whether no filter dimension is specified.
func (f DomainEventFilter) Empty() bool {
	return len(f.ChangesetIDs) == 0 &&
		len(f.SliceKeys) == 0 &&
		len(f.RunIDs) == 0 &&
		len(f.Accounts) == 0 &&
		f.RecipientSubjectID == ""
}

// DomainEventStore persists monotonically sequenced domain events for durable
// watch catch-up and retention bounds checks.
type DomainEventStore interface {
	// AppendDomainEvent records ev and returns its assigned monotonic seq.
	AppendDomainEvent(ctx context.Context, ev DomainEvent) (int64, error)
	// ListDomainEventsAfter returns up to limit events with seq > afterSeq
	// matching filter, ordered by seq ASC.
	ListDomainEventsAfter(ctx context.Context, afterSeq int64, filter DomainEventFilter, limit int) ([]DomainEvent, error)
	// DomainEventSeqBounds returns the earliest and latest retained sequence
	// numbers in storage (0, 0 when empty).
	DomainEventSeqBounds(ctx context.Context) (earliestSeq int64, latestSeq int64, err error)
	// PruneDomainEvents deletes domain events created before the cutoff time.
	PruneDomainEvents(ctx context.Context, before time.Time) error
}
