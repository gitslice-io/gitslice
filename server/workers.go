package server

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/internal/indexworker"
	"gitslice.io/gitslice/server/internal/searchshard"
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
		nudge := func() {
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
				case a.commitPublishedCh <- struct{}{}:
				default:
				}
			}
		}
		a.pubRunner = newLeasedPublisherRunner(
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

const (
	landQueueRecoveryInterval = 30 * time.Second
	landQueueRecoveryTimeout  = 30 * time.Second
)

// runLandQueueRecovery reloads persisted non-terminal land queue entries on
// startup (after the activity gate wakes) and periodically thereafter so
// entries survive restarts, deploys, and replica crashes without waking idle
// scale-to-zero SQL databases.
func (a *App) runLandQueueRecovery(ctx context.Context) {
	if a == nil || a.handlers == nil || a.handlers.LandQueue == nil {
		return
	}
	recoverOnce := func() {
		recCtx, cancel := context.WithTimeout(ctx, landQueueRecoveryTimeout)
		defer cancel()
		n, err := a.handlers.LandQueue.Recover(recCtx)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, service.ErrLandQueueClosed) {
				slog.Warn("land queue recovery pass failed", "error", err)
			}
			return
		}
		if n > 0 {
			slog.Info("recovered persisted land queue entries", "count", n)
		}
	}

	if a.gate != nil && a.gate.Wait(ctx) != nil {
		return
	}
	recoverOnce()

	ticker := time.NewTicker(landQueueRecoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if a.gate != nil && a.gate.Wait(ctx) != nil {
				return
			}
			recoverOnce()
		}
	}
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
		if summary.ManifestsWritten > 0 || summary.MergeFilesUpdated > 0 {
			slog.Info("slice manifest startup migration complete",
				"accounts_scanned", summary.AccountsScanned,
				"accounts_migrated", summary.AccountsMigrated,
				"manifests_written", summary.ManifestsWritten,
				"merge_files_updated", summary.MergeFilesUpdated,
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
				select {
				case a.commitPublishedCh <- struct{}{}:
				default:
				}
			}
		}
	})
}

const (
	logCompactionInterval      = 5 * time.Minute
	logCompactionBatchSize     = 100
	logCompactionBatchPause    = 100 * time.Millisecond
	logCompactionLeaseDuration = 2 * time.Minute
	// logCompactionLeaseBudget caps how long a replica runs batches inside a
	// single lease before releasing and re-acquiring a fresh lease, leaving a
	// safety margin so another replica cannot acquire an expired lease mid-run.
	logCompactionLeaseBudget = logCompactionLeaseDuration / 2
)

