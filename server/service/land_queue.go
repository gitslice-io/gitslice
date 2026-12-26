package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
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
	// OnEntryChanged is invoked best-effort after a land queue entry is
	// durably persisted or transitions state.
	OnEntryChanged func(ctx context.Context, entry LandEntry)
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

type landWaitError struct {
	reason string
}

func (e *landWaitError) Error() string { return e.reason }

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
