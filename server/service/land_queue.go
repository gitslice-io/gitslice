package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/server/authctx"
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
	defaultLandMaxBatchSize         = 6
	maxLandBatchSizeLimit           = 64
	landBatchConcurrency            = 8
	defaultLandBatchWindow          = 25 * time.Millisecond
	defaultLandValidationTimeout    = 5 * time.Minute
	defaultLandRetainedTerminal     = 1024
	defaultLandMaxInfraRetries      = 5
	defaultLandInfraRetryBackoff    = 250 * time.Millisecond
	defaultLandInfraRetryMaxDelay   = 15 * time.Second
	defaultLandPendingChecksBackoff = 2 * time.Second
	defaultLandLaneIdleTimeout      = 2 * time.Minute
	defaultLandLeaseTTL             = 2 * time.Minute
	defaultLandLeaseRetryBackoff    = 500 * time.Millisecond
	defaultLandStoreTimeout         = 5 * time.Second
	defaultLandWaitPollInterval     = 50 * time.Millisecond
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
	AutoMerge                 bool
	WaitForChecks             bool
	OverrideChecks            []string
	OverrideReason            string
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
	AutoMerge                 bool
	WaitForChecks             bool
	OverrideChecks            []string
	OverrideReason            string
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
	// PendingChecks indicates the culprit entry has wait_for_checks enabled
	// and is waiting for in-progress required checks to complete, so it should
	// stay queued without being evicted or counting as an infra error.
	PendingChecks bool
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
	// PendingChecksBackoff controls how long a lane waits before re-checking
	// an entry that is waiting on in-progress required checks (default 2s, or
	// InfraRetryBackoff when a custom non-default InfraRetryBackoff is set).
	PendingChecksBackoff time.Duration
	// LaneIdleTimeout reaps a lane worker after it has been idle this long
	// (default 2m; <0 disables reaping).
	LaneIdleTimeout time.Duration
	// Store optionally persists land queue entries so queued merges survive
	// server restarts / blue-green deploys and reads are cluster-wide.
	Store storage.LandQueueStore
	// Coordinator optionally coordinates per-lane execution across horizontal
	// replicas using distributed leases ("land_queue:<lane>").
	Coordinator storage.LeaseCoordinator
	// NodeID identifies this replica when acquiring per-lane leases.
	NodeID string
	// LeaseTTL bounds each per-lane lease (renewed via storage.KeepLeaseAlive;
	// default 2m).
	LeaseTTL time.Duration
	// LeaseRetryBackoff controls how long a lane waits before retrying when
	// another replica holds the lane lease (default 500ms).
	LeaseRetryBackoff time.Duration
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
	infraDefault := cfg.InfraRetryBackoff <= 0 || cfg.InfraRetryBackoff == defaultLandInfraRetryBackoff
	if cfg.InfraRetryBackoff <= 0 {
		cfg.InfraRetryBackoff = defaultLandInfraRetryBackoff
	}
	if cfg.InfraRetryMaxBackoff <= 0 {
		cfg.InfraRetryMaxBackoff = defaultLandInfraRetryMaxDelay
	}
	if cfg.InfraRetryMaxBackoff < cfg.InfraRetryBackoff {
		cfg.InfraRetryMaxBackoff = cfg.InfraRetryBackoff
	}
	if cfg.PendingChecksBackoff <= 0 {
		if infraDefault {
			cfg.PendingChecksBackoff = max(defaultLandPendingChecksBackoff, cfg.InfraRetryBackoff)
		} else {
			cfg.PendingChecksBackoff = cfg.InfraRetryBackoff
		}
	}
	if cfg.LaneIdleTimeout == 0 {
		cfg.LaneIdleTimeout = defaultLandLaneIdleTimeout
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = defaultLandLeaseTTL
	}
	if cfg.LeaseRetryBackoff <= 0 {
		cfg.LeaseRetryBackoff = defaultLandLeaseRetryBackoff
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
	started    bool
}

// landInfraError aborts batch processing so the active batch is requeued.
type landInfraError struct{ err error }

func (e *landInfraError) Error() string { return e.err.Error() }
func (e *landInfraError) Unwrap() error { return e.err }

