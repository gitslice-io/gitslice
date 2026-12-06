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

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

// Close stops accepting entries, cancels every non-terminal entry (queued,
// validating, or waiting in a bisection half), and waits for lane workers to
// exit (or ctx to expire).
func (q *LandQueue) Close(ctx context.Context) error {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		for _, lane := range q.lanes {
			if lane.cancelCur != nil {
				lane.cancelCur()
			}
		}
		q.rootCancel()
	}
	q.mu.Unlock()

	done := make(chan struct{})
	go func() {
		q.wg.Wait()
		close(done)
	}()
	if ctx == nil {
		<-done
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (q *LandQueue) runLane(lane *landLane) {
	defer q.wg.Done()
	defer q.cancelRemainingOnShutdown(lane)

	for {
		if q.rootCtx.Err() != nil {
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
		if q.rootCtx.Err() != nil {
			return // cancelRemainingOnShutdown cancels everything still active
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

// processBatch validates a speculative batch and lands it in order on pass;
// on a real failure it isolates the culprit(s) by binary search while landing
// the healthy entries. It returns a *landInfraError to abort on an
// infrastructure error (the caller requeues every active entry).
func (q *LandQueue) processBatch(lane *landLane, batch []*landRecord, bisecting bool) error {
	active := q.filterActive(batch)
	if len(active) == 0 || q.rootCtx.Err() != nil {
		return nil
	}

	batchID, snapshots, valCtx, cancelVal := q.beginValidation(lane, active, bisecting)
	res, err := q.validator.ValidateBatch(valCtx, lane.key, snapshots)
	timedOut := errors.Is(valCtx.Err(), context.DeadlineExceeded)
	cancelVal()
	q.endValidation(lane)
	if q.rootCtx.Err() != nil {
		return nil
	}

	// Entries canceled while the validator ran are dropped.
	stillActive := q.filterActive(active)
	if len(stillActive) == 0 {
		return nil
	}
	if err != nil || timedOut {
		if err == nil {
			err = fmt.Errorf("batch validation timed out after %s", q.cfg.ValidationTimeout)
		}
		return &landInfraError{err: fmt.Errorf("validate batch: %w", err)}
	}

	if res.Passed {
		if len(stillActive) < len(active) {
			// Never land a combination that was not the one validated.
			return q.processBatch(lane, stillActive, bisecting)
		}
		return q.landValidatedBatch(lane, batchID, stillActive)
	}

	reason := strings.TrimSpace(res.FailureReason)
	if reason == "" {
		reason = "speculative batch validation failed"
	}
	if len(stillActive) == 1 {
		q.evictRecord(lane, stillActive[0], reason)
		return nil
	}
	if culpritID := strings.TrimSpace(res.FailedChangesetID); culpritID != "" {
		if idx := findRecordByChangeset(stillActive, culpritID); idx >= 0 {
			culprit := stillActive[idx]
			rest := make([]*landRecord, 0, len(stillActive)-1)
			rest = append(rest, stillActive[:idx]...)
			rest = append(rest, stillActive[idx+1:]...)
			q.evictRecord(lane, culprit, reason)
			return q.processBatch(lane, rest, true)
		}
	}

	// Binary-search bisection: land the healthy left half first, then
	// validate the right half against the updated head.
	q.markState(stillActive, LandStateBisecting)
	mid := len(stillActive) / 2
	left := append([]*landRecord(nil), stillActive[:mid]...)
	right := append([]*landRecord(nil), stillActive[mid:]...)
	if err := q.processBatch(lane, left, true); err != nil {
		return err
	}
	return q.processBatch(lane, right, true)
}

func (q *LandQueue) landValidatedBatch(lane *landLane, batchID string, batch []*landRecord) error {
	for _, rec := range batch {
		if q.rootCtx.Err() != nil {
			return nil
		}
		q.mu.Lock()
		if rec.entry.State.IsTerminal() {
			q.mu.Unlock()
			continue
		}
		rec.entry.State = LandStateLanding
		rec.entry.BatchID = batchID
		rec.entry.UpdatedAt = time.Now().UTC()
		snap := q.snapshotLocked(rec)
		landCtx := context.Context(q.rootCtx)
		if rec.values != nil {
			landCtx = landValuesContext{Context: q.rootCtx, values: rec.values}
		}
		q.mu.Unlock()

		commitID, err := q.lander.LandEntry(landCtx, lane.key, snap)
		if err != nil {
			if q.rootCtx.Err() != nil {
				return nil
			}
			if isRetryableLandError(err) {
				return &landInfraError{err: fmt.Errorf("land %s: %w", rec.entry.ChangesetID, err)}
			}
			// The entry itself cannot land: evict it, then re-validate the
			// rest of the batch on the new head before landing it.
			q.evictRecord(lane, rec, err.Error())
			rest := q.filterActive(batch)
			if len(rest) == 0 {
				return nil
			}
			return q.processBatch(lane, rest, true)
		}
		q.mu.Lock()
		if !rec.entry.State.IsTerminal() {
			rec.entry.InfraAttempts = 0
			q.finishRecordLocked(lane, rec, LandStateLanded, commitID, "")
		}
		q.mu.Unlock()
	}
	return nil
}

// landValuesContext has the lifetime of the queue and the values (the
// authenticated principal) of the Enqueue request.
type landValuesContext struct {
	context.Context
	values context.Context
}

func (c landValuesContext) Value(key any) any { return c.values.Value(key) }

// isRetryableLandError reports whether a lander error is a transient
// infrastructure error rather than something wrong with the changeset.
func isRetryableLandError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrLandRetryable) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Internal, codes.Aborted:
			return true
		}
	}
	return false
}

func (q *LandQueue) beginValidation(lane *landLane, active []*landRecord, bisecting bool) (string, []LandEntry, context.Context, context.CancelFunc) {
	q.mu.Lock()
	defer q.mu.Unlock()
	lane.batchSeq++
	batchID := fmt.Sprintf("%s#b%d", lane.key.String(), lane.batchSeq)
	state := LandStateValidating
	if bisecting {
		state = LandStateBisecting
	}
	now := time.Now().UTC()
	snaps := make([]LandEntry, 0, len(active))
	for _, rec := range active {
		if rec.entry.State.IsTerminal() {
			continue
		}
		rec.entry.State = state
		rec.entry.BatchID = batchID
		rec.entry.Position = 0
		rec.entry.ValidationAttempts++
		rec.entry.UpdatedAt = now
		snaps = append(snaps, q.snapshotLocked(rec))
	}
	lane.validating = append([]*landRecord(nil), active...)
	valCtx, cancel := context.WithTimeout(q.rootCtx, q.cfg.ValidationTimeout)
	lane.cancelCur = cancel
	return batchID, snaps, valCtx, cancel
}

func (q *LandQueue) endValidation(lane *landLane) {
	q.mu.Lock()
	lane.cancelCur = nil
	lane.validating = nil
	q.mu.Unlock()
}

func (q *LandQueue) markState(records []*landRecord, state LandEntryState) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now().UTC()
	for _, rec := range records {
		if !rec.entry.State.IsTerminal() {
			rec.entry.State = state
			rec.entry.UpdatedAt = now
		}
	}
}