// runLogCompaction drains completed check_run_logs and automation_run_logs into
// object storage, offloads historical blame_snapshots / patchsets / automation_runs
// blobs, and prunes old processed outbox and pending_publish rows on startup and
// periodically afterward so SQL stays compact.
func (a *App) runLogCompaction(ctx context.Context) {
	archiver, hasArchiver := a.infra.db.(storage.LogArchiver)
	maintainer, hasMaintainer := a.infra.db.(storage.SQLStorageMaintainer)
	if !hasArchiver && !hasMaintainer {
		return
	}
	drain := func() {
		var totalLogs storage.LogCompactionStats
		var totalSQL storage.SQLCompactionStats
		now := time.Now().UTC()
		outboxBefore := now.Add(-storage.DefaultProcessedOutboxRetention)
		pendingBefore := now.Add(-storage.DefaultFinishedPendingPublishRetention)
		for {
			if ctx.Err() != nil {
				return
			}
			more := false
			storage.WithLease(ctx, a.infra.db.Coordinator(), "run_log_compaction", a.nodeID, logCompactionLeaseDuration, func(leaseCtx context.Context) {
				const maxBatchesPerLease = 50
				leaseStarted := time.Now()
				// Hard ceiling slightly inside the lease TTL so even a slow
				// batch cancels before another replica can take over.
				runCtx, cancel := context.WithTimeout(leaseCtx, logCompactionLeaseDuration-10*time.Second)
				defer cancel()
				for i := 0; i < maxBatchesPerLease; i++ {
					if runCtx.Err() != nil {
						return
					}
					var batchWork int64
					if hasArchiver {
						stats, err := archiver.CompactRunLogs(runCtx, logCompactionBatchSize)
						totalLogs.Add(stats)
						batchWork += int64(stats.TotalRunsCompacted())
						if err != nil {
							if runCtx.Err() == nil {
								slog.Warn("run log compaction batch failed", "error", err)
							}
							return
						}
					}
					if hasMaintainer {
						sqlStats, err := maintainer.CompactSQLStorage(runCtx, logCompactionBatchSize, outboxBefore, pendingBefore)
						totalSQL.Add(sqlStats)
						batchWork += sqlStats.TotalItemsProcessed()
						if err != nil {
							if runCtx.Err() == nil {
								slog.Warn("sql storage compaction batch failed", "error", err)
							}
							return
						}
					}
					if batchWork == 0 {
						return
					}
					if i == maxBatchesPerLease-1 || time.Since(leaseStarted) >= logCompactionLeaseBudget {
						more = true
						return
					}
					select {
					case <-runCtx.Done():
						return
					case <-time.After(logCompactionBatchPause):
					}
				}
			})
			if !more {
				break
			}
		}
		if totalLogs.TotalRunsCompacted() > 0 {
			slog.Info("compacted completed run logs to object store",
				"check_runs", totalLogs.CheckRunsCompacted,
				"check_log_rows_deleted", totalLogs.CheckLogRowsDeleted,
				"automation_runs", totalLogs.AutomationRunsCompacted,
				"automation_log_rows_deleted", totalLogs.AutomationLogRowsDeleted,
				"raw_bytes", totalLogs.RawBytesArchived,
				"compressed_bytes", totalLogs.CompressedBytesWritten,
			)
		}
		if totalSQL.TotalItemsProcessed() > 0 {
			slog.Info("compacted and pruned SQL storage",
				"outbox_deleted", totalSQL.OutboxRowsDeleted,
				"pending_publish_deleted", totalSQL.PendingPublishRowsDeleted,
				"blame_snapshots_offloaded", totalSQL.BlameSnapshotsOffloaded,
				"patchsets_offloaded", totalSQL.PatchsetsOffloaded,
				"automation_specs_offloaded", totalSQL.AutomationSpecsOffloaded,
				"automation_data_offloaded", totalSQL.AutomationDataOffloaded,
				"raw_bytes", totalSQL.RawBytesOffloaded,
				"compressed_bytes", totalSQL.CompressedBytesWritten,
			)
		}
	}

	// Run an initial drain once the activity gate wakes (immediately when
	// always-awake) so a cold-booted scale-to-zero server does not wake SQL.
	if a.gate != nil && a.gate.Wait(ctx) != nil {
		return
	}
	drain()

	ticker := time.NewTicker(logCompactionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if a.gate != nil && a.gate.Wait(ctx) != nil {
				return
			}
			drain()
		}
	}
}

const (
	defaultObjectGCInterval    = 24 * time.Hour
	objectGCLeaseDuration      = 2 * time.Minute
	objectGCPassTimeout        = 60 * time.Minute
	defaultPackCompactInterval = 24 * time.Hour
	packCompactLeaseDuration   = 2 * time.Minute
	packCompactPassTimeout     = 30 * time.Minute
	packCompactLeaseName       = "run_pack_compaction"
	defaultSearchGCInterval    = 6 * time.Hour
	searchGCLeaseDuration      = 10 * time.Minute
	searchGCLeaseName          = searchshard.GCLeaseName
)

type gcListerStore struct {
	objectstore.Store
	lister storage.ObjectLister
}

func (s *gcListerStore) ListObjects(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	return s.lister.ListObjects(ctx, prefix)
}

type keyInvalidator interface {
	InvalidateKeys(keys []string)
}

type gcBatchDeleterStore struct {
	objectstore.Store
	deleter     storage.ObjectBatchDeleter
	packedIdx   packed.Index
	invalidator keyInvalidator
}

func (s *gcBatchDeleterStore) DeleteBatch(ctx context.Context, keys []string) error {
	return deleteBatchWithPackedIndex(ctx, s.deleter, s.packedIdx, s.invalidator, keys)
}

type gcListerBatchDeleterStore struct {
	objectstore.Store
	lister      storage.ObjectLister
	deleter     storage.ObjectBatchDeleter
	packedIdx   packed.Index
	invalidator keyInvalidator
}

func (s *gcListerBatchDeleterStore) ListObjects(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	return s.lister.ListObjects(ctx, prefix)
}

func (s *gcListerBatchDeleterStore) DeleteBatch(ctx context.Context, keys []string) error {
	return deleteBatchWithPackedIndex(ctx, s.deleter, s.packedIdx, s.invalidator, keys)
}