// LandQueue coordinates per-(slice, target_ref) speculative batched landing
// with automatic binary-search bisection on batch failures.
type LandQueue struct {
	cfg        LandQueueConfig
	validator  BatchValidator
	lander     BatchLander
	instanceID string
	leaseOwner string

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

func newLandQueueInstanceID() string {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("%x", time.Now().UnixNano())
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
	ncfg := normalizeLandQueueConfig(cfg)
	instID := newLandQueueInstanceID()
	owner := strings.TrimSpace(ncfg.NodeID)
	if owner == "" {
		owner = "land-" + instID
	} else {
		owner = storage.FormatLeaseOwner(owner, "")
	}
	return &LandQueue{
		cfg:         ncfg,
		validator:   validator,
		lander:      lander,
		instanceID:  instID,
		leaseOwner:  owner,
		closingCh:   make(chan struct{}),
		rootCtx:     rootCtx,
		rootCancel:  rootCancel,
		lanes:       make(map[LandQueueKey]*landLane),
		byChangeset: make(map[string]*landRecord),
	}
}

func toStorageLandQueueEntry(e LandEntry) storage.LandQueueEntry {
	key := normalizeLandQueueKey(e.Key)
	out := storage.LandQueueEntry{
		ID:                 strings.TrimSpace(e.ID),
		Account:            key.Account,
		SliceName:          key.Slice,
		TargetRef:          key.TargetRef,
		ChangesetID:        strings.TrimSpace(e.ChangesetID),
		ExpectedPatchsetID: strings.TrimSpace(e.ExpectedCurrentPatchsetID),
		SubmittedBy:        strings.TrimSpace(e.SubmittedBy),
		State:              string(e.State),
		BatchID:            strings.TrimSpace(e.BatchID),
		CommitID:           strings.TrimSpace(e.CommitID),
		FailureReason:      strings.TrimSpace(e.FailureReason),
		LastError:          strings.TrimSpace(e.LastError),
		ValidationAttempts: e.ValidationAttempts,
		InfraAttempts:      e.InfraAttempts,
		CreatedAt:          e.EnqueuedAt.UTC(),
		UpdatedAt:          e.UpdatedAt.UTC(),
	}
	if len(e.EditedPaths) > 0 {
		out.EditedPaths = append([]string(nil), e.EditedPaths...)
	}
	if e.CompletedAt != nil && !e.CompletedAt.IsZero() {
		t := e.CompletedAt.UTC()
		out.FinishedAt = &t
	}
	return out
}

func fromStorageLandQueueEntry(e storage.LandQueueEntry) LandEntry {
	out := LandEntry{
		ID: strings.TrimSpace(e.ID),
		Key: normalizeLandQueueKey(LandQueueKey{
			Account:   e.Account,
			Slice:     e.SliceName,
			TargetRef: e.TargetRef,
		}),
		ChangesetID:               strings.TrimSpace(e.ChangesetID),
		ExpectedCurrentPatchsetID: strings.TrimSpace(e.ExpectedPatchsetID),
		EditedPaths:               normalizeLandPaths(e.EditedPaths),
		SubmittedBy:               strings.TrimSpace(e.SubmittedBy),
		State:                     LandEntryState(strings.TrimSpace(e.State)),
		BatchID:                   strings.TrimSpace(e.BatchID),
		CommitID:                  strings.TrimSpace(e.CommitID),
		FailureReason:             strings.TrimSpace(e.FailureReason),
		LastError:                 strings.TrimSpace(e.LastError),
		ValidationAttempts:        e.ValidationAttempts,
		InfraAttempts:             e.InfraAttempts,
		EnqueuedAt:                e.CreatedAt.UTC(),
		UpdatedAt:                 e.UpdatedAt.UTC(),
	}
	if e.FinishedAt != nil && !e.FinishedAt.IsZero() {
		t := e.FinishedAt.UTC()
		out.CompletedAt = &t
	}
	return out
}

func (q *LandQueue) persistEntry(e LandEntry) {
	if q.cfg.Store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultLandStoreTimeout)
	defer cancel()
	if err := q.cfg.Store.UpsertLandQueueEntry(ctx, toStorageLandQueueEntry(e)); err != nil {
		slog.Warn("land queue persist entry failed", "id", e.ID, "changeset_id", e.ChangesetID, "state", e.State, "error", err)
	}
}

func (q *LandQueue) persistEntries(entries []LandEntry) {
	if q.cfg.Store == nil || len(entries) == 0 {
		return
	}
	for _, e := range entries {
		q.persistEntry(e)
	}
}

func pickFresherLandEntry(local, remote LandEntry) LandEntry {
	if local.ID == remote.ID {
		if remote.State.IsTerminal() && !local.State.IsTerminal() {
			return remote
		}
		if local.State.IsTerminal() && !remote.State.IsTerminal() {
			return local
		}
		if remote.UpdatedAt.After(local.UpdatedAt) {
			if remote.Position == 0 && !remote.State.IsTerminal() {
				remote.Position = local.Position
			}
			return remote
		}
		return local
	}
	if !remote.State.IsTerminal() && local.State.IsTerminal() {
		return remote
	}
	if !local.State.IsTerminal() && remote.State.IsTerminal() {
		return local
	}
	if remote.EnqueuedAt.After(local.EnqueuedAt) {
		return remote
	}
	if local.EnqueuedAt.After(remote.EnqueuedAt) {
		return local
	}
	if remote.UpdatedAt.After(local.UpdatedAt) {
		return remote
	}
	return local
}

