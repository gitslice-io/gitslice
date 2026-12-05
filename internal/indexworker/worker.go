package indexworker

import (
	"context"
	"log/slog"
	"sync"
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

	derivedMu    sync.RWMutex
	derivedMgr   *derived.Manager
	derivedNames []string
	searchIdx    SearchIndexer
	derivedCh    chan string
}

func New(store storage.DerivedIndexStore, batchSize int, interval, maxInterval time.Duration) *Worker {
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}
	w := &Worker{
		store:     store,
		batchSize: batchSize,
		derivedCh: make(chan string, derivedQueueCap),
	}
	w.loop = bgloop.New(bgloop.Config{
		Name:                "indexworker",
		BaseInterval:        interval,
		MaxInterval:         maxInterval,
		ErrorRetryInterval:  errorRetryInterval,
		DepthSampleInterval: depthSampleInterval,
		SampleDepth:         w.sampleDepth,
		Step:                w.step,
	})
	return w
}

// SetGate injects the activity gate used to pause background polling when the
// server is idle. Passing nil reverts to activity.Default.
func (w *Worker) SetGate(gate *activity.Gate) {
	w.loop.SetGate(gate)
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
// searchshard indexing without blocking. When neither derived.Manager nor
// SearchIndexer is configured or the bounded queue is full, hints are dropped
// safely (derivation still runs lazily on demand and search uses commit-exact
// delta overlays).
func (w *Worker) EnqueueDerivedCommits(commitIDs ...string) {
	if len(commitIDs) == 0 {
		return
	}
	w.derivedMu.RLock()
	hasWork := w.derivedMgr != nil || w.searchIdx != nil
	w.derivedMu.RUnlock()
	if !hasWork {
		return
	}
	for _, commitID := range commitIDs {
		if commitID == "" {
			continue
		}
		select {
		case w.derivedCh <- commitID:
		default:
			slog.Warn("derived data async queue full, dropping warm-up hint", "commit_id", commitID)
		}
	}
}

func (w *Worker) Nudge() {
	w.loop.Nudge()
}

func (w *Worker) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		w.runDerivedLoop(ctx)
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

func (w *Worker) deriveBatch(ctx context.Context, commitIDs []string) {
	w.derivedMu.RLock()
	mgr := w.derivedMgr
	names := append([]string(nil), w.derivedNames...)
	searchIdx := w.searchIdx
	w.derivedMu.RUnlock()
	if len(commitIDs) == 0 {
		return
	}
	if mgr != nil {
		if err := mgr.Backfill(ctx, commitIDs, names); err != nil && ctx.Err() == nil {
			slog.Warn("async derived data backfill failed", "commits", len(commitIDs), "error", err)
		}
	}
	if searchIdx != nil {
		// Compact the latest commit in the coalesced batch; intermediate
		// commits remain 100% searchable via treestore delta overlays.
		latest := commitIDs[len(commitIDs)-1]
		if err := searchIdx.IndexCommit(ctx, latest); err != nil && ctx.Err() == nil {
			slog.Warn("async searchshard indexing failed", "commit_id", latest, "error", err)
		}
	}
}

func (w *Worker) sampleDepth(ctx context.Context) {
	depth, depthErr := w.store.OutboxDepth(ctx)
	if depthErr == nil {
		storage.SetOutboxQueueDepth(depth)
	} else if ctx.Err() == nil {
		slog.Warn("outbox queue depth sample failed", "error", depthErr)
	}
}

func (w *Worker) step(ctx context.Context) (int, error) {
	result, err := w.store.ProcessOutbox(ctx, w.batchSize)
	if err != nil && ctx.Err() == nil {
		slog.Warn("outbox batch failed", "error", err)
	}
	if err == nil {
		storage.RecordOutboxProcessResult(result)
		if len(result.CommitIDs) > 0 {
			w.EnqueueDerivedCommits(result.CommitIDs...)
		}
	}
	return result.Processed, err
}