func deleteBatchWithPackedIndex(ctx context.Context, deleter storage.ObjectBatchDeleter, packedIdx packed.Index, invalidator keyInvalidator, keys []string) error {
	if invalidator != nil {
		invalidator.InvalidateKeys(keys)
	}
	if packedIdx != nil {
		for _, key := range keys {
			if (strings.HasPrefix(key, "blobs/") && !strings.HasPrefix(key, "blobs/chunks/")) || strings.HasPrefix(key, "trees/") {
				if err := packedIdx.DeleteKey(ctx, key); err != nil {
					return err
				}
			}
		}
	}
	return deleter.DeleteBatch(ctx, keys)
}

// gcObjectStore returns an objectstore.Store for RunObjectGC that routes reads
// and single deletes through a.infra.objectStore (cache -> packed -> raw) while
// exposing optional ObjectLister and ObjectBatchDeleter capabilities from
// a.infra.rawObjectStore without modifying core wrappers.
func (a *App) gcObjectStore() objectstore.Store {
	if a == nil || a.infra == nil {
		return nil
	}
	base := a.infra.objectStore
	raw := a.infra.rawObjectStore
	if raw == nil {
		return base
	}
	if base == nil {
		return raw
	}
	lister, hasLister := raw.(storage.ObjectLister)
	if !hasLister {
		lister, hasLister = base.(storage.ObjectLister)
	}
	deleter, hasDeleter := raw.(storage.ObjectBatchDeleter)
	if !hasDeleter {
		deleter, hasDeleter = base.(storage.ObjectBatchDeleter)
	}
	var packedIdx packed.Index
	if a.infra.db != nil {
		packedIdx = a.infra.db.PackedObjects()
	}
	invalidator, _ := a.infra.uncachedObjectStore.(keyInvalidator)
	switch {
	case hasLister && hasDeleter:
		return &gcListerBatchDeleterStore{
			Store:       base,
			lister:      lister,
			deleter:     deleter,
			packedIdx:   packedIdx,
			invalidator: invalidator,
		}
	case hasLister:
		return &gcListerStore{
			Store:  base,
			lister: lister,
		}
	case hasDeleter:
		return &gcBatchDeleterStore{
			Store:       base,
			deleter:     deleter,
			packedIdx:   packedIdx,
			invalidator: invalidator,
		}
	default:
		return base
	}
}

type packCompactor interface {
	CompactWithOptions(ctx context.Context, keep func(id string) bool, opts packed.CompactOptions) (packed.CompactStats, error)
}

func (a *App) packCompactor() packCompactor {
	if a == nil || a.infra == nil {
		return nil
	}
	if c, ok := a.infra.uncachedObjectStore.(packCompactor); ok {
		return c
	}
	if c, ok := a.infra.objectStore.(packCompactor); ok {
		return c
	}
	return nil
}

// runPackCompaction runs periodic lease-coordinated packfile compaction when
// PackCompactEnabled is true (default true; disable with GITSLICE_PACK_COMPACT_ENABLED=0). It compacts packs whose live-byte ratio
// falls below PackCompactMinLiveRatio (default 0.50) and deletes packs with
// zero surviving indexed entries.
func (a *App) runPackCompaction(ctx context.Context) {
	if !a.cfg.Workers.PackCompactEnabled {
		return
	}
	compactor := a.packCompactor()
	if compactor == nil {
		return
	}
	interval := a.cfg.Workers.PackCompactInterval
	if interval <= 0 {
		interval = defaultPackCompactInterval
	}
	minLiveRatio := a.cfg.Workers.PackCompactMinLiveRatio
	if minLiveRatio <= 0 {
		minLiveRatio = packed.DefaultCompactMinLiveRatio
	} else if minLiveRatio > 1 {
		minLiveRatio = 1
	}
	opts := packed.CompactOptions{
		MinLiveRatio: minLiveRatio,
		DryRun:       a.cfg.Workers.PackCompactDryRun,
	}

	compactOnce := func() bool {
		unsupported := false
		storage.WithLease(ctx, a.infra.db.Coordinator(), packCompactLeaseName, a.nodeID, packCompactLeaseDuration, func(leaseCtx context.Context) {
			runCtx, cancel := context.WithTimeout(leaseCtx, packCompactPassTimeout)
			defer cancel()
			stopRenew := storage.KeepLeaseAlive(runCtx, a.infra.db.Coordinator(), packCompactLeaseName, a.nodeID, packCompactLeaseDuration)
			defer stopRenew()
			stats, err := compactor.CompactWithOptions(runCtx, nil, opts)
			if err != nil {
				if errors.Is(err, packed.ErrCompactionUnsupported) {
					slog.Info("pack compaction skipped: packed object index does not support compaction")
					unsupported = true
					return
				}
				if ctx.Err() == nil {
					slog.Warn("pack compaction pass failed", "dry_run", opts.DryRun, "error", err)
				}
				return
			}
			slog.Info("pack compaction pass completed",
				"dry_run", opts.DryRun,
				"packs_scanned", stats.PacksScanned,
				"packs_compacted", stats.PacksCompacted,
				"packs_deleted", stats.PacksDeleted,
				"packs_skipped", stats.PacksSkipped,
				"objects_kept", stats.ObjectsKept,
				"objects_removed", stats.ObjectsRemoved,
				"bytes_before", stats.BytesBefore,
				"bytes_after", stats.BytesAfter,
				"bytes_reclaimed", stats.BytesReclaimed,
			)
		})
		return !unsupported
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
			if !compactOnce() {
				return
			}
		}
	}
}

