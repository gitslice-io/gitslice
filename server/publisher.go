package server

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/bgloop"
	"gitslice.io/gitslice/server/storage"
)

const (
	defaultPublishInterval          = bgloop.DefaultBaseInterval
	defaultPublishMaxInterval       = bgloop.DefaultMaxInterval
	defaultPublisherLeaseTTL        = 15 * time.Second
	defaultMaxConcurrentPublishRefs = 16
	defaultMaxPublishRefsPerStep    = 64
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
	var onRef func(string)
	if onPublished != nil {
		onRef = func(string) { onPublished() }
	}
	return newLeasedPublisherRunnerWithRef(changesets, batchSize, interval, maxInterval, onRef, gate, leases, ownerID, targetRef)
}

func newLeasedPublisherRunnerWithRef(
	changesets storage.ChangesetStore,
	batchSize int,
	interval, maxInterval time.Duration,
	onPublished func(targetRef string),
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
			OnProcessed: func() {
				if onPublished != nil {
					onPublished(pinnedRef)
				}
			},
			OnStop: func() {
				drain.Release(context.Background())
			},
		})
	}

	var (
		lastPublishedMu  sync.Mutex
		lastPublishedRef string
	)

	refLeases := storage.NewRefLeasePool(
		leases,
		storage.PublisherLeaseName,
		ownerID,
		defaultPublisherLeaseTTL,
		shouldHold,
		storage.DefaultRefLeasePoolMaxHeld,
		storage.DefaultRefLeasePoolIdleGrace,
	)

	return bgloop.New(bgloop.Config{
		Name:         "publisher",
		BaseInterval: interval,
		MaxInterval:  maxInterval,
		Gate:         gate,
		Step: func(ctx context.Context) (int, error) {
			refs, err := changesets.ListPendingPublishRefs(ctx, defaultMaxPublishRefsPerStep)
			if err != nil {
				if ctx.Err() == nil {
					slog.Warn("list pending publish refs failed", "error", err)
				}
				return 0, err
			}
			if len(refs) == 0 {
				refLeases.ReleaseAll(ctx)
				if wantDepth.Swap(false) && leases == nil {
					sampleDepth(ctx)
				}
				return 0, nil
			}
			refLeases.SyncActive(ctx, refs)

			var (
				totalPublished   atomic.Int64
				publishedRefsMu  sync.Mutex
				publishedRefList []string
				firstErrMu       sync.Mutex
				firstErr         error
				wg               sync.WaitGroup
			)
			sem := make(chan struct{}, defaultMaxConcurrentPublishRefs)
			for _, ref := range refs {
				ref := ref
				drain := refLeases.Get(ref)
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
						publishedRefsMu.Lock()
						publishedRefList = append(publishedRefList, ref)
						publishedRefsMu.Unlock()
					} else {
						refLeases.Drop(ctx, ref, drain)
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
			published := int(totalPublished.Load())
			if published > 0 {
				broadcastRef := ""
				if len(publishedRefList) == 1 {
					broadcastRef = publishedRefList[0]
				}
				lastPublishedMu.Lock()
				lastPublishedRef = broadcastRef
				lastPublishedMu.Unlock()
			}
			if published == 0 {
				refLeases.ReleaseAll(ctx)
			} else {
				refLeases.ReleaseIfIdle(ctx)
			}
			return published, firstErr
		},
		SampleDepth: func(ctx context.Context) {
			if leases != nil {
				wantDepth.Store(true)
				return
			}
			sampleDepth(ctx)
		},
		OnProcessed: func() {
			if onPublished == nil {
				return
			}
			lastPublishedMu.Lock()
			ref := lastPublishedRef
			lastPublishedRef = ""
			lastPublishedMu.Unlock()
			onPublished(ref)
		},
		OnStop: func() {
			refLeases.ReleaseAll(context.Background())
		},
	})
}