func (q *LandQueue) evictRecord(lane *landLane, rec *landRecord, reason string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.finishRecordLocked(lane, rec, LandStateEvicted, "", reason)
}

func (q *LandQueue) filterActive(records []*landRecord) []*landRecord {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]*landRecord, 0, len(records))
	for _, r := range records {
		if r != nil && !r.entry.State.IsTerminal() {
			out = append(out, r)
		}
	}
	return out
}

// finishRecordLocked moves rec to a terminal state, removes it from the
// lane, wakes Wait callers, and retains it (bounded) for Status and List.
func (q *LandQueue) finishRecordLocked(lane *landLane, rec *landRecord, state LandEntryState, commitID, reason string) {
	if rec.entry.State.IsTerminal() {
		return
	}
	now := time.Now().UTC()
	rec.entry.State = state
	rec.entry.Position = 0
	rec.entry.CommitID = strings.TrimSpace(commitID)
	rec.entry.FailureReason = strings.TrimSpace(reason)
	rec.entry.UpdatedAt = now
	completed := now
	rec.entry.CompletedAt = &completed
	rec.values = nil
	close(rec.done)
	if lane != nil {
		lane.queued = removeLandRecord(lane.queued, rec)
		lane.active = removeLandRecord(lane.active, rec)
		recomputeLandPositions(lane)
	}
	q.terminal = append(q.terminal, rec)
	if over := len(q.terminal) - q.cfg.MaxRetainedTerminal; over > 0 {
		for _, old := range q.terminal[:over] {
			if q.byChangeset[old.entry.ChangesetID] == old {
				delete(q.byChangeset, old.entry.ChangesetID)
			}
		}
		q.terminal = append(q.terminal[:0], q.terminal[over:]...)
	}
}