func (q *LandQueue) ensureLaneLocked(key LandQueueKey) (*landLane, bool) {
	lane, ok := q.lanes[key]
	if !ok {
		lane = &landLane{key: key, wake: make(chan struct{}, 1)}
		q.lanes[key] = lane
	}
	startedNow := false
	if !lane.started {
		lane.started = true
		startedNow = true
		q.wg.Add(1)
		go q.runLane(lane)
	}
	return lane, startedNow
}

func wakeLane(lane *landLane) {
	if lane == nil {
		return
	}
	select {
	case lane.wake <- struct{}{}:
	default:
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
	expectedPatchset := strings.TrimSpace(req.ExpectedCurrentPatchsetID)
	edited := normalizeLandPaths(req.EditedPaths)

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return LandEntry{}, ErrLandQueueClosed
	}
	if existing, ok := q.byChangeset[csID]; ok && !existing.entry.State.IsTerminal() {
		if existing.entry.Key == key &&
			(expectedPatchset == "" || existing.entry.ExpectedCurrentPatchsetID == expectedPatchset) {
			snap := q.snapshotLocked(existing)
			q.mu.Unlock()
			return snap, nil
		}
		q.mu.Unlock()
		return LandEntry{}, fmt.Errorf("%w: changeset %s is already active in land queue", storage.ErrConflict, csID)
	}
	q.mu.Unlock()

	if q.cfg.Store != nil {
		stored, err := q.cfg.Store.GetLatestLandQueueEntryByChangeset(ctx, csID)
		if err == nil && !storage.IsTerminalLandQueueState(stored.State) {
			se := fromStorageLandQueueEntry(stored)
			if se.Key == key && (expectedPatchset == "" || se.ExpectedCurrentPatchsetID == expectedPatchset) {
				return se, nil
			}
			return LandEntry{}, fmt.Errorf("%w: changeset %s is already active in land queue", storage.ErrConflict, csID)
		}
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return LandEntry{}, err
		}
	}

	now := time.Now().UTC()
	rec := &landRecord{
		entry: LandEntry{
			ID:                        fmt.Sprintf("land-%s-%d", q.instanceID, q.idSeq.Add(1)),
			Key:                       key,
			ChangesetID:               csID,
			ExpectedCurrentPatchsetID: expectedPatchset,
			EditedPaths:               edited,
			SubmittedBy:               strings.TrimSpace(req.SubmittedBy),
			State:                     LandStateQueued,
			EnqueuedAt:                now,
			UpdatedAt:                 now,
			AutoMerge:                 req.AutoMerge,
			WaitForChecks:             req.WaitForChecks,
			OverrideChecks:            append([]string(nil), req.OverrideChecks...),
			OverrideReason:            strings.TrimSpace(req.OverrideReason),
		},
		done:   make(chan struct{}),
		values: context.WithoutCancel(ctx),
	}

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return LandEntry{}, ErrLandQueueClosed
	}
	if existing, ok := q.byChangeset[csID]; ok && !existing.entry.State.IsTerminal() {
		if existing.entry.Key == key &&
			(expectedPatchset == "" || existing.entry.ExpectedCurrentPatchsetID == expectedPatchset) {
			snap := q.snapshotLocked(existing)
			q.mu.Unlock()
			return snap, nil
		}
		q.mu.Unlock()
		return LandEntry{}, fmt.Errorf("%w: changeset %s is already active in land queue", storage.ErrConflict, csID)
	}
	q.byChangeset[csID] = rec
	initialSnap := q.snapshotLocked(rec)
	if q.cfg.Store == nil {
		lane, _ := q.ensureLaneLocked(key)
		lane.queued = append(lane.queued, rec)
		recomputeLandPositions(lane)
		snap := q.snapshotLocked(rec)
		wakeLane(lane)
		q.mu.Unlock()
		return snap, nil
	}
	q.mu.Unlock()

	if err := q.cfg.Store.UpsertLandQueueEntry(ctx, toStorageLandQueueEntry(initialSnap)); err != nil {
		q.mu.Lock()
		if q.byChangeset[csID] == rec {
			delete(q.byChangeset, csID)
		}
		q.mu.Unlock()
		return LandEntry{}, err
	}

	q.mu.Lock()
	if rec.entry.State.IsTerminal() {
		snap := q.snapshotLocked(rec)
		q.mu.Unlock()
		return snap, nil
	}
	if q.closed {
		if q.byChangeset[csID] == rec {
			delete(q.byChangeset, csID)
		}
		q.mu.Unlock()
		return LandEntry{}, ErrLandQueueClosed
	}
	lane, _ := q.ensureLaneLocked(key)
	lane.queued = append(lane.queued, rec)
	recomputeLandPositions(lane)
	snap := q.snapshotLocked(rec)
	wakeLane(lane)
	q.mu.Unlock()
	return snap, nil
}

