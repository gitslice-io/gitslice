package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/server/storage"
)

// Speculative batched land queue (inspired by Meta's Land Service).
//
// A LandQueue keeps one lane per (account, slice, target_ref). Each lane runs
// a single worker that takes up to MaxBatchSize queued changesets whose edited
// paths are mutually disjoint (always starting with the oldest queued entry so
// nothing starves), validates the speculative tip of the whole batch with a
// BatchValidator and, if it passes, lands every entry in order with a
// BatchLander.
//
// When the validator reports a real failure (Passed=false) for a multi-entry
// batch without naming the culprit, the lane binary-searches the batch: the
// left half [0, mid) is validated (and landed, if healthy) before the right
// half [mid, n) is validated against the updated head, so both single culprits
// and pairwise semantic conflicts are isolated and evicted with their failure
// reason while every healthy entry lands.
//
// Infrastructure errors (the validator or lander returned err != nil, a
// validation timeout, or a retryable gRPC status from landing) never blame a
// changeset: every non-terminal member of the batch goes back to the head of
// the queue and the lane backs off exponentially. After MaxInfraRetries
// consecutive infrastructure errors an entry ends as LandStateErrored (not
// evicted), and it can be enqueued again.

const (
	defaultLandMaxBatchSize       = 6
	maxLandBatchSizeLimit         = 64
	landBatchConcurrency          = 8
	defaultLandBatchWindow        = 25 * time.Millisecond
	defaultLandValidationTimeout  = 5 * time.Minute
	defaultLandRetainedTerminal   = 1024
	defaultLandMaxInfraRetries    = 5
	defaultLandInfraRetryBackoff  = 250 * time.Millisecond
	defaultLandInfraRetryMaxDelay = 15 * time.Second
	defaultLandLaneIdleTimeout    = 2 * time.Minute
)

var (
	// ErrLandQueueClosed is returned when Enqueue is called after Close.
	ErrLandQueueClosed = errors.New("land queue is closed")
	// ErrLandEntryTerminal is returned when Cancel targets an already-finished entry.
	ErrLandEntryTerminal = errors.New("land queue entry is already in a terminal state")
	// ErrLandEntryLanding is returned when Cancel targets an entry that is
	// already being landed onto target_ref.
	ErrLandEntryLanding = errors.New("land queue entry is already landing")
	// ErrLandRetryable may be wrapped by a BatchLander error to mark it as a
	// transient infrastructure error (the entry is requeued, never evicted).
	ErrLandRetryable = errors.New("retryable land error")
)

// LandQueueKey scopes a speculative land lane to one (account, slice, target_ref).
type LandQueueKey struct {
	Account   string
	Slice     string
	TargetRef string
}

func normalizeLandQueueKey(k LandQueueKey) LandQueueKey {
	k.Account = strings.TrimSpace(k.Account)
	k.Slice = strings.TrimSpace(k.Slice)
	k.TargetRef = strings.TrimSpace(k.TargetRef)
	if k.TargetRef == "" {
		k.TargetRef = storage.DefaultTargetRef
	}
	return k
}

func (k LandQueueKey) isZero() bool {
	return strings.TrimSpace(k.Account) == "" && strings.TrimSpace(k.Slice) == "" && strings.TrimSpace(k.TargetRef) == ""
}

// String returns a human-readable identifier for logging and diagnostics.
func (k LandQueueKey) String() string {
	n := normalizeLandQueueKey(k)
	return n.Account + "/" + n.Slice + "@" + n.TargetRef
}

// LandEntryState tracks the lifecycle of one changeset in the land queue.
type LandEntryState string

const (
	LandStateQueued     LandEntryState = "queued"
	LandStateValidating LandEntryState = "validating"
	LandStateBisecting  LandEntryState = "bisecting"
	LandStateLanding    LandEntryState = "landing"
	LandStateLanded     LandEntryState = "landed"
	// LandStateEvicted means validation or landing failed for this changeset
	// itself (it was isolated as the culprit).
	LandStateEvicted LandEntryState = "evicted"
	// LandStateErrored means infrastructure kept failing; the changeset was
	// not blamed and may be enqueued again.
	LandStateErrored  LandEntryState = "errored"
	LandStateCanceled LandEntryState = "canceled"
)

// IsTerminal reports whether the entry has finished processing.
func (s LandEntryState) IsTerminal() bool {
	switch s {
	case LandStateLanded, LandStateEvicted, LandStateErrored, LandStateCanceled:
		return true
	default:
		return false
	}
}

