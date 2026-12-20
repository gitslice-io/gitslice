package indexworker

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/bgloop"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/storage"
)

const (
	defaultBatchSize               = 128
	errorRetryInterval             = bgloop.DefaultErrorRetryInterval
	depthSampleInterval            = bgloop.DefaultDepthSampleInterval
	defaultOutboxTTL               = 15 * time.Second
	derivedQueueCap                = 1024
	defaultMaxConcurrentOutboxRefs = 16
	defaultMaxOutboxRefsPerStep    = 64
)

// SearchIndexer builds or incrementally compacts stateless search shards for
// newly published commits without blocking submit or outbox draining.
type SearchIndexer interface {
	IndexCommit(ctx context.Context, commitID string) error
}

// RefSearchIndexer is optionally implemented by SearchIndexer to route commits
// from per-account refs (refs/accounts/<account>/main) directly to their
// account scope without touching the unified global manifest.
type RefSearchIndexer interface {
	IndexRefCommit(ctx context.Context, targetRef, commitID string) error
}

// CodeIntelFastForwarder asynchronously fast-forwards or promotes CodeIntel v3
// manifests for newly published commits (e.g. non-code commits, delete-only
// commits, or pre-indexed draft overlays) without blocking submit or outbox
// draining.
type CodeIntelFastForwarder interface {
	FastForwardCommit(ctx context.Context, targetRef, commitID string) error
}

type Worker struct {
	store        storage.DerivedIndexStore
	batchSize    int
	loop         *bgloop.Runner
	gatePtr      atomic.Pointer[activity.Gate]
	drain        *storage.DrainLease
	refLeasePool *storage.RefLeasePool
	wantDepth    atomic.Bool

	leaseMu    sync.Mutex
	leaseCoord storage.LeaseCoordinator
	leaseOwner string
	pinnedRef  string

	derivedMu    sync.RWMutex
	derivedMgr   *derived.Manager
	derivedNames []string
	searchIdx    SearchIndexer
	codeIntelFF  CodeIntelFastForwarder
	derivedCh    chan string

	searchMu          sync.Mutex
	searchLatestByRef map[string]string
	searchNotify      chan struct{}

	codeIntelMu          sync.Mutex
	codeIntelLatestByRef map[string]string
	codeIntelNotify      chan struct{}
}

func New(store storage.DerivedIndexStore, batchSize int, interval, maxInterval time.Duration) *Worker {
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}
	w := &Worker{
		store:                store,
		batchSize:            batchSize,
		drain:                &storage.DrainLease{},
		derivedCh:            make(chan string, derivedQueueCap),
		searchLatestByRef:    map[string]string{},
		searchNotify:         make(chan struct{}, 1),
		codeIntelLatestByRef: map[string]string{},
		codeIntelNotify:      make(chan struct{}, 1),
	}
	w.refLeasePool = storage.NewRefLeasePool(
		nil,
		storage.OutboxLeaseName,
		"",
		defaultOutboxTTL,
		w.gateAwake,
		storage.DefaultRefLeasePoolMaxHeld,
		storage.DefaultRefLeasePoolIdleGrace,
	)
	w.loop = bgloop.New(bgloop.Config{
		Name:                "indexworker",
		BaseInterval:        interval,
		MaxInterval:         maxInterval,
		ErrorRetryInterval:  errorRetryInterval,
		DepthSampleInterval: depthSampleInterval,
		SampleDepth:         w.sampleDepth,
		Step:                w.step,
		OnStop: func() {
			w.drain.Release(context.Background())
			w.refLeasePool.ReleaseAll(context.Background())
		},
	})
	return w
}

// SetGate injects the activity gate used to pause background polling when the
// server is idle. Passing nil reverts to activity.Default.
func (w *Worker) SetGate(gate *activity.Gate) {
	w.gatePtr.Store(gate)
	w.loop.SetGate(gate)
}

func (w *Worker) gateAwake() bool {
	if g := w.gatePtr.Load(); g != nil {
		return g.Awake()
	}
	return activity.Default.Awake()
}

