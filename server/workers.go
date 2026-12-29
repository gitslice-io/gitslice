package server

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/internal/indexworker"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
)

type workerGroup struct {
	wg sync.WaitGroup
}

func (g *workerGroup) Go(fn func()) {
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		fn()
	}()
}

func (g *workerGroup) Wait() {
	g.wg.Wait()
}

func (a *App) initIndexAndPublishWorkers(cfg Config, db storage.Backend, dispatcher *events.Dispatcher, derivedMgr *derived.Manager, searchSvc *searchshard.Service) {
	if !cfg.Workers.DisableIndexWorker {
		iw := indexworker.New(db.Changesets(), cfg.Workers.IndexBatchSize, cfg.Workers.IndexInterval, cfg.Workers.IndexBackoffMax)
		iw.SetGate(a.gate)
		iw.SetLeaseCoordinator(db.Coordinator(), a.nodeID)
		iw.SetDerivedManager(derivedMgr, derived.FsnodesName, derived.SkeletonManifestsName)
		if searchSvc != nil {
			iw.SetSearchIndexer(searchIndexerAdapter{svc: searchSvc})
		}
		a.indexWorker = iw
	}
	if !cfg.Workers.DisableAsyncPublisher {
		// A landed commit records changeset.submitted in its transaction.
		nudge := func(targetRef string) {
			if a.indexWorker != nil {
				a.indexWorker.Nudge()
			}
			if a.projectorRunner != nil {
				a.projectorRunner.Nudge()
			}
			dispatcher.Nudge()
			a.commitHydrator.Nudge()
			if a.handlers != nil {
				a.handlers.NotifyCommitPublished()
			}
			if a.commitPublishedCh != nil {
				select {
				case a.commitPublishedCh <- targetRef:
				default:
				}
			}
		}
		a.pubRunner = newLeasedPublisherRunnerWithRef(
			db.Changesets(),
			cfg.Workers.PublishBatchSize,
			cfg.Workers.PublishInterval,
			cfg.Workers.PublishBackoffMax,
			nudge,
			a.gate,
			db.Coordinator(),
			a.nodeID,
			"",
		)
		db.Changesets().SetPendingPublishListener(a.pubRunner.Nudge)
	}
}

// StartWorkers launches all background workers under app.workers so Shutdown
// can cancel and drain them cleanly before the database is closed.
func (a *App) StartWorkers(ctx context.Context) {
	if a.dispatcher != nil {
		a.workers.Go(func() { a.dispatcher.Run(ctx) })
	}
	if a.workflowEngine != nil {
		a.workers.Go(func() { a.runWorkflowScheduler(ctx) })
	}
	if a.projectorRunner != nil {
		a.workers.Go(func() { a.projectorRunner.Run(ctx) })
	}
	if a.infra != nil && a.infra.db != nil && a.infra.objectStore != nil {
		a.workers.Go(func() { a.runSliceManifestMigration(ctx) })
		a.workers.Go(func() { a.runLogCompaction(ctx) })
		a.workers.Go(func() { a.runObjectGC(ctx) })
		a.workers.Go(func() { a.runPackCompaction(ctx) })
		a.workers.Go(func() { a.runSearchShardGC(ctx) })
	}
	if a.indexWorker != nil {
		a.workers.Go(func() { a.indexWorker.Run(ctx) })
	}
	if a.pubRunner != nil {
		a.workers.Go(func() { a.pubRunner.Run(ctx) })
	}
	if a.commitHydrator != nil {
		a.workers.Go(func() { a.commitHydrator.Run(ctx) })
	}
	if a.bus != nil && a.commitPublishedCh != nil {
		a.workers.Go(func() { a.runCommitPublishedBroadcaster(ctx) })
	}
	if a.handlers != nil {
		if a.handlers.LandQueue != nil {
			a.workers.Go(func() { a.runLandQueueRecovery(ctx) })
		}
		for _, worker := range a.handlers.Workers(service.WorkerOptions{
			DisableBlameWarmer: a.cfg.Workers.DisableBlameWarmer,
			GitBlobBackfill:    a.cfg.Workers.GitBlobBackfill,
			Gate:               a.gate,
		}) {
			worker := worker
			a.workers.Go(func() { worker(ctx) })
		}
	}
}