func recomputeLandPositions(lane *landLane) {
	for i, r := range lane.queued {
		r.entry.Position = i + 1
	}
}

func (q *LandQueue) snapshotLocked(rec *landRecord) LandEntry {
	cp := rec.entry
	if len(rec.entry.EditedPaths) > 0 {
		cp.EditedPaths = append([]string(nil), rec.entry.EditedPaths...)
	}
	if rec.entry.CompletedAt != nil {
		t := *rec.entry.CompletedAt
		cp.CompletedAt = &t
	}
	return cp
}

func removeLandRecord(list []*landRecord, target *landRecord) []*landRecord {
	out := list[:0]
	for _, r := range list {
		if r != target {
			out = append(out, r)
		}
	}
	return out
}

func findRecordByChangeset(list []*landRecord, changesetID string) int {
	for i, r := range list {
		if r != nil && r.entry.ChangesetID == changesetID {
			return i
		}
	}
	return -1
}

func normalizeLandPaths(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, p := range in {
		cleaned := canonicalCleanPath(p)
		if cleaned == "" || cleaned == "/" {
			continue
		}
		if _, ok := seen[cleaned]; ok {
			continue
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	sort.Strings(out)
	return out
}

func anyPathOverlaps(a, b []string) bool {
	for _, pa := range a {
		for _, pb := range b {
			if pathsOverlap(pa, pb) {
				return true
			}
		}
	}
	return false
}

// ServiceBatchValidator wires LandQueue validation to ChangesetService and
// CheckService. For every changeset in the batch it re-reads the stored
// changeset and gates on: draft status, unchanged current patchset, no
// unresolved conflicts, path-disjointness from earlier batch members,
// submitExtras (owners / .gitslice approvals / folder and merge-rule
// required checks), and every required check passing on the current
// patchset. Because Gitslice lands each changeset by per-path pushrebase,
// a path-disjoint batch of individually ready changesets composes, so these
// readiness failures are attributed directly (FailedChangesetID) without
// bisection.
//
// TipValidator, when set, is then run on the combined batch (e.g. a CI build
// of the speculative tip); its failures carry no culprit, so the LandQueue
// bisects the batch to find it. Store/read errors are returned as errors
// (infrastructure; the batch is retried, nobody is evicted).
type ServiceBatchValidator struct {
	Changesets   *ChangesetService
	Checks       *CheckService
	TipValidator BatchValidator
}

// ValidateBatch implements BatchValidator.
func (v *ServiceBatchValidator) ValidateBatch(ctx context.Context, key LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
	if v == nil || v.Changesets == nil {
		return BatchValidationResult{}, fmt.Errorf("service batch validator is not configured")
	}
	if len(batch) == 0 {
		return BatchValidationResult{Passed: true}, nil
	}
	fail := func(entry LandEntry, conflict bool, format string, args ...any) (BatchValidationResult, error) {
		return BatchValidationResult{
			Passed:            false,
			FailedChangesetID: entry.ChangesetID,
			FailureReason:     fmt.Sprintf(format, args...),
			Conflict:          conflict,
		}, nil
	}
	var batchPaths []string
	for _, entry := range batch {
		cs, err := v.Changesets.Changesets.Get(ctx, entry.ChangesetID)
		if errors.Is(err, storage.ErrNotFound) {
			return fail(entry, false, "changeset not found")
		}
		if err != nil {
			return BatchValidationResult{}, fmt.Errorf("load changeset %s: %w", entry.ChangesetID, err)
		}
		if cs.GetStatus() == "submitted" || cs.GetStatus() == "pending_publish" {
			continue
		}
		if cs.GetStatus() != "draft" {
			return fail(entry, false, "changeset status is %q", cs.GetStatus())
		}
		cur := currentPatchset(cs)
		if cur == nil {
			return fail(entry, false, "changeset has no patchset")
		}
		if expected := acceptedExpectedPatchset(cs, entry.ExpectedCurrentPatchsetID); expected != "" && expected != cur.GetId() {
			return fail(entry, true, "changeset patchset changed while queued")
		}
		if len(cur.GetConflicts()) > 0 {
			return fail(entry, true, "changeset has unresolved conflicts at %s", conflictPathList(cur.GetConflicts()))
		}
		edited := collectPatchsetEditedPaths(cur)
		if anyPathOverlaps(batchPaths, edited) {
			return fail(entry, true, "edited paths overlap an earlier changeset in the speculative batch")
		}
		batchPaths = append(batchPaths, edited...)

		extra, err := v.Changesets.submitExtras(ctx, cs)
		if err != nil {
			if isSubmitRefusal(err) {
				return fail(entry, false, "%s", status.Convert(err).Message())
			}
			return BatchValidationResult{}, fmt.Errorf("submit requirements for %s: %w", entry.ChangesetID, err)
		}
		required := map[string]struct{}{}
		for _, list := range [][]string{cs.GetSubmitRequirements().GetRequiredChecks(), cur.GetSubmitRequirements().GetRequiredChecks(), extra.RequiredChecks} {
			for _, name := range list {
				if n := strings.TrimSpace(name); n != "" {
					required[n] = struct{}{}
				}
			}
		}
		if len(required) == 0 || v.Checks == nil || v.Checks.Checks == nil {
			continue
		}
		runs, err := v.Checks.Checks.ListCheckRuns(ctx, cs.GetId(), cur.GetId())
		if err != nil {
			return BatchValidationResult{}, fmt.Errorf("list check runs for %s: %w", entry.ChangesetID, err)
		}
		latest := latestCheckRunsByName(runs)
		names := make([]string, 0, len(required))
		for name := range required {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if extra.CheckStatuses[name] == storage.CheckStatusPass {
				continue
			}
			run := latest[name]
			if run == nil {
				return fail(entry, false, "required check %q has no result", name)
			}
			if run.GetStatus() != "passed" {
				return fail(entry, false, "required check %q status is %s", name, run.GetStatus())
			}
		}
	}
	if v.TipValidator != nil {
		return v.TipValidator.ValidateBatch(ctx, key, batch)
	}
	return BatchValidationResult{Passed: true}, nil
}

// isSubmitRefusal reports whether err is a deliberate refusal about the
// changeset (as opposed to an infrastructure failure).
func isSubmitRefusal(err error) bool {
	switch status.Code(err) {
	case codes.FailedPrecondition, codes.PermissionDenied, codes.InvalidArgument, codes.NotFound:
		return true
	}
	return false
}

// ServiceBatchLander lands an entry with ChangesetService.SubmitChangeset in
// the context of the principal that enqueued it (so every submit gate and
// authorization check runs again at land time).
type ServiceBatchLander struct {
	Changesets *ChangesetService
}

// LandEntry implements BatchLander.
func (l *ServiceBatchLander) LandEntry(ctx context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
	if l == nil || l.Changesets == nil {
		return "", fmt.Errorf("service batch lander is not configured")
	}
	res, err := l.Changesets.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               entry.ChangesetID,
		ExpectedCurrentPatchsetId: entry.ExpectedCurrentPatchsetID,
	})
	if err != nil {
		return "", err
	}
	if cid := strings.TrimSpace(res.GetNewRefCommitId()); cid != "" {
		return cid, nil
	}
	return strings.TrimSpace(res.GetCommitId()), nil
}