// Cancel cancels a queued, validating, or bisecting entry. A canceled entry
// is never landed. Entries already landing cannot be canceled.
func (q *LandQueue) Cancel(changesetID string) (LandEntry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultLandStoreTimeout)
	defer cancel()
	return q.CancelContext(ctx, changesetID)
}

// CancelContext cancels a queued, validating, or bisecting entry using ctx for
// durable store updates.
func (q *LandQueue) CancelContext(ctx context.Context, changesetID string) (LandEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	csID := strings.TrimSpace(changesetID)
	if csID == "" {
		return LandEntry{}, fmt.Errorf("%w: changeset_id is required", storage.ErrInvalid)
	}
	q.mu.Lock()
	rec, ok := q.byChangeset[csID]
	if ok {
		if rec.entry.State.IsTerminal() {
			snap := q.snapshotLocked(rec)
			q.mu.Unlock()
			return snap, ErrLandEntryTerminal
		}
		if rec.entry.State == LandStateLanding {
			snap := q.snapshotLocked(rec)
			q.mu.Unlock()
			return snap, ErrLandEntryLanding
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
		snap := q.snapshotLocked(rec)
		q.mu.Unlock()
		q.persistEntry(snap)
		return snap, nil
	}
	q.mu.Unlock()

	if q.cfg.Store == nil {
		return LandEntry{}, storage.ErrNotFound
	}
	stored, err := q.cfg.Store.GetLatestLandQueueEntryByChangeset(ctx, csID)
	if err != nil {
		return LandEntry{}, err
	}
	se := fromStorageLandQueueEntry(stored)
	if se.State.IsTerminal() {
		return se, ErrLandEntryTerminal
	}
	if se.State == LandStateLanding {
		return se, ErrLandEntryLanding
	}
	now := time.Now().UTC()
	se.State = LandStateCanceled
	se.Position = 0
	se.FailureReason = "canceled by caller"
	se.UpdatedAt = now
	completed := now
	se.CompletedAt = &completed
	if err := q.cfg.Store.UpsertLandQueueEntry(ctx, toStorageLandQueueEntry(se)); err != nil {
		return LandEntry{}, err
	}
	return se, nil
}

// Status returns a snapshot of changesetID's latest land entry.
func (q *LandQueue) Status(changesetID string) (LandEntry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultLandStoreTimeout)
	defer cancel()
	return q.StatusContext(ctx, changesetID)
}

// StatusContext returns a snapshot of changesetID's latest land entry, reading
// from Store when configured so any replica returns cluster-wide state.
func (q *LandQueue) StatusContext(ctx context.Context, changesetID string) (LandEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	csID := strings.TrimSpace(changesetID)
	if csID == "" {
		return LandEntry{}, fmt.Errorf("%w: changeset_id is required", storage.ErrInvalid)
	}
	q.mu.Lock()
	var (
		local    LandEntry
		hasLocal bool
	)
	if rec, ok := q.byChangeset[csID]; ok {
		local = q.snapshotLocked(rec)
		hasLocal = true
	}
	q.mu.Unlock()

	if q.cfg.Store == nil {
		if !hasLocal {
			return LandEntry{}, storage.ErrNotFound
		}
		return local, nil
	}
	stored, err := q.cfg.Store.GetLatestLandQueueEntryByChangeset(ctx, csID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			if hasLocal {
				return local, nil
			}
			return LandEntry{}, storage.ErrNotFound
		}
		if hasLocal {
			slog.Warn("land queue store status read failed; using in-memory snapshot", "changeset_id", csID, "error", err)
			return local, nil
		}
		return LandEntry{}, err
	}
	remote := fromStorageLandQueueEntry(stored)
	if !hasLocal {
		return remote, nil
	}
	return pickFresherLandEntry(local, remote), nil
}

// Get returns a snapshot of a land entry by entry ID.
func (q *LandQueue) Get(id string) (LandEntry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultLandStoreTimeout)
	defer cancel()
	return q.GetContext(ctx, id)
}

