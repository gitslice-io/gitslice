package eventbus

import (
	"context"
	"testing"
	"time"

	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestBusRecordDetachesCancelAndSupportsCatchUpAndPrune(t *testing.T) {
	mem := memory.New()
	bus := New(mem.DomainEvents)

	// Record must succeed even when caller context is already canceled.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	t0 := time.Now().UTC().Add(-2 * time.Hour)
	seq1, err := bus.Record(canceledCtx, DomainEvent{
		Kind:        "changeset.updated",
		ChangesetID: "cs_1",
		Account:     "acme",
		SliceKey:    "acme/app",
		EntityID:    "cs_1",
		CreatedAt:   t0,
	})
	if err != nil || seq1 != 1 {
		t.Fatalf("Record(1) = (%d, %v), want (1, nil)", seq1, err)
	}

	seq2, err := bus.Record(context.Background(), DomainEvent{
		Kind:               "notification.created",
		RecipientSubjectID: "user_alice",
		EntityID:           "ntf_1",
		CreatedAt:          t0.Add(time.Minute),
	})
	if err != nil || seq2 != 2 {
		t.Fatalf("Record(2) = (%d, %v), want (2, nil)", seq2, err)
	}

	seq3, err := bus.Record(context.Background(), DomainEvent{
		Kind:      "issue.updated",
		Account:   "acme",
		SliceKey:  "acme/app",
		EntityID:  "iss_9",
		CreatedAt: time.Now().UTC(),
	})
	if err != nil || seq3 != 3 {
		t.Fatalf("Record(3) = (%d, %v), want (3, nil)", seq3, err)
	}

	ctx := context.Background()
	earliest, latest, err := bus.SeqBounds(ctx)
	if err != nil || earliest != 1 || latest != 3 {
		t.Fatalf("SeqBounds = (%d, %d, %v), want (1, 3, nil)", earliest, latest, err)
	}

	// Empty filter returns no rows (prevents accidental cross-tenant reads).
	emptyRes, err := bus.AfterSeq(ctx, 0, DomainEventFilter{}, 10)
	if err != nil || len(emptyRes) != 0 {
		t.Fatalf("AfterSeq(empty) = (%v, %v), want empty", emptyRes, err)
	}

	// Filter by slice + recipient after seq 1 returns seq 2 and seq 3 in order.
	evs, err := bus.AfterSeq(ctx, 1, DomainEventFilter{
		SliceKeys:          []string{"ACME/APP"},
		RecipientSubjectID: "user_alice",
	}, 10)
	if err != nil {
		t.Fatalf("AfterSeq: %v", err)
	}
	if len(evs) != 2 || evs[0].Seq != 2 || evs[1].Seq != 3 {
		t.Fatalf("AfterSeq = %+v, want seqs [2, 3]", evs)
	}

	// Prune older events advances EarliestSeq to 3.
	if err := bus.Prune(ctx, time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	earliest, err = bus.EarliestSeq(ctx)
	if err != nil || earliest != 3 {
		t.Fatalf("EarliestSeq after prune = (%d, %v), want (3, nil)", earliest, err)
	}
	latest, err = bus.LatestSeq(ctx)
	if err != nil || latest != 3 {
		t.Fatalf("LatestSeq after prune = (%d, %v), want (3, nil)", latest, err)
	}
}

type fakeTxDomainStore struct {
	storage.DomainEventStore
	txSeen any
}

func (f *fakeTxDomainStore) AppendDomainEventAnyTx(ctx context.Context, tx any, ev storage.DomainEvent) (int64, error) {
	f.txSeen = tx
	return f.DomainEventStore.AppendDomainEvent(ctx, ev)
}

func TestBusInTxUsesTxRecorder(t *testing.T) {
	mem := memory.New()
	txStore := &fakeTxDomainStore{DomainEventStore: mem.DomainEvents}
	bus := New(txStore)

	sentinelTx := struct{ id string }{id: "tx-42"}
	var gotSeq int64
	if err := bus.InTx(context.Background(), sentinelTx, func(record func(DomainEvent) (int64, error)) error {
		var err error
		gotSeq, err = record(DomainEvent{Kind: "changeset.updated", ChangesetID: "cs_tx"})
		return err
	}); err != nil {
		t.Fatalf("InTx: %v", err)
	}
	if gotSeq != 1 || txStore.txSeen != sentinelTx {
		t.Fatalf("InTx seq=%d txSeen=%v, want seq=1 txSeen=%v", gotSeq, txStore.txSeen, sentinelTx)
	}
}

func TestSeqCursorFormatAndParse(t *testing.T) {
	if got := FormatSeqCursor(0); got != "seq:0" {
		t.Fatalf("FormatSeqCursor(0) = %q, want seq:0", got)
	}
	if got := FormatSeqCursor(42); got != "seq:42" {
		t.Fatalf("FormatSeqCursor(42) = %q, want seq:42", got)
	}
	if got := FormatSeqCursor(-1); got != "" {
		t.Fatalf("FormatSeqCursor(-1) = %q, want empty", got)
	}

	seq, isSeq, err := ParseSeqCursor("seq:42")
	if err != nil || !isSeq || seq != 42 {
		t.Fatalf("ParseSeqCursor(seq:42) = (%d, %v, %v), want (42, true, nil)", seq, isSeq, err)
	}
	seq, isSeq, err = ParseSeqCursor("2026-01-01T00:00:00Z")
	if err != nil || isSeq || seq != 0 {
		t.Fatalf("ParseSeqCursor(rfc3339) = (%d, %v, %v), want (0, false, nil)", seq, isSeq, err)
	}
	for _, bad := range []string{"seq:", "seq:abc", "seq:-5"} {
		if _, isSeq, err := ParseSeqCursor(bad); !isSeq || err == nil {
			t.Fatalf("ParseSeqCursor(%q) = (isSeq=%v, err=%v), want (true, error)", bad, isSeq, err)
		}
	}
}