// LandRequest is the async submit intent passed to LandQueue.Enqueue. Callers
// exposed to untrusted input must use ServiceLandQueue, which derives the key,
// edited paths and submitter from the stored changeset and the authenticated
// context instead of trusting them.
type LandRequest struct {
	Account                   string
	Slice                     string
	TargetRef                 string
	ChangesetID               string
	ExpectedCurrentPatchsetID string
	EditedPaths               []string
	SubmittedBy               string
}

// LandEntry is an immutable snapshot of an entry in the LandQueue.
type LandEntry struct {
	ID                        string
	Key                       LandQueueKey
	ChangesetID               string
	ExpectedCurrentPatchsetID string
	EditedPaths               []string
	SubmittedBy               string
	State                     LandEntryState
	BatchID                   string
	Position                  int
	CommitID                  string
	FailureReason             string
	LastError                 string
	ValidationAttempts        int
	InfraAttempts             int
	EnqueuedAt                time.Time
	UpdatedAt                 time.Time
	CompletedAt               *time.Time
}

// BatchValidationResult is the outcome of validating a speculative batch tip.
type BatchValidationResult struct {
	Passed        bool
	FailureReason string
	// FailedChangesetID optionally pinpoints the offending changeset when it
	// is known upfront (e.g., a conflict or a missing required check). When
	// empty on a failed multi-entry batch, LandQueue bisects the batch.
	FailedChangesetID string
	Conflict          bool
}

// BatchValidator validates a speculative batch tip applied in order on top of
// the target_ref head. Return err != nil only for infrastructure failures (the
// batch is retried later and nobody is blamed); report a real failure with
// Passed=false.
type BatchValidator interface {
	ValidateBatch(ctx context.Context, key LandQueueKey, batch []LandEntry) (BatchValidationResult, error)
}

// BatchValidatorFunc adapts a function to BatchValidator.
type BatchValidatorFunc func(ctx context.Context, key LandQueueKey, batch []LandEntry) (BatchValidationResult, error)

func (f BatchValidatorFunc) ValidateBatch(ctx context.Context, key LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
	return f(ctx, key, batch)
}

// BatchLander lands one validated entry onto target_ref. The ctx carries the
// request values (authenticated principal) of the Enqueue call.
type BatchLander interface {
	LandEntry(ctx context.Context, key LandQueueKey, entry LandEntry) (commitID string, err error)
}

// BatchLanderFunc adapts a function to BatchLander.
type BatchLanderFunc func(ctx context.Context, key LandQueueKey, entry LandEntry) (commitID string, err error)

func (f BatchLanderFunc) LandEntry(ctx context.Context, key LandQueueKey, entry LandEntry) (commitID string, err error) {
	return f(ctx, key, entry)
}

// LandQueueConfig tunes batching, coalescing, retries, and retention.
type LandQueueConfig struct {
	// MaxBatchSize bounds how many mutually compatible changesets are combined
	// into one speculative batch (default 6, range 1..64).
	MaxBatchSize int
	// BatchWindow is a short coalescing window before a lane with fewer than
	// MaxBatchSize queued entries cuts a batch (default 25ms; <0 = no wait).
	BatchWindow time.Duration
	// ValidationTimeout bounds one ValidateBatch call (default 5m). A timeout
	// is an infrastructure error.
	ValidationTimeout time.Duration
	// MaxRetainedTerminal caps finished entries kept queue-wide for Status and
	// List (default 1024).
	MaxRetainedTerminal int
	// MaxInfraRetries bounds consecutive infrastructure retries per entry
	// before it ends as LandStateErrored (default 5; <0 = 0 retries).
	MaxInfraRetries int
	// InfraRetryBackoff is the first backoff after an infrastructure error; it
	// doubles per attempt up to InfraRetryMaxBackoff (defaults 250ms / 15s).
	InfraRetryBackoff    time.Duration
	InfraRetryMaxBackoff time.Duration
	// LaneIdleTimeout reaps a lane worker after it has been idle this long
	// (default 2m; <0 disables reaping).
	LaneIdleTimeout time.Duration
}