// GetContext returns a snapshot of a land entry by entry ID, reading from
// Store when configured.
func (q *LandQueue) GetContext(ctx context.Context, id string) (LandEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return LandEntry{}, fmt.Errorf("%w: id is required", storage.ErrInvalid)
	}
	var (
		local    LandEntry
		hasLocal bool
	)
	q.mu.Lock()
	for _, rec := range q.byChangeset {
		if rec.entry.ID == id {
			local = q.snapshotLocked(rec)
			hasLocal = true
			break
		}
	}
	if !hasLocal {
		for _, rec := range q.terminal {
			if rec.entry.ID == id {
				local = q.snapshotLocked(rec)
				hasLocal = true
				break
			}
		}
	}
	q.mu.Unlock()

	if q.cfg.Store == nil {
		if !hasLocal {
			return LandEntry{}, storage.ErrNotFound
		}
		return local, nil
	}
	stored, err := q.cfg.Store.GetLandQueueEntry(ctx, id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			if hasLocal {
				return local, nil
			}
			return LandEntry{}, storage.ErrNotFound
		}
		if hasLocal {
			slog.Warn("land queue store get failed; using in-memory snapshot", "id", id, "error", err)
			return local, nil
		}
		return LandEntry{}, err
	}
	remote := fromStorageLandQueueEntry(stored)
	if !hasLocal {
		return remote, nil
	}
	return pickFresherLandEntry(local, remote), nil
}

func (q *LandQueue) listLocalLocked(key LandQueueKey, includeTerminal bool) []LandEntry {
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

// List returns entries for key (or all lanes when key is zero): in-flight
// entries first, then queued ones in order, then (optionally) retained
// terminal entries, oldest first.
func (q *LandQueue) List(key LandQueueKey, includeTerminal bool) []LandEntry {
	ctx, cancel := context.WithTimeout(context.Background(), defaultLandStoreTimeout)
	defer cancel()
	return q.ListContext(ctx, key, includeTerminal)
}

// ListContext returns entries for key (or all lanes when key is zero), merging
// Store state when configured so any replica returns cluster-wide entries.
func (q *LandQueue) ListContext(ctx context.Context, key LandQueueKey, includeTerminal bool) []LandEntry {
	if ctx == nil {
		ctx = context.Background()
	}
	q.mu.Lock()
	local := q.listLocalLocked(key, includeTerminal)
	q.mu.Unlock()

	if q.cfg.Store == nil {
		return local
	}
	var account, sliceName, targetRef string
	if !key.isZero() {
		nkey := normalizeLandQueueKey(key)
		account = nkey.Account
		sliceName = nkey.Slice
		targetRef = nkey.TargetRef
	}
	limit := 0
	if includeTerminal {
		limit = q.cfg.MaxRetainedTerminal
	}
	stored, err := q.cfg.Store.ListLandQueueEntries(ctx, account, sliceName, targetRef, includeTerminal, limit)
	if err != nil {
		slog.Warn("land queue store list failed; using in-memory snapshot", "lane", key.String(), "error", err)
		return local
	}
	merged := make(map[string]LandEntry, len(stored)+len(local))
	for _, se := range stored {
		le := fromStorageLandQueueEntry(se)
		merged[le.ID] = le
	}
	for _, le := range local {
		if existing, ok := merged[le.ID]; ok {
			merged[le.ID] = pickFresherLandEntry(le, existing)
		} else {
			merged[le.ID] = le
		}
	}
	var active, queued, terminal []LandEntry
	for _, e := range merged {
		if e.State.IsTerminal() {
			if includeTerminal {
				terminal = append(terminal, e)
			}
			continue
		}
		if e.State == LandStateQueued {
			queued = append(queued, e)
		} else {
			active = append(active, e)
		}
	}
	sortEntries := func(list []LandEntry) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].Key.String() != list[j].Key.String() {
				return list[i].Key.String() < list[j].Key.String()
			}
			if !list[i].EnqueuedAt.Equal(list[j].EnqueuedAt) {
				return list[i].EnqueuedAt.Before(list[j].EnqueuedAt)
			}
			return list[i].ID < list[j].ID
		})
	}
	sortEntries(active)
	sortEntries(queued)
	sort.Slice(terminal, func(i, j int) bool {
		if !terminal[i].EnqueuedAt.Equal(terminal[j].EnqueuedAt) {
			return terminal[i].EnqueuedAt.Before(terminal[j].EnqueuedAt)
		}
		return terminal[i].ID < terminal[j].ID
	})
	lanePos := make(map[LandQueueKey]int)
	for i := range queued {
		lanePos[queued[i].Key]++
		if queued[i].Position == 0 {
			queued[i].Position = lanePos[queued[i].Key]
		}
	}
	out := make([]LandEntry, 0, len(active)+len(queued)+len(terminal))
	out = append(out, active...)
	out = append(out, queued...)
	out = append(out, terminal...)
	return out
}