// ServiceLandQueue is the authorized land queue API: it takes the submitter
// from the authenticated context, authorizes submit when enqueuing, and
// derives the lane key and edited paths from the stored changeset.
type ServiceLandQueue struct {
	queue      *LandQueue
	changesets *ChangesetService
}

// NewServiceLandQueue constructs a LandQueue wired to ChangesetService and
// CheckService behind the authorized ServiceLandQueue API.
func NewServiceLandQueue(changesets *ChangesetService, checks *CheckService, cfg LandQueueConfig) *ServiceLandQueue {
	return &ServiceLandQueue{
		queue: NewLandQueue(
			&ServiceBatchValidator{Changesets: changesets, Checks: checks},
			&ServiceBatchLander{Changesets: changesets},
			cfg,
		),
		changesets: changesets,
	}
}

// Queue exposes the underlying LandQueue for server-internal callers.
func (s *ServiceLandQueue) Queue() *LandQueue { return s.queue }

// Submit authorizes and enqueues an async land intent for changesetID.
func (s *ServiceLandQueue) Submit(ctx context.Context, changesetID, expectedPatchsetID string) (LandEntry, error) {
	if s == nil || s.queue == nil || s.changesets == nil {
		return LandEntry{}, status.Error(codes.FailedPrecondition, "land queue is not configured")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return LandEntry{}, err
	}
	cs, err := s.changesets.getChangesetForAction(ctx, subjectID, changesetID, authz.ActionSubmit)
	if err != nil {
		return LandEntry{}, err
	}
	if err := s.changesets.requireNotFollowerProtected(ctx, cs); err != nil {
		return LandEntry{}, err
	}
	if cs.GetStatus() != "draft" {
		return LandEntry{}, status.Errorf(codes.FailedPrecondition, "cannot queue %s changeset for landing", cs.GetStatus())
	}
	cur := currentPatchset(cs)
	if cur == nil {
		return LandEntry{}, status.Error(codes.FailedPrecondition, "changeset has no patchset")
	}
	if expected := acceptedExpectedPatchset(cs, expectedPatchsetID); expected != "" && expected != cur.GetId() {
		return LandEntry{}, status.Error(codes.Aborted, "changeset patchset changed")
	}
	if len(cur.GetConflicts()) > 0 {
		return LandEntry{}, status.Errorf(codes.FailedPrecondition, "changeset has unresolved conflicts at %s", conflictPathList(cur.GetConflicts()))
	}
	entry, err := s.queue.Enqueue(ctx, LandRequest{
		Account:                   cs.GetAuthoringSlice().GetAccount(),
		Slice:                     cs.GetAuthoringSlice().GetSlice(),
		TargetRef:                 cs.GetTargetRef(),
		ChangesetID:               cs.GetId(),
		ExpectedCurrentPatchsetID: cur.GetId(),
		EditedPaths:               collectPatchsetEditedPaths(cur),
		SubmittedBy:               subjectID,
	})
	if err != nil {
		return LandEntry{}, landQueueGRPCError(err)
	}
	return entry, nil
}

