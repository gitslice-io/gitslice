package server

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/internal/activity"
	"gitslice.io/gitslice/internal/bgloop"
	"gitslice.io/gitslice/internal/storage"
)

const (
	defaultPublishInterval    = bgloop.DefaultBaseInterval
	defaultPublishMaxInterval = bgloop.DefaultMaxInterval
	defaultPublisherLeaseTTL  = 15 * time.Second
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
	drain := storage.NewDrainLease(
		leases,
		storage.PublisherLeaseName(targetRef),
		ownerID,
		defaultPublisherLeaseTTL,
		shouldHold,
	)
	var wantDepth atomic.Bool
	sampleDepth := func(ctx context.Context) {
		depth, depthErr := changesets.PendingPublishDepth(ctx)
		if depthErr == nil {
			storage.SetPendingPublishQueueDepth(depth)
		} else if ctx.Err() == nil {
			slog.Warn("pending publish queue depth sample failed", "error", depthErr)
		}
	}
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
				published, err := changesets.PublishPending(stepCtx, batchSize)
				if err != nil && stepCtx.Err() == nil {
					slog.Warn("pending publish batch failed", "error", err)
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