// Wait blocks until changesetID reaches a terminal state or ctx is canceled.
func (q *LandQueue) Wait(ctx context.Context, changesetID string) (LandEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	csID := strings.TrimSpace(changesetID)
	q.mu.Lock()
	rec, ok := q.byChangeset[csID]
	if ok {
		if rec.entry.State.IsTerminal() {
			snap := q.snapshotLocked(rec)
			q.mu.Unlock()
			return snap, nil
		}
		done := rec.done
		q.mu.Unlock()
		if q.cfg.Store == nil {
			select {
			case <-done:
				q.mu.Lock()
				defer q.mu.Unlock()
				return q.snapshotLocked(rec), nil
			case <-ctx.Done():
				return LandEntry{}, ctx.Err()
			}
		}
		ticker := time.NewTicker(defaultLandWaitPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				q.mu.Lock()
				snap := q.snapshotLocked(rec)
				q.mu.Unlock()
				return snap, nil
			case <-ctx.Done():
				return LandEntry{}, ctx.Err()
			case <-ticker.C:
				if st, err := q.StatusContext(ctx, csID); err == nil && st.State.IsTerminal() {
					return st, nil
				}
			}
		}
	}
	q.mu.Unlock()

	if q.cfg.Store == nil {
		return LandEntry{}, storage.ErrNotFound
	}
	st, err := q.StatusContext(ctx, csID)
	if err != nil {
		return LandEntry{}, err
	}
	if st.State.IsTerminal() {
		return st, nil
	}
	ticker := time.NewTicker(defaultLandWaitPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return LandEntry{}, ctx.Err()
		case <-ticker.C:
			st, err := q.StatusContext(ctx, csID)
			if err != nil {
				return LandEntry{}, err
			}
			if st.State.IsTerminal() {
				return st, nil
			}
		}
	}
}

// Recover loads all non-terminal entries from Store, resets any orphaned
// validating/bisecting/landing entries back to queued (respecting active lane
// leases held by other replicas), enqueues them into their lanes, and wakes
// workers. Returns the number of entries recovered into local lanes.
func (q *LandQueue) Recover(ctx context.Context) (int, error) {
	if q == nil || q.cfg.Store == nil {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if q.isClosed() {
		return 0, ErrLandQueueClosed
	}
	entries, err := q.cfg.Store.ListActiveLandQueueEntries(ctx)
	if err != nil {
		return 0, err
	}
	if len(entries) == 0 {
		return 0, nil
	}

	// Track per-lane probe leases acquired while resetting orphaned in-flight
	// entries so we never clobber a lane actively held by another replica.
	probeHeld := make(map[LandQueueKey]string)
	probeSkipped := make(map[LandQueueKey]bool)
	releaseProbes := func() {
		if q.cfg.Coordinator == nil {
			return
		}
		for key, leaseName := range probeHeld {
			relCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if relErr := q.cfg.Coordinator.ReleaseLease(relCtx, leaseName, q.leaseOwner); relErr != nil {
				slog.Warn("land queue recovery probe lease release failed", "lane", key.String(), "error", relErr)
			}
			cancel()
			delete(probeHeld, key)
		}
	}
	defer releaseProbes()

	var (
		recovered int
		wakeLanes = make(map[LandQueueKey]*landLane)
	)
	for _, se := range entries {
		if ctx.Err() != nil {
			return recovered, ctx.Err()
		}
		le := fromStorageLandQueueEntry(se)
		if le.ID == "" || le.ChangesetID == "" || le.Key.Account == "" || le.Key.Slice == "" || le.State.IsTerminal() {
			continue
		}
		if probeSkipped[le.Key] {
			continue
		}

		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return recovered, ErrLandQueueClosed
		}
		if existing, ok := q.byChangeset[le.ChangesetID]; ok && !existing.entry.State.IsTerminal() {
			q.mu.Unlock()
			continue
		}
		q.mu.Unlock()

		if le.State != LandStateQueued {
			if q.cfg.Coordinator != nil {
				if _, alreadyHeld := probeHeld[le.Key]; !alreadyHeld {
					leaseName := storage.LandQueueLeaseName(le.Key.String())
					acquired, acqErr := q.cfg.Coordinator.TryAcquireLease(ctx, leaseName, q.leaseOwner, q.cfg.LeaseTTL)
					if acqErr != nil {
						return recovered, acqErr
					}
					if !acquired {
						// Another replica currently holds this lane's lease and is actively
						// processing it; leave its SQL state intact.
						probeSkipped[le.Key] = true
						continue
					}
					probeHeld[le.Key] = leaseName
				}
			}
			le.State = LandStateQueued
			le.BatchID = ""
			le.UpdatedAt = time.Now().UTC()
			if err := q.cfg.Store.UpsertLandQueueEntry(ctx, toStorageLandQueueEntry(le)); err != nil {
				return recovered, err
			}
		}

		valuesCtx := context.Background()
		if le.SubmittedBy != "" {
			valuesCtx = authctx.WithSubjectID(valuesCtx, le.SubmittedBy)
		}
		rec := &landRecord{
			entry:  le,
			done:   make(chan struct{}),
			values: valuesCtx,
		}

		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return recovered, ErrLandQueueClosed
		}
		if existing, ok := q.byChangeset[le.ChangesetID]; ok && !existing.entry.State.IsTerminal() {
			q.mu.Unlock()
			continue
		}
		lane, ok := q.lanes[le.Key]
		if !ok {
			lane = &landLane{key: le.Key, wake: make(chan struct{}, 1)}
			q.lanes[le.Key] = lane
		}
		lane.queued = append(lane.queued, rec)
		q.byChangeset[le.ChangesetID] = rec
		recomputeLandPositions(lane)
		wakeLanes[le.Key] = lane
		recovered++
		q.mu.Unlock()
	}

	// Release probe leases before launching/waking lane workers so workers can
	// immediately acquire the per-lane lease without waiting for retry backoff.
	releaseProbes()

	q.mu.Lock()
	if !q.closed {
		for key, lane := range wakeLanes {
			if q.lanes[key] != lane {
				continue
			}
			if !lane.started {
				lane.started = true
				q.wg.Add(1)
				go q.runLane(lane)
			}
			wakeLane(lane)
		}
	}
	q.mu.Unlock()
	return recovered, nil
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
		delay, wakeable := q.runLaneBatchWithLease(lane)
		if q.isClosed() {
			return // cancelRemainingOnShutdown cleans up in-memory state
		}
		if delay > 0 {
			if wakeable {
				if !q.sleepOrWake(lane, delay) {
					return
				}
			} else if !q.sleep(delay) {
				return
			}
		}
	}
}

