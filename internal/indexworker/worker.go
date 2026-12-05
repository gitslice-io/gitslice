package indexworker

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/internal/activity"
	"gitslice.io/gitslice/internal/bgloop"
	"gitslice.io/gitslice/internal/derived"
	"gitslice.io/gitslice/internal/storage"
)

const (
	defaultBatchSize    = 128
	defaultInterval     = bgloop.DefaultBaseInterval
	defaultMaxInterval  = bgloop.DefaultMaxInterval
	errorRetryInterval  = bgloop.DefaultErrorRetryInterval
	depthSampleInterval = bgloop.DefaultDepthSampleInterval
	defaultOutboxTTL    = 15 * time.Second
	derivedQueueCap     = 1024
)

// SearchIndexer builds or incrementally compacts stateless search shards for
// newly published commits without blocking submit or outbox draining.
type SearchIndexer interface {
	IndexCommit(ctx context.Context, commitID string) error
}

type Worker struct {
	store     storage.DerivedIndexStore
	batchSize int
	loop      *bgloop.Runner
	gatePtr   atomic.Pointer[activity.Gate]
	drain     *storage.DrainLease
	wantDepth atomic.Bool

	derivedMu    sync.RWMutex
	derivedMgr   *derived.Manager
	derivedNames []string
	searchIdx    SearchIndexer
	derivedCh    chan string

	searchMu     sync.Mutex
	searchLatest string
	searchNotify chan struct{}
}

func New(store storage.DerivedIndexStore, batchSize int, interval, maxInterval time.Duration) *Worker {
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}
	w := &Worker{
		store:        store,
		batchSize:    batchSize,
		drain:        &storage.DrainLease{},
		derivedCh:    make(chan string, derivedQueueCap),
		searchNotify: make(chan struct{}, 1),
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

// SetLeaseCoordinator configures leader leasing ("outbox:global") so standby
// replicas skip outbox draining cleanly instead of contending on
// __tx_lock:outbox_processor.
func (w *Worker) SetLeaseCoordinator(coord storage.LeaseCoordinator, owner string) {
	w.SetLeaseCoordinatorForRef(coord, owner, "")
}

// SetLeaseCoordinatorForRef configures per-ref leader leasing ("outbox:<ref>",
// or "outbox:global" when targetRef is empty).
func (w *Worker) SetLeaseCoordinatorForRef(coord storage.LeaseCoordinator, owner, targetRef string) {
	w.drain.Configure(coord, storage.OutboxLeaseName(targetRef), owner, defaultOutboxTTL, w.gateAwake)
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
		w.searchLatest = latestSearch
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
			commitID := w.searchLatest
			w.searchLatest = ""
			w.searchMu.Unlock()
			if commitID == "" {
				continue
			}
			w.derivedMu.RLock()
			searchIdx := w.searchIdx
			w.derivedMu.RUnlock()
			if searchIdx == nil {
				continue
			}
			if err := searchIdx.IndexCommit(ctx, commitID); err != nil && ctx.Err() == nil {
				slog.Warn("async searchshard indexing failed", "commit_id", commitID, "error", err)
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
	if w.drain.Enabled() {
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