type objectGCConfig struct {
	enabled     bool
	apply       bool
	interval    time.Duration
	gracePeriod time.Duration
	batchSize   int
	maxObjects  int
}

func loadObjectGCConfigFromEnv() objectGCConfig {
	cfg := objectGCConfig{
		enabled:     parseObjectGCBoolEnv("GITSLICE_OBJECT_GC_ENABLED", true),
		apply:       parseObjectGCBoolEnv("GITSLICE_OBJECT_GC_APPLY", true),
		interval:    defaultObjectGCInterval,
		gracePeriod: storage.DefaultObjectGCGracePeriod,
		batchSize:   storage.DefaultObjectGCBatchSize,
	}
	if raw := strings.TrimSpace(os.Getenv("GITSLICE_OBJECT_GC_INTERVAL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			cfg.interval = d
		} else {
			slog.Warn("ignoring invalid GITSLICE_OBJECT_GC_INTERVAL; using default", "value", raw, "default", cfg.interval)
		}
	}
	if raw := strings.TrimSpace(os.Getenv("GITSLICE_OBJECT_GC_GRACE_PERIOD")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			cfg.gracePeriod = d
		} else {
			slog.Warn("ignoring invalid GITSLICE_OBJECT_GC_GRACE_PERIOD; using default", "value", raw, "default", cfg.gracePeriod)
		}
	}
	if raw := strings.TrimSpace(os.Getenv("GITSLICE_OBJECT_GC_BATCH_SIZE")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			cfg.batchSize = n
		} else {
			slog.Warn("ignoring invalid GITSLICE_OBJECT_GC_BATCH_SIZE; using default", "value", raw, "default", cfg.batchSize)
		}
	}
	if raw := strings.TrimSpace(os.Getenv("GITSLICE_OBJECT_GC_MAX_OBJECTS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			cfg.maxObjects = n
		} else {
			slog.Warn("ignoring invalid GITSLICE_OBJECT_GC_MAX_OBJECTS; using default", "value", raw)
		}
	}
	return cfg
}

func parseObjectGCBoolEnv(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return v
}

func (a *App) buildObjectGCOptions(gcCfg objectGCConfig, nowFn func() time.Time) storage.ObjectGCOptions {
	var caches storage.CacheStore
	if a != nil && a.infra != nil && a.infra.db != nil {
		caches = a.infra.db.Caches()
	}
	return storage.ObjectGCOptions{
		GracePeriod: gcCfg.gracePeriod,
		DryRun:      !gcCfg.apply,
		BatchSize:   gcCfg.batchSize,
		MaxObjects:  gcCfg.maxObjects,
		ExtraRoots:  storage.LiveCacheExtraRootsFunc(caches, nowFn),
		Now:         nowFn,
	}
}