func (q *LandQueue) runLaneBatchWithLease(lane *landLane) (time.Duration, bool) {
	if q.cfg.Coordinator != nil {
		leaseName := storage.LandQueueLeaseName(lane.key.String())
		acquired, err := q.cfg.Coordinator.TryAcquireLease(q.rootCtx, leaseName, q.leaseOwner, q.cfg.LeaseTTL)
		if err != nil {
			if !q.isClosed() {
				slog.Warn("land queue lane lease acquire failed", "lane", lane.key.String(), "owner", q.leaseOwner, "error", err)
			}
			return q.cfg.LeaseRetryBackoff, false
		}
		if !acquired {
			return q.cfg.LeaseRetryBackoff, false
		}
		stopRenew := storage.KeepLeaseAlive(q.rootCtx, q.cfg.Coordinator, leaseName, q.leaseOwner, q.cfg.LeaseTTL)
		defer func() {
			stopRenew()
			relCtx, relCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer relCancel()
			if relErr := q.cfg.Coordinator.ReleaseLease(relCtx, leaseName, q.leaseOwner); relErr != nil {
				slog.Warn("land queue lane lease release failed", "lane", lane.key.String(), "owner", q.leaseOwner, "error", relErr)
			}
		}()
	}

	if q.cfg.Store != nil {
		q.reconcileLaneFromStore(lane)
	}

	batch := q.nextCompatibleBatch(lane)
	if len(batch) == 0 {
		return 0, false
	}
	err := q.processBatch(lane, batch, false)
	if q.isClosed() {
		return 0, false
	}
	var waitErr *landWaitError
	if errors.As(err, &waitErr) {
		return q.requeueActiveAfterWait(lane, waitErr.reason), true
	}
	var infra *landInfraError
	if errors.As(err, &infra) {
		return q.requeueActiveAfterInfraError(lane, infra.err), false
	}
	q.clearActive(lane)
	return 0, false
}

type landWaitError struct {
	reason string
}

func (e *landWaitError) Error() string { return e.reason }