// SetLeaseCoordinator configures leader leasing ("outbox:<ref>" per active ref
// when the store implements PerRefOutboxStore, or "outbox:global" otherwise) so
// standby replicas skip outbox draining cleanly instead of contending on
// __tx_lock:outbox.
func (w *Worker) SetLeaseCoordinator(coord storage.LeaseCoordinator, owner string) {
	w.SetLeaseCoordinatorForRef(coord, owner, "")
}

// SetLeaseCoordinatorForRef configures per-ref leader leasing ("outbox:<ref>",
// or multi-ref / "outbox:global" when targetRef is empty).
func (w *Worker) SetLeaseCoordinatorForRef(coord storage.LeaseCoordinator, owner, targetRef string) {
	w.leaseMu.Lock()
	w.leaseCoord = coord
	w.leaseOwner = owner
	w.pinnedRef = strings.TrimSpace(targetRef)
	w.leaseMu.Unlock()
	w.drain.Configure(coord, storage.OutboxLeaseName(targetRef), owner, defaultOutboxTTL, w.gateAwake)
	w.refLeasePool.Configure(context.Background(), coord, storage.OutboxLeaseName, owner, defaultOutboxTTL, w.gateAwake)
}

func (w *Worker) leaseSettings() (storage.LeaseCoordinator, string, string) {
	w.leaseMu.Lock()
	defer w.leaseMu.Unlock()
	return w.leaseCoord, w.leaseOwner, w.pinnedRef
}

// SetDerivedManager optionally attaches a derived.Manager so newly published
// commits processed by the outbox trigger asynchronous derivation (defaulting
// to fsnodes + skeleton_manifests when names is empty). Derivation runs on a
// separate bounded background goroutine and never blocks commit submit or
// outbox draining.
func (w *Worker) SetDerivedManager(mgr *derived.Manager, names ...string) {
	w.derivedMu.Lock()
	defer w.derivedMu.Unlock()
	w.derivedMgr = mgr
	if mgr == nil {
		w.derivedNames = nil
		return
	}
	if len(names) == 0 {
		w.derivedNames = derived.DefaultDeriverNames()
	} else {
		w.derivedNames = append([]string(nil), names...)
	}
}

// SetSearchIndexer optionally attaches a stateless searchshard indexer so
// newly landed commits asynchronously update or incrementally compact the
// sharded code search manifest.
func (w *Worker) SetSearchIndexer(idx SearchIndexer) {
	w.derivedMu.Lock()
	defer w.derivedMu.Unlock()
	w.searchIdx = idx
}

// SetCodeIntelFastForwarder optionally attaches a CodeIntel v3 fast-forwarder
// so newly landed commits with no affected code files, delete-only edits, or
// pre-indexed draft overlays advance CodeIntel manifests in milliseconds.
func (w *Worker) SetCodeIntelFastForwarder(ff CodeIntelFastForwarder) {
	w.derivedMu.Lock()
	defer w.derivedMu.Unlock()
	w.codeIntelFF = ff
}

// EnqueueDerivedCommits schedules commitIDs for asynchronous derived-data and
// searchshard indexing without blocking. Derived backfill, searchshard
// compaction, and CodeIntel fast-forwarding run on independent goroutines so
// none blocks another.
func (w *Worker) EnqueueDerivedCommits(commitIDs ...string) {
	w.EnqueueDerivedCommitsForRef("", commitIDs...)
}

// EnqueueDerivedCommitsForRef schedules commitIDs from targetRef for
// asynchronous derived-data, ref-aware searchshard indexing, and CodeIntel
// fast-forwarding.
func (w *Worker) EnqueueDerivedCommitsForRef(targetRef string, commitIDs ...string) {
	if len(commitIDs) == 0 {
		return
	}
	w.derivedMu.RLock()
	hasDerived := w.derivedMgr != nil
	hasSearch := w.searchIdx != nil
	hasCodeIntel := w.codeIntelFF != nil
	w.derivedMu.RUnlock()
	if !hasDerived && !hasSearch && !hasCodeIntel {
		return
	}
	var latestCommit string
	for _, commitID := range commitIDs {
		if commitID == "" {
			continue
		}
		latestCommit = commitID
		if hasDerived {
			select {
			case w.derivedCh <- commitID:
			default:
				slog.Warn("derived data async queue full, dropping warm-up hint", "commit_id", commitID)
			}
		}
	}
	if hasSearch && latestCommit != "" {
		w.searchMu.Lock()
		w.searchLatestByRef[strings.TrimSpace(targetRef)] = latestCommit
		w.searchMu.Unlock()
		select {
		case w.searchNotify <- struct{}{}:
		default:
		}
	}
	if hasCodeIntel && latestCommit != "" {
		w.codeIntelMu.Lock()
		w.codeIntelLatestByRef[strings.TrimSpace(targetRef)] = latestCommit
		w.codeIntelMu.Unlock()
		select {
		case w.codeIntelNotify <- struct{}{}:
		default:
		}
	}
}

