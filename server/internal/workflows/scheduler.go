package workflows

import (
	"context"
	"sync"
	"time"

	"gitslice.io/gitslice/server/storage"
)

// PendingHold mirrors one in-flight pre-armed transaction hold stored in the
// Doorbell Scheduler Alarm Durable Object (or local stateful alarm coordinator).
type PendingHold struct {
	PendingSeq int64
	WakeAt     time.Time
	HoldUntil  time.Time
}

// TickRequest is delivered by the alarm coordinator to POST /internal/scheduler-tick.
type TickRequest struct {
	ExpiredSeqs  []int64
	MinActiveSeq int64
}

// TickResponse is returned by POST /internal/scheduler-tick for CAS alarm reconciliation.
type TickResponse struct {
	NextWakeAt *time.Time
	FencedSeqs []int64
}

// AlarmCoordinator implements the monotonic-sequence, CAS-guarded two-phase
// pending-hold alarm protocol (docs/design/34_workflows_and_checks.md §3.3, H26).
// Identical state machine runs inside Cloudflare Doorbell DO and stateful Go nodes.
type AlarmCoordinator struct {
	mu             sync.Mutex
	nowFn          func() time.Time
	nextPendingSeq int64
	alarmGen       int64
	armedWakeAt    *time.Time
	pendingHolds   map[int64]PendingHold
}

// NewAlarmCoordinator constructs an AlarmCoordinator with an injectable clock for deterministic testing.
func NewAlarmCoordinator(nowFn func() time.Time) *AlarmCoordinator {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &AlarmCoordinator{
		nowFn:        nowFn,
		pendingHolds: map[int64]PendingHold{},
	}
}

// SeedNextPendingSeq ensures newly allocated pending_seq values strictly exceed
// any previously persisted or pruned watermark after coordinator restart.
func (a *AlarmCoordinator) SeedNextPendingSeq(floor int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if floor > a.nextPendingSeq {
		a.nextPendingSeq = floor
	}
}

// PreArm implements Phase 1 (POST /alarm/pending): assigns a monotonic pending_seq,
// increments alarm_gen, records hold_until = now + holdDur, and schedules the alarm.
func (a *AlarmCoordinator) PreArm(wakeAt time.Time, holdDur time.Duration) (pendingSeq int64, alarmGen int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.nowFn().UTC()
	a.nextPendingSeq++
	a.alarmGen++
	seq := a.nextPendingSeq
	a.pendingHolds[seq] = PendingHold{
		PendingSeq: seq,
		WakeAt:     wakeAt.UTC(),
		HoldUntil:  now.Add(holdDur),
	}
	return seq, a.alarmGen
}

// Resolve implements Phase 3 (POST /alarm/resolve): removes pending_seq; when
// committed==true, atomically increments alarm_gen (fencing any in-flight stale
// tick!) and sets armed_wake_at = MIN(armed_wake_at, wakeAt).
func (a *AlarmCoordinator) Resolve(pendingSeq int64, committed bool, wakeAt time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.pendingHolds, pendingSeq)
	if committed {
		a.alarmGen++
		w := wakeAt.UTC()
		if a.armedWakeAt == nil || w.Before(*a.armedWakeAt) {
			a.armedWakeAt = &w
		}
	}
}

// NextAlarmTime computes the exact next DO alarm timestamp, returning nil ONLY
// when armedWakeAt == nil AND pendingHolds is empty (zero idle DB queries!).
func (a *AlarmCoordinator) NextAlarmTime() *time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	var earliest *time.Time
	consider := func(t time.Time) {
		u := t.UTC()
		if earliest == nil || u.Before(*earliest) {
			earliest = &u
		}
	}
	if a.armedWakeAt != nil {
		consider(*a.armedWakeAt)
	}
	for _, h := range a.pendingHolds {
		consider(h.WakeAt)
		consider(h.HoldUntil)
	}
	return earliest
}

// IsArmed reports whether the alarm coordinator currently holds a scheduled wakeup.
func (a *AlarmCoordinator) IsArmed() bool {
	return a.NextAlarmTime() != nil
}

// SnapshotForTick snapshots (observedGen, TickRequest) BEFORE invoking the server tick.
func (a *AlarmCoordinator) SnapshotForTick() (observedGen int64, req TickRequest) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.nowFn().UTC()
	observedGen = a.alarmGen
	var expired []int64
	minActive := a.nextPendingSeq + 1
	for seq, h := range a.pendingHolds {
		if !h.HoldUntil.After(now) {
			expired = append(expired, seq)
		} else if seq < minActive {
			minActive = seq
		}
	}
	return observedGen, TickRequest{
		ExpiredSeqs:  expired,
		MinActiveSeq: minActive,
	}
}

// ReconcileAfterTick applies Phase 4.3 CAS reconciliation after the server responds.
func (a *AlarmCoordinator) ReconcileAfterTick(observedGen int64, resp TickResponse) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, seq := range resp.FencedSeqs {
		delete(a.pendingHolds, seq)
	}
	if a.alarmGen == observedGen {
		if resp.NextWakeAt == nil {
			a.armedWakeAt = nil
		} else {
			t := resp.NextWakeAt.UTC()
			a.armedWakeAt = &t
		}
		return
	}
	// Concurrent PreArm or committed Resolve bumped alarmGen while tick was in flight:
	// never drop the newer armed deadline; retain MIN(armedWakeAt, resp.NextWakeAt).
	if resp.NextWakeAt != nil {
		t := resp.NextWakeAt.UTC()
		if a.armedWakeAt == nil || t.Before(*a.armedWakeAt) {
			a.armedWakeAt = &t
		}
	}
}

// HandleServerTick executes the server side of POST /internal/scheduler-tick:
//  1. First fences all expiredSeqs as 'aborted' in scheduler_alarm_claims
//  2. Computes NextEarliestDeadline across all 5 durable sources
//  3. Optionally advances pruned_through_seq fence GC when runGC is true
func HandleServerTick(ctx context.Context, st storage.WorkflowV2Store, req TickRequest, runGC bool, gcOlderThan time.Time) (TickResponse, error) {
	if err := st.FenceExpiredPendingSeqs(ctx, req.ExpiredSeqs); err != nil {
		return TickResponse{}, err
	}
	nextWake, err := st.NextEarliestDeadline(ctx)
	if err != nil {
		return TickResponse{}, err
	}
	if runGC {
		if _, _, err := st.GCAlarmClaims(ctx, req.MinActiveSeq, gcOlderThan); err != nil {
			return TickResponse{}, err
		}
	}
	return TickResponse{
		NextWakeAt: nextWake,
		FencedSeqs: req.ExpiredSeqs,
	}, nil
}