// runPeriodic executes step on a fixed interval while obeying the server's
// activity gate ("idle when unused"). When runImmediate is true, step runs once
// as soon as the gate wakes before entering the ticker loop. Returning false
// from step stops the loop cleanly.
func (a *App) runPeriodic(ctx context.Context, interval time.Duration, runImmediate bool, step func() bool) {
	if runImmediate {
		if a.gate != nil && a.gate.Wait(ctx) != nil {
			return
		}
		if !step() {
			return
		}
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if a.gate != nil && a.gate.Wait(ctx) != nil {
				return
			}
			if !step() {
				return
			}
		}
	}
}

const (
	landQueueRecoveryInterval = 30 * time.Second
	landQueueRecoveryTimeout  = 30 * time.Second

	workflowScheduleTickTimeout = 30 * time.Second
	workflowScheduleMaxBatches  = 10
)

// workflowScheduleTickInterval is var for deterministic tests.
var workflowScheduleTickInterval = 30 * time.Second

// runWorkflowScheduler runs the fallback deadline and cron scheduler loop when
// Cloudflare Doorbell SchedulerAlarm is not configured (local dev / self-hosted
// without Cloudflare). When Doorbell IS configured, deadlines arrive via push
// POST /internal/scheduler-tick with zero idle DB traffic (H26).
func (a *App) runWorkflowScheduler(ctx context.Context) {
	if a == nil || a.workflowEngine == nil {
		return
	}
	if a.cfg.Integrations.DoorbellURL != "" && a.cfg.Integrations.DoorbellSecret != "" {
		return
	}
	runTick := func() {
		tickCtx, cancel := context.WithTimeout(ctx, workflowScheduleTickTimeout)
		defer cancel()
		if _, err := a.workflowEngine.HandleSchedulerTick(tickCtx, workflows.TickRequest{}); err != nil {
			if tickCtx.Err() == nil {
				slog.Warn("workflow scheduler tick failed", "error", err)
			}
		}
	}

	runTick()

	ticker := time.NewTicker(workflowScheduleTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runTick()
		}
	}
}

// runLandQueueRecovery reloads persisted non-terminal land queue entries on
// startup (after the activity gate wakes) and periodically thereafter so
// entries survive restarts, deploys, and replica crashes without waking idle
// scale-to-zero SQL databases.
func (a *App) runLandQueueRecovery(ctx context.Context) {
	if a == nil || a.handlers == nil || a.handlers.LandQueue == nil {
		return
	}
	a.runPeriodic(ctx, landQueueRecoveryInterval, true, func() bool {
		recCtx, cancel := context.WithTimeout(ctx, landQueueRecoveryTimeout)
		defer cancel()
		n, err := a.handlers.LandQueue.Recover(recCtx)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, service.ErrLandQueueClosed) {
				slog.Warn("land queue recovery pass failed", "error", err)
			}
			return true
		}
		if n > 0 {
			slog.Info("recovered persisted land queue entries", "count", n)
		}
		return true
	})
}

func (a *App) runSliceManifestMigration(ctx context.Context) {
	if a.gate != nil && a.gate.Wait(ctx) != nil {
		return
	}
	storage.WithLease(ctx, a.infra.db.Coordinator(), "slice_manifest_migration", a.nodeID, 2*time.Minute, func(leaseCtx context.Context) {
		summary, err := service.MigrateAllSliceManifests(leaseCtx, service.SliceManifestMigrationDeps{
			Auth:       a.infra.db.Auth(),
			Repository: a.infra.db.Repository(),
			Slices:     a.infra.db.Slices(),
			Blobs:      a.infra.db.Blobs(),
			Objects:    a.infra.objectStore,
			Mirrors:    a.infra.db.GitMirrors(),
		})
		if err != nil {
			if leaseCtx.Err() == nil {
				slog.Warn("slice manifest startup migration finished with errors",
					"error", err,
					"accounts_scanned", summary.AccountsScanned,
					"accounts_migrated", summary.AccountsMigrated,
					"manifests_written", summary.ManifestsWritten,
					"merge_files_updated", summary.MergeFilesUpdated,
				)
			}
		}
		if summary.ManifestsWritten > 0 || summary.MergeFilesUpdated > 0 || summary.ConfigV2FilesMigrated > 0 {
			slog.Info("slice manifest startup migration complete",
				"accounts_scanned", summary.AccountsScanned,
				"accounts_migrated", summary.AccountsMigrated,
				"manifests_written", summary.ManifestsWritten,
				"merge_files_updated", summary.MergeFilesUpdated,
				"config_v2_files_migrated", summary.ConfigV2FilesMigrated,
				"slices_skipped", summary.SlicesSkipped,
			)
			if a.indexWorker != nil {
				a.indexWorker.Nudge()
			}
			if a.projectorRunner != nil {
				a.projectorRunner.Nudge()
			}
			if a.commitHydrator != nil {
				a.commitHydrator.Nudge()
			}
			if a.commitPublishedCh != nil {
				broadcastRef := ""
				if len(summary.CommittedRefs) == 1 {
					broadcastRef = summary.CommittedRefs[0]
				}
				select {
				case a.commitPublishedCh <- broadcastRef:
				default:
				}
			}
		}
	})
}

