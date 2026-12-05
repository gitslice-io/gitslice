package server

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/internal/activity"
	"gitslice.io/gitslice/internal/bgloop"
	"gitslice.io/gitslice/internal/storage"
)

const (
	defaultPublishInterval          = bgloop.DefaultBaseInterval
	defaultPublishMaxInterval       = bgloop.DefaultMaxInterval
	defaultPublisherLeaseTTL        = 15 * time.Second
	defaultMaxConcurrentPublishRefs = 16
)

func newPublisherRunner(
	changesets storage.ChangesetStore,
	batchSize int,
	interval, maxInterval time.Duration,
	onPublished func(),
	gate *activity.Gate,
) *bgloop.Runner {
	return newLeasedPublisherRunner(
		changesets,
		batchSize,
		interval,
		maxInterval,
		onPublished,
		gate,
		nil,
		"",
		storage.DefaultTargetRef,
	)
}

func newLeasedPublisherRunner(
	changesets storage.ChangesetStore,
	batchSize int,
	interval, maxInterval time.Duration,
	onPublished func(),
	gate *activity.Gate,
	leases storage.LeaseCoordinator,
	ownerID string,
	targetRef string,
) *bgloop.Runner {
	var shouldHold func() bool
	if gate != nil {
		shouldHold = gate.Awake
	}
	pinnedRef := strings.TrimSpace(targetRef)

	var wantDepth atomic.Bool
	sampleDepth := func(ctx context.Context) {
		depth, depthErr := changesets.PendingPublishDepth(ctx)
		if depthErr == nil {
			storage.SetPendingPublishQueueDepth(depth)
		} else if ctx.Err() == nil {
			slog.Warn("pending publish queue depth sample failed", "error", depthErr)
		}
	}

	if pinnedRef != "" {
		drain := storage.NewDrainLease(
			leases,
			storage.PublisherLeaseName(pinnedRef),
			ownerID,
			defaultPublisherLeaseTTL,
			shouldHold,
		)
		return bgloop.New(bgloop.Config{
			Name:         "publisher",
			BaseInterval: interval,
			MaxInterval:  maxInterval,
			Gate:         gate,
			Step: func(ctx context.Context) (int, error) {
				return drain.RunStep(ctx, func(stepCtx context.Context) {
					if wantDepth.Swap(false) {
						sampleDepth(stepCtx)
					}
				}, func(stepCtx context.Context) (int, error) {
					published, err := changesets.PublishPendingForRef(stepCtx, pinnedRef, batchSize)
					if err != nil && stepCtx.Err() == nil {
						slog.Warn("pending publish batch failed", "target_ref", pinnedRef, "error", err)
					}
					return published, err
				})
			},
			SampleDepth: func(ctx context.Context) {
				if drain.Enabled() {
					wantDepth.Store(true)
					return
				}
				sampleDepth(ctx)
			},
			OnProcessed: onPublished,
			OnStop: func() {
				drain.Release(context.Background())
			},
		})
	}

	var refLeasesMu sync.Mutex
	refLeases := map[string]*storage.DrainLease{}

	getOrCreateRefLease := func(ref string) *storage.DrainLease {
		refLeasesMu.Lock()
		defer refLeasesMu.Unlock()
		if d, ok := refLeases[ref]; ok {
			return d
		}
		d := storage.NewDrainLease(
			leases,
			storage.PublisherLeaseName(ref),
			ownerID,
			defaultPublisherLeaseTTL,
			shouldHold,
		)
		refLeases[ref] = d
		return d
	}

	releaseInactiveLeases := func(ctx context.Context, active map[string]struct{}) {
		refLeasesMu.Lock()
		var toRelease []*storage.DrainLease
		for ref, d := range refLeases {
			if _, ok := active[ref]; !ok {
				toRelease = append(toRelease, d)
				delete(refLeases, ref)
			}
		}
		refLeasesMu.Unlock()
		for _, d := range toRelease {
			d.Release(ctx)
		}
	}

	releaseAllLeases := func(ctx context.Context) {
		releaseInactiveLeases(ctx, nil)
	}

	return bgloop.New(bgloop.Config{
		Name:         "publisher",
		BaseInterval: interval,
		MaxInterval:  maxInterval,
		Gate:         gate,
		Step: func(ctx context.Context) (int, error) {
			refs, err := changesets.ListPendingPublishRefs(ctx, defaultMaxConcurrentPublishRefs)
			if err != nil {
				if ctx.Err() == nil {
					slog.Warn("list pending publish refs failed", "error", err)
				}
				return 0, err
			}
			if len(refs) == 0 {
				releaseAllLeases(ctx)
				if wantDepth.Swap(false) && leases == nil {
					sampleDepth(ctx)
				}
				return 0, nil
			}
			active := make(map[string]struct{}, len(refs))
			for _, ref := range refs {
				active[ref] = struct{}{}
			}
			releaseInactiveLeases(ctx, active)

			var (
				totalPublished atomic.Int64
				firstErrMu     sync.Mutex
				firstErr       error
				wg             sync.WaitGroup
			)
			sem := make(chan struct{}, defaultMaxConcurrentPublishRefs)
			for _, ref := range refs {
				ref := ref
				drain := getOrCreateRefLease(ref)
				wg.Add(1)
				sem <- struct{}{}
				go func() {
					defer wg.Done()
					defer func() { <-sem }()
					published, stepErr := drain.RunStep(ctx, func(stepCtx context.Context) {
						if wantDepth.Swap(false) {
							sampleDepth(stepCtx)
						}
					}, func(stepCtx context.Context) (int, error) {
						n, err := changesets.PublishPendingForRef(stepCtx, ref, batchSize)
						if err != nil && stepCtx.Err() == nil {
							slog.Warn("pending publish batch failed", "target_ref", ref, "error", err)
						}
						return n, err
					})
					if published > 0 {
						totalPublished.Add(int64(published))
					} else {
						refLeasesMu.Lock()
						if refLeases[ref] == drain {
							delete(refLeases, ref)
						}
						refLeasesMu.Unlock()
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
			return int(totalPublished.Load()), firstErr
		},
		SampleDepth: func(ctx context.Context) {
			if leases != nil {
				wantDepth.Store(true)
				return
			}
			sampleDepth(ctx)
		},
		OnProcessed: onPublished,
		OnStop: func() {
			releaseAllLeases(context.Background())
		},
	})
}