func normalizeLandQueueConfig(cfg LandQueueConfig) LandQueueConfig {
	if cfg.MaxBatchSize <= 0 {
		cfg.MaxBatchSize = defaultLandMaxBatchSize
	}
	if cfg.MaxBatchSize > maxLandBatchSizeLimit {
		cfg.MaxBatchSize = maxLandBatchSizeLimit
	}
	if cfg.BatchWindow == 0 {
		cfg.BatchWindow = defaultLandBatchWindow
	} else if cfg.BatchWindow < 0 {
		cfg.BatchWindow = 0
	}
	if cfg.ValidationTimeout <= 0 {
		cfg.ValidationTimeout = defaultLandValidationTimeout
	}
	if cfg.MaxRetainedTerminal <= 0 {
		cfg.MaxRetainedTerminal = defaultLandRetainedTerminal
	}
	if cfg.MaxInfraRetries == 0 {
		cfg.MaxInfraRetries = defaultLandMaxInfraRetries
	} else if cfg.MaxInfraRetries < 0 {
		cfg.MaxInfraRetries = 0
	}
	if cfg.InfraRetryBackoff <= 0 {
		cfg.InfraRetryBackoff = defaultLandInfraRetryBackoff
	}
	if cfg.InfraRetryMaxBackoff <= 0 {
		cfg.InfraRetryMaxBackoff = defaultLandInfraRetryMaxDelay
	}
	if cfg.InfraRetryMaxBackoff < cfg.InfraRetryBackoff {
		cfg.InfraRetryMaxBackoff = cfg.InfraRetryBackoff
	}
	if cfg.LaneIdleTimeout == 0 {
		cfg.LaneIdleTimeout = defaultLandLaneIdleTimeout
	}
	return cfg
}

type landRecord struct {
	entry LandEntry
	done  chan struct{}
	// values carries the Enqueue request's context values (authenticated
	// principal) for landing; never its cancellation.
	values context.Context
}

type landLane struct {
	key    LandQueueKey
	queued []*landRecord
	// active holds every non-terminal member of the batch being processed,
	// including bisection halves that are waiting their turn.
	active []*landRecord
	// validating is the subset currently inside ValidateBatch.
	validating []*landRecord
	wake       chan struct{}
	cancelCur  context.CancelFunc
	batchSeq   uint64
}

// landInfraError aborts batch processing so the active batch is requeued.
type landInfraError struct{ err error }

func (e *landInfraError) Error() string { return e.err.Error() }
func (e *landInfraError) Unwrap() error { return e.err }

// LandQueue coordinates per-(slice, target_ref) speculative batched landing
// with automatic binary-search bisection on batch failures.
type LandQueue struct {
	cfg       LandQueueConfig
	validator BatchValidator
	lander    BatchLander

	closingCh  chan struct{}
	rootCtx    context.Context
	rootCancel context.CancelFunc
	wg         sync.WaitGroup

	idSeq atomic.Uint64

	mu          sync.Mutex
	closed      bool
	lanes       map[LandQueueKey]*landLane
	byChangeset map[string]*landRecord
	terminal    []*landRecord
}

// NewLandQueue constructs a LandQueue backed by the given BatchValidator and
// BatchLander. A nil validator passes every batch; a nil lander marks
// validated entries landed without an external commit step.
func NewLandQueue(validator BatchValidator, lander BatchLander, cfg LandQueueConfig) *LandQueue {
	rootCtx, rootCancel := context.WithCancel(context.Background())
	if validator == nil {
		validator = BatchValidatorFunc(func(context.Context, LandQueueKey, []LandEntry) (BatchValidationResult, error) {
			return BatchValidationResult{Passed: true}, nil
		})
	}
	if lander == nil {
		lander = BatchLanderFunc(func(context.Context, LandQueueKey, LandEntry) (string, error) {
			return "", nil
		})
	}
	return &LandQueue{
		cfg:         normalizeLandQueueConfig(cfg),
		validator:   validator,
		lander:      lander,
		closingCh:   make(chan struct{}),
		rootCtx:     rootCtx,
		rootCancel:  rootCancel,
		lanes:       make(map[LandQueueKey]*landLane),
		byChangeset: make(map[string]*landRecord),
	}
}

