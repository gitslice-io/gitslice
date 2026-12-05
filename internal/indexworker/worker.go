package indexworker

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/internal/activity"
	"gitslice.io/gitslice/internal/bgloop"
	"gitslice.io/gitslice/internal/derived"
	"gitslice.io/gitslice/internal/storage"
)

const (
	defaultBatchSize               = 128
	defaultInterval                = bgloop.DefaultBaseInterval
	defaultMaxInterval             = bgloop.DefaultMaxInterval
	errorRetryInterval             = bgloop.DefaultErrorRetryInterval
	depthSampleInterval            = bgloop.DefaultDepthSampleInterval
	defaultOutboxTTL               = 15 * time.Second
	derivedQueueCap                = 1024
	defaultMaxConcurrentOutboxRefs = 16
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

type Worker struct {
	store     storage.DerivedIndexStore
	batchSize int
	loop      *bgloop.Runner
	gatePtr   atomic.Pointer[activity.Gate]
	drain     *storage.DrainLease
	wantDepth atomic.Bool

	leaseMu    sync.Mutex
	leaseCoord storage.LeaseCoordinator
	leaseOwner string
	pinnedRef  string
	refLeases  map[string]*storage.DrainLease

	derivedMu    sync.RWMutex
	derivedMgr   *derived.Manager
	derivedNames []string
	searchIdx    SearchIndexer
	derivedCh    chan string

	searchMu          sync.Mutex
	searchLatestByRef map[string]string
	searchNotify      chan struct{}
}

func New(store storage.DerivedIndexStore, batchSize int, interval, maxInterval time.Duration) *Worker {
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}
	w := &Worker{
		store:             store,
		batchSize:         batchSize,
		drain:             &storage.DrainLease{},
		refLeases:         map[string]*storage.DrainLease{},
		derivedCh:         make(chan string, derivedQueueCap),
		searchLatestByRef: map[string]string{},
		searchNotify:      make(chan struct{}, 1),
	}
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
			w.releaseAllRefLeases(context.Background())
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
}

func (w *Worker) leaseSettings() (storage.LeaseCoordinator, string, string) {
	w.leaseMu.Lock()
	defer w.leaseMu.Unlock()
	return w.leaseCoord, w.leaseOwner, w.pinnedRef
}

func (w *Worker) getOrCreateRefLease(coord storage.LeaseCoordinator, owner, ref string) *storage.DrainLease {
	w.leaseMu.Lock()
	defer w.leaseMu.Unlock()
	if d, ok := w.refLeases[ref]; ok {
		return d
	}
	d := storage.NewDrainLease(coord, storage.OutboxLeaseName(ref), owner, defaultOutboxTTL, w.gateAwake)
	w.refLeases[ref] = d
	return d
}

func (w *Worker) releaseInactiveRefLeases(ctx context.Context, active map[string]struct{}) {
	w.leaseMu.Lock()
	var toRelease []*storage.DrainLease
	for ref, d := range w.refLeases {
		if _, ok := active[ref]; !ok {
			toRelease = append(toRelease, d)
			delete(w.refLeases, ref)
		}
	}
	w.leaseMu.Unlock()
	for _, d := range toRelease {
		d.Release(ctx)
	}
}

func (w *Worker) releaseAllRefLeases(ctx context.Context) {
	w.releaseInactiveRefLeases(ctx, nil)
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

// EnqueueDerivedCommits schedules commitIDs for asynchronous derived-data and
// searchshard indexing without blocking. Derived backfill and searchshard
// compaction run on independent goroutines so neither blocks the other.
func (w *Worker) EnqueueDerivedCommits(commitIDs ...string) {
	w.EnqueueDerivedCommitsForRef("", commitIDs...)
}

// EnqueueDerivedCommitsForRef schedules commitIDs from targetRef for
// asynchronous derived-data and ref-aware searchshard indexing.
func (w *Worker) EnqueueDerivedCommitsForRef(targetRef string, commitIDs ...string) {
	if len(commitIDs) == 0 {
		return
	}
	w.derivedMu.RLock()
	hasDerived := w.derivedMgr != nil
	hasSearch := w.searchIdx != nil
	w.derivedMu.RUnlock()
	if !hasDerived && !hasSearch {
		return
	}
	var latestSearch string
	for _, commitID := range commitIDs {
		if commitID == "" {
			continue
		}
		latestSearch = commitID
		if hasDerived {
			select {
			case w.derivedCh <- commitID:
			default:
				slog.Warn("derived data async queue full, dropping warm-up hint", "commit_id", commitID)
			}
		}
	}
	if hasSearch && latestSearch != "" {
		w.searchMu.Lock()
		w.searchLatestByRef[strings.TrimSpace(targetRef)] = latestSearch
		w.searchMu.Unlock()
		select {
		case w.searchNotify <- struct{}{}:
		default:
		}
	}
}

func (w *Worker) Nudge() {
	w.loop.Nudge()
}

func (w *Worker) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		w.runDerivedLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		w.runSearchLoop(ctx)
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

func (w *Worker) stepPerRef(ctx context.Context, perRef storage.PerRefOutboxStore, coord storage.LeaseCoordinator, owner string) (int, error) {
	refs, err := perRef.ListUnprocessedOutboxRefs(ctx, defaultMaxConcurrentOutboxRefs)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("list unprocessed outbox refs failed", "error", err)
		}
		return 0, err
	}
	if len(refs) == 0 {
		w.releaseAllRefLeases(ctx)
		if w.wantDepth.Swap(false) && coord == nil {
			w.sampleDepthNow(ctx)
		}
		return 0, nil
	}
	active := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		active[ref] = struct{}{}
	}
	w.releaseInactiveRefLeases(ctx, active)

	var (
		totalProcessed atomic.Int64
		firstErrMu     sync.Mutex
		firstErr       error
		wg             sync.WaitGroup
	)
	sem := make(chan struct{}, defaultMaxConcurrentOutboxRefs)
	for _, ref := range refs {
		ref := ref
		drain := w.getOrCreateRefLease(coord, owner, ref)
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
				w.leaseMu.Lock()
				if w.refLeases[ref] == drain {
					delete(w.refLeases, ref)
				}
				w.leaseMu.Unlock()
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
	return int(totalProcessed.Load()), firstErr
}