// Cancel authorizes and cancels a queued land intent.
func (s *ServiceLandQueue) Cancel(ctx context.Context, changesetID string) (LandEntry, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return LandEntry{}, err
	}
	if _, err := s.changesets.getChangesetForAction(ctx, subjectID, changesetID, authz.ActionSubmit); err != nil {
		return LandEntry{}, err
	}
	entry, err := s.queue.Cancel(changesetID)
	if err != nil {
		return entry, landQueueGRPCError(err)
	}
	return entry, nil
}

// Status returns the land entry of a changeset the caller may read.
func (s *ServiceLandQueue) Status(ctx context.Context, changesetID string) (LandEntry, error) {
	if _, err := s.changesets.getChangesetForAction(ctx, optionalSubject(ctx), changesetID, authz.ActionRead); err != nil {
		return LandEntry{}, err
	}
	entry, err := s.queue.Status(changesetID)
	if err != nil {
		return LandEntry{}, landQueueGRPCError(err)
	}
	return entry, nil
}

// Wait blocks until a changeset the caller may read finishes landing.
func (s *ServiceLandQueue) Wait(ctx context.Context, changesetID string) (LandEntry, error) {
	if _, err := s.changesets.getChangesetForAction(ctx, optionalSubject(ctx), changesetID, authz.ActionRead); err != nil {
		return LandEntry{}, err
	}
	entry, err := s.queue.Wait(ctx, changesetID)
	if err != nil {
		return LandEntry{}, landQueueGRPCError(err)
	}
	return entry, nil
}

// List lists the land lane of a slice the caller may read.
func (s *ServiceLandQueue) List(ctx context.Context, slice *corev1.SliceRef, targetRef string, includeTerminal bool) ([]LandEntry, error) {
	if slice == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	if _, err := resolveAuthorizedSlice(ctx, s.changesets.Auth, s.changesets.Slices, optionalSubject(ctx), slice, authz.ActionRead); err != nil {
		return nil, err
	}
	return s.queue.List(LandQueueKey{Account: slice.GetAccount(), Slice: slice.GetSlice(), TargetRef: targetRef}, includeTerminal), nil
}

// Close shuts the queue down.
func (s *ServiceLandQueue) Close(ctx context.Context) error { return s.queue.Close(ctx) }

func landQueueGRPCError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrLandQueueClosed):
		return status.Error(codes.Unavailable, err.Error())
	case errors.Is(err, ErrLandEntryTerminal), errors.Is(err, ErrLandEntryLanding):
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return grpcError(err)
}