// Enqueue submits an async non-blocking land intent for a changeset. The
// request is trusted as given; see ServiceLandQueue for the authorized API.
func (q *LandQueue) Enqueue(ctx context.Context, req LandRequest) (LandEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return LandEntry{}, ctx.Err()
	}
	csID := strings.TrimSpace(req.ChangesetID)
	if csID == "" {
		return LandEntry{}, fmt.Errorf("%w: changeset_id is required", storage.ErrInvalid)
	}
	key := normalizeLandQueueKey(LandQueueKey{
		Account:   req.Account,
		Slice:     req.Slice,
		TargetRef: req.TargetRef,
	})
	if key.Account == "" || key.Slice == "" {
		return LandEntry{}, fmt.Errorf("%w: account and slice are required", storage.ErrInvalid)
	}
	edited := normalizeLandPaths(req.EditedPaths)

	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return LandEntry{}, ErrLandQueueClosed
	}
	if existing, ok := q.byChangeset[csID]; ok && !existing.entry.State.IsTerminal() {
		if existing.entry.Key == key &&
			(req.ExpectedCurrentPatchsetID == "" || existing.entry.ExpectedCurrentPatchsetID == strings.TrimSpace(req.ExpectedCurrentPatchsetID)) {
			return q.snapshotLocked(existing), nil
		}
		return LandEntry{}, fmt.Errorf("%w: changeset %s is already active in land queue", storage.ErrConflict, csID)
	}

	now := time.Now().UTC()
	rec := &landRecord{
		entry: LandEntry{
			ID:                        fmt.Sprintf("land-%d", q.idSeq.Add(1)),
			Key:                       key,
			ChangesetID:               csID,
			ExpectedCurrentPatchsetID: strings.TrimSpace(req.ExpectedCurrentPatchsetID),
			EditedPaths:               edited,
			SubmittedBy:               strings.TrimSpace(req.SubmittedBy),
			State:                     LandStateQueued,
			EnqueuedAt:                now,
			UpdatedAt:                 now,
		},
		done:   make(chan struct{}),
		values: context.WithoutCancel(ctx),
	}

	lane, ok := q.lanes[key]
	if !ok {
		lane = &landLane{key: key, wake: make(chan struct{}, 1)}
		q.lanes[key] = lane
		q.wg.Add(1)
		go q.runLane(lane)
	}
	lane.queued = append(lane.queued, rec)
	q.byChangeset[csID] = rec
	recomputeLandPositions(lane)
	snap := q.snapshotLocked(rec)
	select {
	case lane.wake <- struct{}{}:
	default:
	}
	return snap, nil
}