func (a *App) runCommitPublishedBroadcaster(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case targetRef := <-a.commitPublishedCh:
			pubCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := a.bus.Publish(pubCtx, clusterbus.Signal{
				Kind:   clusterbus.KindCommitPublished,
				Target: targetRef,
			})
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("cluster bus commit published broadcast failed", "target_ref", targetRef, "error", err)
			}
		}
	}
}

type searchIndexerAdapter struct {
	svc *searchshard.Service
}

func (a searchIndexerAdapter) IndexRefCommit(ctx context.Context, targetRef, commitID string) error {
	if a.svc == nil {
		return nil
	}
	if account, ok := storage.ParseAccountMainRef(targetRef); ok {
		_, err := a.svc.IndexScopeCommit(ctx, account, commitID)
		if errors.Is(err, searchshard.ErrAutoIndexLimitExceeded) || errors.Is(err, searchshard.ErrIndexLeaseHeld) {
			return nil
		}
		return err
	}
	return a.IndexCommit(ctx, commitID)
}

func (a searchIndexerAdapter) IndexCommit(ctx context.Context, commitID string) error {
	if a.svc == nil {
		return nil
	}
	// When the unified global manifest is still cold (e.g. first seed on a
	// multi-tenant prod instance), compact the changed account scopes FIRST
	// (~1-2s) so active tenants immediately reach zero delta lag even if a
	// rolling deploy interrupts the longer global cold build.
	if !a.svc.HasScopeManifest(ctx, "") {
		scopeErr := a.svc.IndexChangedScopes(ctx, commitID)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := a.svc.IndexCommit(ctx, commitID); err != nil {
			if ctx.Err() != nil {
				return err
			}
			if errors.Is(err, searchshard.ErrAutoIndexLimitExceeded) {
				slog.Info("searchshard global auto-index exceeded limit; serving from scoped manifests", "commit_id", commitID, "error", err)
			} else {
				slog.Warn("searchshard cold global indexing failed; serving from scoped manifests", "commit_id", commitID, "error", err)
			}
			return scopeErr
		}
		return scopeErr
	}

	// Warm global manifest: incremental compaction rebuilds only touched shards (~1-3s).
	if _, err := a.svc.IndexCommit(ctx, commitID); err != nil {
		if ctx.Err() != nil {
			return err
		}
		if errors.Is(err, searchshard.ErrAutoIndexLimitExceeded) {
			slog.Info("searchshard global auto-index exceeded limit, indexing changed account scopes", "commit_id", commitID, "error", err)
		} else {
			slog.Warn("searchshard global indexing failed, falling back to changed account scopes", "commit_id", commitID, "error", err)
		}
		return a.svc.IndexChangedScopes(ctx, commitID)
	}
	return nil
}

type codeIntelFastForwardAdapter struct {
	svc *service.CodeIntelService
}

func (a codeIntelFastForwardAdapter) FastForwardCommit(ctx context.Context, targetRef, commitID string) error {
	if a.svc == nil {
		return nil
	}
	return a.svc.FastForwardCommit(ctx, targetRef, commitID)
}
