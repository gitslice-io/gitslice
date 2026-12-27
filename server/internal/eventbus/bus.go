// Package eventbus provides a lightweight, zero-external-dependency durable
// domain event recorder and monotonic seq cursor helper backed by
// storage.DomainEventStore.
package eventbus

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

const (
	// DefaultRetention is how long durable domain_events rows are retained for
	// monotonic watch cursor catch-up before pruning.
	DefaultRetention = 7 * 24 * time.Hour
	// DefaultRecordTimeout bounds durable event recording so slow storage never
	// stalls callers indefinitely while remaining immune to client disconnects.
	DefaultRecordTimeout = 5 * time.Second
	// SeqCursorPrefix identifies a durable monotonic sequence watch cursor.
	SeqCursorPrefix = "seq:"
)

// Type aliases expose storage's domain event contracts directly from eventbus.
type (
	DomainEvent       = storage.DomainEvent
	DomainEventFilter = storage.DomainEventFilter
	DomainEventStore  = storage.DomainEventStore
)

// TxRecorder is optionally implemented by DomainEventStore backends that can
// record a domain event inside an existing database transaction.
type TxRecorder interface {
	AppendDomainEventAnyTx(ctx context.Context, tx any, ev DomainEvent) (int64, error)
}

// Bus wraps a storage.DomainEventStore with context-detached bounded recording,
// transactional recording helpers, retention pruning, and monotonic cursor
// helpers. A nil *Bus or nil Store degrades gracefully to no-op.
type Bus struct {
	store         DomainEventStore
	recordTimeout time.Duration
	retention     time.Duration
}

// Options configures a Bus.
type Options struct {
	RecordTimeout time.Duration
	Retention     time.Duration
}

// New creates a Bus backed by store.
func New(store DomainEventStore, opts ...Options) *Bus {
	var cfg Options
	if len(opts) > 0 {
		cfg = opts[0]
	}
	if cfg.RecordTimeout <= 0 {
		cfg.RecordTimeout = DefaultRecordTimeout
	}
	if cfg.Retention <= 0 {
		cfg.Retention = DefaultRetention
	}
	return &Bus{
		store:         store,
		recordTimeout: cfg.RecordTimeout,
		retention:     cfg.Retention,
	}
}

// Store returns the underlying DomainEventStore (may be nil).
func (b *Bus) Store() DomainEventStore {
	if b == nil {
		return nil
	}
	return b.store
}

// Retention returns the configured retention window for domain events.
func (b *Bus) Retention() time.Duration {
	if b == nil || b.retention <= 0 {
		return DefaultRetention
	}
	return b.retention
}

// Record persists ev using context.WithoutCancel(ctx) with a bounded timeout so
// client disconnect never cancels a durable domain event write.
func (b *Bus) Record(ctx context.Context, ev DomainEvent) (int64, error) {
	if b == nil || b.store == nil {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := b.recordTimeout
	if timeout <= 0 {
		timeout = DefaultRecordTimeout
	}
	recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	return b.store.AppendDomainEvent(recCtx, ev)
}

// RecordTx persists ev inside an active transaction when supported by the
// underlying store, falling back to Record otherwise.
func (b *Bus) RecordTx(ctx context.Context, tx any, ev DomainEvent) (int64, error) {
	if b == nil || b.store == nil {
		return 0, nil
	}
	if tx != nil {
		if txRec, ok := b.store.(TxRecorder); ok {
			return txRec.AppendDomainEventAnyTx(ctx, tx, ev)
		}
	}
	return b.Record(ctx, ev)
}

// InTx executes fn with a scoped recording function bound to tx.
func (b *Bus) InTx(ctx context.Context, tx any, fn func(record func(DomainEvent) (int64, error)) error) error {
	if fn == nil {
		return nil
	}
	return fn(func(ev DomainEvent) (int64, error) {
		return b.RecordTx(ctx, tx, ev)
	})
}

// AfterSeq returns up to limit domain events with Seq > afterSeq matching filter.
func (b *Bus) AfterSeq(ctx context.Context, afterSeq int64, filter DomainEventFilter, limit int) ([]DomainEvent, error) {
	if b == nil || b.store == nil {
		return nil, nil
	}
	return b.store.ListDomainEventsAfter(ctx, afterSeq, filter, limit)
}

// SeqBounds returns the earliest and latest retained sequence numbers (0, 0 when empty).
func (b *Bus) SeqBounds(ctx context.Context) (earliestSeq int64, latestSeq int64, err error) {
	if b == nil || b.store == nil {
		return 0, 0, nil
	}
	return b.store.DomainEventSeqBounds(ctx)
}

// EarliestSeq returns the earliest retained domain event seq (0 when empty).
func (b *Bus) EarliestSeq(ctx context.Context) (int64, error) {
	earliest, _, err := b.SeqBounds(ctx)
	return earliest, err
}

// LatestSeq returns the latest retained domain event seq (0 when empty).
func (b *Bus) LatestSeq(ctx context.Context) (int64, error) {
	_, latest, err := b.SeqBounds(ctx)
	return latest, err
}

// Prune deletes domain events older than before.
func (b *Bus) Prune(ctx context.Context, before time.Time) error {
	if b == nil || b.store == nil {
		return nil
	}
	return b.store.PruneDomainEvents(ctx, before)
}

// PruneExpired deletes domain events older than the configured retention window.
func (b *Bus) PruneExpired(ctx context.Context) error {
	return b.Prune(ctx, time.Now().UTC().Add(-b.Retention()))
}

// FormatSeqCursor formats a non-negative monotonic sequence number as "seq:<N>".
func FormatSeqCursor(seq int64) string {
	if seq < 0 {
		return ""
	}
	return SeqCursorPrefix + strconv.FormatInt(seq, 10)
}

// ParseSeqCursor parses a "seq:<N>" cursor string. If raw does not start with
// "seq:", it returns (0, false, nil) so callers can fall back to legacy
// RFC3339 cursor parsing.
func ParseSeqCursor(raw string) (seq int64, isSeq bool, err error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, SeqCursorPrefix) {
		return 0, false, nil
	}
	numStr := strings.TrimSpace(strings.TrimPrefix(raw, SeqCursorPrefix))
	if numStr == "" {
		return 0, true, fmt.Errorf("empty sequence cursor")
	}
	parsed, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil || parsed < 0 {
		return 0, true, fmt.Errorf("invalid sequence cursor %q", raw)
	}
	return parsed, true, nil
}