// Cancel cancels a queued, validating, or bisecting entry. A canceled entry
// is never landed. Entries already landing cannot be canceled.
func (q *LandQueue) Cancel(changesetID string) (LandEntry, error) {
	csID := strings.TrimSpace(changesetID)
	if csID == "" {
		return LandEntry{}, fmt.Errorf("%w: changeset_id is required", storage.ErrInvalid)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	rec, ok := q.byChangeset[csID]
	if !ok {
		return LandEntry{}, storage.ErrNotFound
	}
	if rec.entry.State.IsTerminal() {
		return q.snapshotLocked(rec), ErrLandEntryTerminal
	}
	if rec.entry.State == LandStateLanding {
		return q.snapshotLocked(rec), ErrLandEntryLanding
	}
	lane := q.lanes[rec.entry.Key]
	q.finishRecordLocked(lane, rec, LandStateCanceled, "", "canceled by caller")
	// If every entry inside the running validation is now canceled, stop it.
	if lane != nil && lane.cancelCur != nil && len(lane.validating) > 0 {
		anyActive := false
		for _, r := range lane.validating {
			if !r.entry.State.IsTerminal() {
				anyActive = true
				break
			}
		}
		if !anyActive {
			lane.cancelCur()
		}
	}
	return q.snapshotLocked(rec), nil
}

// Status returns a snapshot of changesetID's latest land entry.
func (q *LandQueue) Status(changesetID string) (LandEntry, error) {
	csID := strings.TrimSpace(changesetID)
	if csID == "" {
		return LandEntry{}, fmt.Errorf("%w: changeset_id is required", storage.ErrInvalid)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	rec, ok := q.byChangeset[csID]
	if !ok {
		return LandEntry{}, storage.ErrNotFound
	}
	return q.snapshotLocked(rec), nil
}

// List returns entries for key (or all lanes when key is zero): in-flight
// entries first, then queued ones in order, then (optionally) retained
// terminal entries, oldest first.
func (q *LandQueue) List(key LandQueueKey, includeTerminal bool) []LandEntry {
	q.mu.Lock()
	defer q.mu.Unlock()
	all := key.isZero()
	nkey := normalizeLandQueueKey(key)

	var lanes []*landLane
	if all {
		keys := make([]LandQueueKey, 0, len(q.lanes))
		for k := range q.lanes {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
		for _, k := range keys {
			lanes = append(lanes, q.lanes[k])
		}
	} else if lane, ok := q.lanes[nkey]; ok {
		lanes = []*landLane{lane}
	}
	var out []LandEntry
	for _, lane := range lanes {
		for _, r := range lane.active {
			if !r.entry.State.IsTerminal() {
				out = append(out, q.snapshotLocked(r))
			}
		}
		for _, r := range lane.queued {
			out = append(out, q.snapshotLocked(r))
		}
	}
	if includeTerminal {
		for _, r := range q.terminal {
			if all || r.entry.Key == nkey {
				out = append(out, q.snapshotLocked(r))
			}
		}
	}
	return out
}

// Wait blocks until changesetID reaches a terminal state or ctx is canceled.
func (q *LandQueue) Wait(ctx context.Context, changesetID string) (LandEntry, error) {
	csID := strings.TrimSpace(changesetID)
	q.mu.Lock()
	rec, ok := q.byChangeset[csID]
	if !ok {
		q.mu.Unlock()
		return LandEntry{}, storage.ErrNotFound
	}
	if rec.entry.State.IsTerminal() {
		snap := q.snapshotLocked(rec)
		q.mu.Unlock()
		return snap, nil
	}
	done := rec.done
	q.mu.Unlock()
	select {
	case <-done:
		q.mu.Lock()
		defer q.mu.Unlock()
		return q.snapshotLocked(rec), nil
	case <-ctx.Done():
		return LandEntry{}, ctx.Err()
	}
}

// Close stops accepting entries, cancels any in-flight validation, lets active
// lanes finish their in-flight landing batch within ctx, cancels remaining
// queued entries, and waits for lane workers to exit (or ctx to expire).
func (q *LandQueue) Close(ctx context.Context) error {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.closingCh)
		for _, lane := range q.lanes {
			if lane.cancelCur != nil {
				lane.cancelCur()
			}
		}
	}
	q.mu.Unlock()

	done := make(chan struct{})
	go func() {
		q.wg.Wait()
		close(done)
	}()
	if ctx == nil {
		<-done
		q.rootCancel()
		return nil
	}
	select {
	case <-done:
		q.rootCancel()
		return nil
	case <-ctx.Done():
		q.rootCancel()
		return ctx.Err()
	}
}

func (q *LandQueue) isClosed() bool {
	select {
	case <-q.closingCh:
		return true
	default:
		return q.rootCtx.Err() != nil
	}
}

func (q *LandQueue) runLane(lane *landLane) {
	defer q.wg.Done()
	defer q.cancelRemainingOnShutdown(lane)

	for {
		if q.isClosed() {
			return
		}
		if q.queuedCount(lane) == 0 {
			var idle <-chan time.Time
			var idleTimer *time.Timer
			if q.cfg.LaneIdleTimeout > 0 {
				idleTimer = time.NewTimer(q.cfg.LaneIdleTimeout)
				idle = idleTimer.C
			}
			select {
			case <-q.closingCh:
				stopTimer(idleTimer)
				return
			case <-q.rootCtx.Done():
				stopTimer(idleTimer)
				return
			case <-lane.wake:
				stopTimer(idleTimer)
			case <-idle:
				if q.tryReapLane(lane) {
					return
				}
				continue
			}
		}
		if q.cfg.BatchWindow > 0 && q.queuedCount(lane) < q.cfg.MaxBatchSize {
			if !q.sleep(q.cfg.BatchWindow) {
				return
			}
		}
		batch := q.nextCompatibleBatch(lane)
		if len(batch) == 0 {
			continue
		}
		err := q.processBatch(lane, batch, false)
		if q.isClosed() {
			return // cancelRemainingOnShutdown cancels everything still active or queued
		}
		var infra *landInfraError
		if errors.As(err, &infra) {
			delay := q.requeueActiveAfterInfraError(lane, infra.err)
			if delay > 0 && !q.sleep(delay) {
				return
			}
			continue
		}
		q.clearActive(lane)
	}
}

func stopTimer(t *time.Timer) {
	if t != nil {
		t.Stop()
	}
}

// sleep waits d or until the queue closes; it reports false on close.
func (q *LandQueue) sleep(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-q.closingCh:
		return false
	case <-q.rootCtx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (q *LandQueue) queuedCount(lane *landLane) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(lane.queued)
}

// tryReapLane removes an idle lane so its worker can exit.
func (q *LandQueue) tryReapLane(lane *landLane) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(lane.queued) > 0 || len(lane.active) > 0 || q.lanes[lane.key] != lane {
		return false
	}
	delete(q.lanes, lane.key)
	return true
}