func (w *Worker) Nudge() {
	w.loop.Nudge()
}

func (w *Worker) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		w.runDerivedLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		w.runSearchLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		w.runCodeIntelLoop(ctx)
	}()
	w.loop.Run(ctx)
	wg.Wait()
}

func (w *Worker) runDerivedLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case firstID := <-w.derivedCh:
			batch := make([]string, 0, min(w.batchSize, 64))
			batch = append(batch, firstID)
		drain:
			for len(batch) < w.batchSize {
				select {
				case id := <-w.derivedCh:
					batch = append(batch, id)
				default:
					break drain
				}
			}
			w.deriveBatch(ctx, batch)
		}
	}
}

func (w *Worker) runSearchLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.searchNotify:
			w.searchMu.Lock()
			pending := w.searchLatestByRef
			w.searchLatestByRef = map[string]string{}
			w.searchMu.Unlock()
			if len(pending) == 0 {
				continue
			}
			w.derivedMu.RLock()
			searchIdx := w.searchIdx
			w.derivedMu.RUnlock()
			if searchIdx == nil {
				continue
			}
			refIdx, hasRefIdx := searchIdx.(RefSearchIndexer)
			for targetRef, commitID := range pending {
				if commitID == "" {
					continue
				}
				var err error
				if hasRefIdx {
					err = refIdx.IndexRefCommit(ctx, targetRef, commitID)
				} else {
					err = searchIdx.IndexCommit(ctx, commitID)
				}
				if err != nil && ctx.Err() == nil {
					slog.Warn("async searchshard indexing failed", "target_ref", targetRef, "commit_id", commitID, "error", err)
				}
			}
		}
	}
}

func (w *Worker) runCodeIntelLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.codeIntelNotify:
			w.codeIntelMu.Lock()
			pending := w.codeIntelLatestByRef
			w.codeIntelLatestByRef = map[string]string{}
			w.codeIntelMu.Unlock()
			if len(pending) == 0 {
				continue
			}
			w.derivedMu.RLock()
			ff := w.codeIntelFF
			w.derivedMu.RUnlock()
			if ff == nil {
				continue
			}
			for targetRef, commitID := range pending {
				if commitID == "" {
					continue
				}
				if err := ff.FastForwardCommit(ctx, targetRef, commitID); err != nil && ctx.Err() == nil {
					slog.Warn("async codeintel fast-forward failed", "target_ref", targetRef, "commit_id", commitID, "error", err)
				}
			}
		}
	}
}

func (w *Worker) deriveBatch(ctx context.Context, commitIDs []string) {
	w.derivedMu.RLock()
	mgr := w.derivedMgr
	names := append([]string(nil), w.derivedNames...)
	w.derivedMu.RUnlock()
	if len(commitIDs) == 0 || mgr == nil {
		return
	}
	if err := mgr.Backfill(ctx, commitIDs, names); err != nil && ctx.Err() == nil {
		slog.Warn("async derived data backfill failed", "commits", len(commitIDs), "error", err)
	}
}

func (w *Worker) sampleDepth(ctx context.Context) {
	coord, _, _ := w.leaseSettings()
	if w.drain.Enabled() || coord != nil {
		w.wantDepth.Store(true)
		return
	}
	w.sampleDepthNow(ctx)
}

func (w *Worker) sampleDepthNow(ctx context.Context) {
	depth, depthErr := w.store.OutboxDepth(ctx)
	if depthErr == nil {
		storage.SetOutboxQueueDepth(depth)
	} else if ctx.Err() == nil {
		slog.Warn("outbox queue depth sample failed", "error", depthErr)
	}
}