// runObjectGC runs periodic lease-coordinated reachable-graph garbage
// collection over the configured object store (enabled and applying by default;
// set GITSLICE_OBJECT_GC_ENABLED=0 to disable or GITSLICE_OBJECT_GC_APPLY=0 for
// dry-run mode), and waits on the server's activity gate so idle deployments
// stay scaled to zero.
func (a *App) runObjectGC(ctx context.Context) {
	gcCfg := loadObjectGCConfigFromEnv()
	if !gcCfg.enabled {
		return
	}
	gcBackend, ok := a.infra.db.(storage.ObjectGCBackend)
	if !ok {
		return
	}
	sweep := func() {
		storage.WithLease(ctx, a.infra.db.Coordinator(), storage.ObjectGCLeaseName, a.nodeID, objectGCLeaseDuration, func(leaseCtx context.Context) {
			runCtx, cancel := context.WithTimeout(leaseCtx, objectGCPassTimeout)
			defer cancel()
			stopRenew := storage.KeepLeaseAlive(runCtx, a.infra.db.Coordinator(), storage.ObjectGCLeaseName, a.nodeID, objectGCLeaseDuration)
			defer stopRenew()
			stats, err := gcBackend.RunObjectGC(runCtx, a.gcObjectStore(), a.buildObjectGCOptions(gcCfg, nil))
			if err != nil {
				if ctx.Err() == nil {
					slog.Warn("object store gc pass failed", "dry_run", !gcCfg.apply, "error", err)
				}
				return
			}
			slog.Info("object store gc pass completed",
				"dry_run", stats.DryRun,
				"roots_scanned", stats.RootsScanned,
				"trees_visited", stats.TreesVisited,
				"live_blobs", stats.LiveBlobs,
				"candidates_scanned", stats.CandidatesScanned,
				"reclaimed_objects", stats.ReclaimedObjects,
				"reclaimed_bytes", stats.ReclaimedBytes,
				"skipped_grace_window", stats.SkippedGraceWindow,
				"duration_ms", stats.DurationMs,
			)
		})
	}

	ticker := time.NewTicker(gcCfg.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if a.gate != nil && a.gate.Wait(ctx) != nil {
				return
			}
			sweep()
		}
	}
}

func (a *App) buildSearchShardGCOptions(nowFn func() time.Time) searchshard.GCOptions {
	gracePeriod := a.cfg.Workers.SearchGCGracePeriod
	if gracePeriod <= 0 {
		gracePeriod = searchshard.DefaultGCGracePeriod
	}
	var ptrObjects objectstore.Store
	if a != nil && a.infra != nil {
		ptrObjects = a.infra.rawObjectStore
	}
	return searchshard.GCOptions{
		PointerObjects: ptrObjects,
		GracePeriod:    gracePeriod,
		DryRun:         a.cfg.Workers.SearchGCDryRun,
		Now:            nowFn,
	}
}

// runSearchShardGC runs periodic lease-coordinated fail-closed mark-and-sweep
// garbage collection over search/ shards, manifests, and stale commit pointers
// (enabled by default; set GITSLICE_SEARCH_GC_ENABLED=0 to disable), waiting on
// the server's activity gate so idle deployments stay scaled to zero.
func (a *App) runSearchShardGC(ctx context.Context) {
	if a == nil || a.infra == nil || a.infra.db == nil || !a.cfg.Workers.SearchGCEnabled {
		return
	}
	store := a.gcObjectStore()
	if store == nil {
		return
	}
	if _, ok := store.(storage.ObjectLister); !ok {
		return
	}
	interval := a.cfg.Workers.SearchGCInterval
	if interval <= 0 {
		interval = defaultSearchGCInterval
	}
	opts := a.buildSearchShardGCOptions(nil)

	sweep := func() {
		storage.WithLease(ctx, a.infra.db.Coordinator(), searchGCLeaseName, a.nodeID, searchGCLeaseDuration, func(leaseCtx context.Context) {
			runCtx, cancel := context.WithTimeout(leaseCtx, searchGCLeaseDuration-15*time.Second)
			defer cancel()
			stats, err := searchshard.RunGC(runCtx, store, opts)
			if err != nil {
				if runCtx.Err() == nil {
					slog.Warn("search shard gc pass failed", "dry_run", opts.DryRun, "error", err)
				}
				return
			}
			slog.Info("search shard gc pass completed",
				"dry_run", stats.DryRun,
				"heads_scanned", stats.HeadsScanned,
				"recent_commits", stats.RecentCommits,
				"live_manifests", stats.LiveManifests,
				"live_shards", stats.LiveShards,
				"candidates_scanned", stats.CandidatesScanned,
				"reclaimed_objects", stats.ReclaimedObjects,
				"reclaimed_bytes", stats.ReclaimedBytes,
				"skipped_grace_window", stats.SkippedGraceWindow,
				"duration_ms", stats.DurationMs,
			)
		})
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
			sweep()
		}
	}
}

func (a *App) runCommitPublishedBroadcaster(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.commitPublishedCh:
			pubCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := a.bus.Publish(pubCtx, clusterbus.Signal{
				Kind:   clusterbus.KindCommitPublished,
				Target: storage.DefaultTargetRef,
			})
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("cluster bus commit published broadcast failed", "error", err)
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