func (q *LandQueue) requeueWaitingRecord(lane *landLane, rec *landRecord, reason string) {
	q.mu.Lock()
	if rec == nil || rec.entry.State.IsTerminal() {
		q.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	rec.entry.State = LandStateQueued
	rec.entry.BatchID = ""
	rec.entry.FailureReason = strings.TrimSpace(reason)
	rec.entry.UpdatedAt = now
	lane.active = removeLandRecord(lane.active, rec)
	lane.queued = append(lane.queued, rec)
	recomputeLandPositions(lane)
	snap := q.snapshotLocked(rec)
	q.mu.Unlock()
	q.persistEntry(snap)
}

func (q *LandQueue) requeueActiveAfterWait(lane *landLane, reason string) time.Duration {
	q.mu.Lock()
	now := time.Now().UTC()
	trimmedReason := strings.TrimSpace(reason)
	var (
		requeue []*landRecord
		toSave  []LandEntry
	)
	snapshot := append([]*landRecord(nil), lane.active...)
	for _, r := range snapshot {
		if r.entry.State.IsTerminal() {
			continue
		}
		r.entry.State = LandStateQueued
		r.entry.BatchID = ""
		r.entry.FailureReason = trimmedReason
		r.entry.UpdatedAt = now
		requeue = append(requeue, r)
		toSave = append(toSave, q.snapshotLocked(r))
	}
	lane.active = nil
	lane.validating = nil
	lane.queued = append(requeue, lane.queued...)
	recomputeLandPositions(lane)
	q.mu.Unlock()

	q.persistEntries(toSave)
	if len(requeue) == 0 {
		return 0
	}
	delay := q.cfg.PendingChecksBackoff
	if delay <= 0 {
		delay = defaultLandPendingChecksBackoff
	}
	return delay
}

// reconcileLaneFromStore checks whether any locally queued entries have already
// reached a terminal state in Store (for example, landed by another replica or
// canceled via another replica) and updates local state without re-persisting.
func (q *LandQueue) reconcileLaneFromStore(lane *landLane) {
	if q.cfg.Store == nil {
		return
	}
	q.mu.Lock()
	queued := append([]*landRecord(nil), lane.queued...)
	q.mu.Unlock()
	if len(queued) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(q.rootCtx, defaultLandStoreTimeout)
	defer cancel()
	for _, rec := range queued {
		if ctx.Err() != nil {
			return
		}
		stored, err := q.cfg.Store.GetLandQueueEntry(ctx, rec.entry.ID)
		if err != nil {
			continue
		}
		remote := fromStorageLandQueueEntry(stored)
		if !remote.State.IsTerminal() {
			continue
		}
		q.mu.Lock()
		if !rec.entry.State.IsTerminal() {
			rec.entry.CommitID = remote.CommitID
			rec.entry.FailureReason = remote.FailureReason
			rec.entry.LastError = remote.LastError
			rec.entry.ValidationAttempts = remote.ValidationAttempts
			rec.entry.InfraAttempts = remote.InfraAttempts
			q.finishRecordLocked(lane, rec, remote.State, remote.CommitID, remote.FailureReason)
			if remote.CompletedAt != nil {
				t := *remote.CompletedAt
				rec.entry.CompletedAt = &t
			}
			if !remote.UpdatedAt.IsZero() {
				rec.entry.UpdatedAt = remote.UpdatedAt
			}
		}
		q.mu.Unlock()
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

// sleepOrWake waits d, until the lane is woken by new work, or until the queue
// closes; it reports false on close.
func (q *LandQueue) sleepOrWake(lane *landLane, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-q.closingCh:
		return false
	case <-q.rootCtx.Done():
		return false
	case <-lane.wake:
		return true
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
	// Intentionally do NOT persist LandStateCanceled to Store on shutdown:
	// unlanded entries stay active in SQL so a surviving replica or restarted
	// server recovers and lands them cleanly across deploys/restarts.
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
	now := time.Now().UTC()
	var (
		leftover []*landRecord
		toSave   []LandEntry
	)
	for _, r := range lane.active {
		if !r.entry.State.IsTerminal() {
			r.entry.State = LandStateQueued
			r.entry.BatchID = ""
			r.entry.UpdatedAt = now
			leftover = append(leftover, r)
			toSave = append(toSave, q.snapshotLocked(r))
		}
	}
	lane.active = nil
	lane.validating = nil
	if len(leftover) > 0 {
		lane.queued = append(leftover, lane.queued...)
		recomputeLandPositions(lane)
	}
	q.mu.Unlock()
	q.persistEntries(toSave)
}

// requeueActiveAfterInfraError puts every non-terminal active entry back at
// the head of the queue in order (never blaming them), ends entries that ran
// out of infrastructure retries as LandStateErrored, and returns the backoff.
func (q *LandQueue) requeueActiveAfterInfraError(lane *landLane, cause error) time.Duration {
	q.mu.Lock()
	msg := "infrastructure error"
	if cause != nil {
		msg = cause.Error()
	}
	now := time.Now().UTC()
	maxAttempts := 0
	var (
		requeue []*landRecord
		toSave  []LandEntry
	)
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
			toSave = append(toSave, q.snapshotLocked(r))
			continue
		}
		r.entry.State = LandStateQueued
		r.entry.BatchID = ""
		r.entry.UpdatedAt = now
		if r.entry.InfraAttempts > maxAttempts {
			maxAttempts = r.entry.InfraAttempts
		}
		requeue = append(requeue, r)
		toSave = append(toSave, q.snapshotLocked(r))
	}
	lane.active = nil
	lane.validating = nil
	lane.queued = append(requeue, lane.queued...)
	recomputeLandPositions(lane)
	q.mu.Unlock()

	q.persistEntries(toSave)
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
	// Drain any stale wakeup signal under q.mu so sleepOrWake only returns early
	// for work enqueued after this batch is selected.
	select {
	case <-lane.wake:
	default:
	}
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