func (w *Worker) step(ctx context.Context) (int, error) {
	coord, owner, pinnedRef := w.leaseSettings()
	if perRef, ok := w.store.(storage.PerRefOutboxStore); ok {
		if pinnedRef != "" {
			return w.drain.RunStep(ctx, func(stepCtx context.Context) {
				if w.wantDepth.Swap(false) {
					w.sampleDepthNow(stepCtx)
				}
			}, func(stepCtx context.Context) (int, error) {
				result, err := perRef.ProcessOutboxForRef(stepCtx, pinnedRef, w.batchSize)
				if err != nil && stepCtx.Err() == nil {
					slog.Warn("outbox batch failed", "target_ref", pinnedRef, "error", err)
				}
				if err == nil {
					storage.RecordOutboxProcessResult(result)
					if len(result.CommitIDs) > 0 {
						w.EnqueueDerivedCommitsForRef(pinnedRef, result.CommitIDs...)
					}
				}
				return result.Processed, err
			})
		}
		return w.stepPerRef(ctx, perRef, coord, owner)
	}
	return w.drain.RunStep(ctx, func(stepCtx context.Context) {
		if w.wantDepth.Swap(false) {
			w.sampleDepthNow(stepCtx)
		}
	}, func(stepCtx context.Context) (int, error) {
		result, err := w.store.ProcessOutbox(stepCtx, w.batchSize)
		if err != nil && stepCtx.Err() == nil {
			slog.Warn("outbox batch failed", "error", err)
		}
		if err == nil {
			storage.RecordOutboxProcessResult(result)
			if len(result.CommitIDs) > 0 {
				w.EnqueueDerivedCommits(result.CommitIDs...)
			}
		}
		return result.Processed, err
	})
}

func (w *Worker) stepPerRef(ctx context.Context, perRef storage.PerRefOutboxStore, coord storage.LeaseCoordinator, _ string) (int, error) {
	refs, err := perRef.ListUnprocessedOutboxRefs(ctx, defaultMaxOutboxRefsPerStep)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("list unprocessed outbox refs failed", "error", err)
		}
		return 0, err
	}
	if len(refs) == 0 {
		w.refLeasePool.ReleaseAll(ctx)
		if w.wantDepth.Swap(false) && coord == nil {
			w.sampleDepthNow(ctx)
		}
		return 0, nil
	}
	w.refLeasePool.SyncActive(ctx, refs)

	var (
		totalProcessed atomic.Int64
		firstErrMu     sync.Mutex
		firstErr       error
		wg             sync.WaitGroup
	)
	sem := make(chan struct{}, defaultMaxConcurrentOutboxRefs)
	for _, ref := range refs {
		ref := ref
		drain := w.refLeasePool.Get(ref)
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			processed, stepErr := drain.RunStep(ctx, func(stepCtx context.Context) {
				if w.wantDepth.Swap(false) {
					w.sampleDepthNow(stepCtx)
				}
			}, func(stepCtx context.Context) (int, error) {
				result, err := perRef.ProcessOutboxForRef(stepCtx, ref, w.batchSize)
				if err != nil && stepCtx.Err() == nil {
					slog.Warn("outbox batch failed", "target_ref", ref, "error", err)
				}
				if err == nil {
					storage.RecordOutboxProcessResult(result)
					if len(result.CommitIDs) > 0 {
						w.EnqueueDerivedCommitsForRef(ref, result.CommitIDs...)
					}
				}
				return result.Processed, err
			})
			if processed > 0 {
				totalProcessed.Add(int64(processed))
			} else {
				w.refLeasePool.Drop(ctx, ref, drain)
			}
			if stepErr != nil {
				firstErrMu.Lock()
				if firstErr == nil {
					firstErr = stepErr
				}
				firstErrMu.Unlock()
			}
		}()
	}
	wg.Wait()
	processed := int(totalProcessed.Load())
	if processed == 0 {
		w.refLeasePool.ReleaseAll(ctx)
	} else {
		w.refLeasePool.ReleaseIfIdle(ctx)
	}
	return processed, firstErr
}