func (q *LandQueue) cancelRemainingOnShutdown(lane *landLane) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, r := range append(append([]*landRecord(nil), lane.active...), lane.queued...) {
		if !r.entry.State.IsTerminal() {
			q.finishRecordLocked(lane, r, LandStateCanceled, "", "land queue closed")
		}
	}
	lane.active = nil
	lane.queued = nil
	lane.validating = nil
}

// clearActive ends a batch. Every member should be terminal by now; any that
// is not goes back to the head of the queue rather than being orphaned.
func (q *LandQueue) clearActive(lane *landLane) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var leftover []*landRecord
	for _, r := range lane.active {
		if !r.entry.State.IsTerminal() {
			r.entry.State = LandStateQueued
			r.entry.BatchID = ""
			leftover = append(leftover, r)
		}
	}
	lane.active = nil
	lane.validating = nil
	if len(leftover) > 0 {
		lane.queued = append(leftover, lane.queued...)
		recomputeLandPositions(lane)
	}
}

// requeueActiveAfterInfraError puts every non-terminal active entry back at
// the head of the queue in order (never blaming them), ends entries that ran
// out of infrastructure retries as LandStateErrored, and returns the backoff.
func (q *LandQueue) requeueActiveAfterInfraError(lane *landLane, cause error) time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	msg := "infrastructure error"
	if cause != nil {
		msg = cause.Error()
	}
	now := time.Now().UTC()
	maxAttempts := 0
	var requeue []*landRecord
	snapshot := append([]*landRecord(nil), lane.active...)
	for _, r := range snapshot {
		if r.entry.State.IsTerminal() {
			continue
		}
		r.entry.InfraAttempts++
		r.entry.LastError = msg
		if r.entry.InfraAttempts > q.cfg.MaxInfraRetries {
			q.finishRecordLocked(lane, r, LandStateErrored, "",
				fmt.Sprintf("land infrastructure kept failing after %d attempts (changeset not blamed; enqueue again): %s", r.entry.InfraAttempts, msg))
			continue
		}
		r.entry.State = LandStateQueued
		r.entry.BatchID = ""
		r.entry.UpdatedAt = now
		if r.entry.InfraAttempts > maxAttempts {
			maxAttempts = r.entry.InfraAttempts
		}
		requeue = append(requeue, r)
	}
	lane.active = nil
	lane.validating = nil
	lane.queued = append(requeue, lane.queued...)
	recomputeLandPositions(lane)
	if len(requeue) == 0 {
		return 0
	}
	slog.Warn("land queue requeued batch after infrastructure error", "lane", lane.key.String(), "entries", len(requeue), "attempt", maxAttempts, "error", msg)
	delay := q.cfg.InfraRetryBackoff
	for i := 1; i < maxAttempts && delay < q.cfg.InfraRetryMaxBackoff; i++ {
		delay *= 2
	}
	if delay > q.cfg.InfraRetryMaxBackoff {
		delay = q.cfg.InfraRetryMaxBackoff
	}
	return delay
}

// nextCompatibleBatch takes up to MaxBatchSize mutually path-disjoint
// entries off the queue. The oldest entry always comes first so conflicting
// entries never starve; entries with unknown edited paths run alone.
func (q *LandQueue) nextCompatibleBatch(lane *landLane) []*landRecord {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(lane.queued) == 0 || q.closed {
		return nil
	}
	var (
		selected  []*landRecord
		remaining []*landRecord
		usedPaths []string
		soloHead  bool
	)
	for _, rec := range lane.queued {
		if rec.entry.State.IsTerminal() {
			continue
		}
		if len(selected) == 0 {
			selected = append(selected, rec)
			if len(rec.entry.EditedPaths) == 0 {
				soloHead = true
			} else {
				usedPaths = append(usedPaths, rec.entry.EditedPaths...)
			}
			continue
		}
		if soloHead || len(selected) >= q.cfg.MaxBatchSize || len(rec.entry.EditedPaths) == 0 || anyPathOverlaps(usedPaths, rec.entry.EditedPaths) {
			remaining = append(remaining, rec)
			continue
		}
		selected = append(selected, rec)
		usedPaths = append(usedPaths, rec.entry.EditedPaths...)
	}
	lane.queued = remaining
	lane.active = append([]*landRecord(nil), selected...)
	recomputeLandPositions(lane)
	return selected
}
