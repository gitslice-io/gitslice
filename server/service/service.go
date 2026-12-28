package service

import (
	"context"

	"gitslice.io/gitslice/contracts/clientversion"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/analytics"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/blame"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/internal/pubsub"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
)

// ObjectStore is the content-addressed blob and tree storage interface used by
// service handlers.
type ObjectStore = objectstore.Store

// Options configures optional server integrations and runtime dependencies for
// service handlers, avoiding post-hoc field mutation after construction.
type Options struct {
	AutomationEngine       *automations.Engine
	Doorbell               *doorbell.Client
	CIRunners              []string
	OperatorSubjects       []string
	GitMirrors             *gitmirror.Runner
	AgentSignupEnabled     bool
	ClerkUsers             ClerkUserDirectory
	ActivityGate           *activity.Gate
	ClusterBus             clusterbus.Bus
	LeaseCoordinator       storage.LeaseCoordinator
	NodeID                 string
	OnCommitPublished      func(targetRef string)
	OnLocalCommitPublished func(targetRef string)
	Derived                *derived.Manager
	SearchIndex            *searchshard.Service
	LandQueue              LandQueueConfig
	FlakeRetryPolicy       *FlakeRetryPolicy
}

// WorkerFunc is a blocking background loop that exits when ctx is canceled.
type WorkerFunc func(ctx context.Context)

// WorkerOptions controls which background workers Handlers.Workers returns.
type WorkerOptions struct {
	DisableBlameWarmer bool
	GitBlobBackfill    bool
	// Gate overrides the Handlers' ActivityGate when non-nil.
	Gate *activity.Gate
}

// Handlers groups all Gitslice RPC service implementations constructed by [New].
type Handlers struct {
	Auth         *AuthService
	Repository   *RepositoryService
	Blob         *BlobService
	Slice        *SliceService
	Workspace    *WorkspaceService
	Changeset    *ChangesetService
	Stack        *ChangesetStackService
	Runner       *RunnerService
	Agent        *AgentService
	Check        *CheckService
	Secret       *SecretService
	Issue        *IssueService
	Cache        *CacheService
	Release      *ReleaseService
	CodeIntel    *CodeIntelService
	Notification *NotificationService
	// Trigger and AutomationRun need an engine (design/34_triggers.md), which
	// the server sets.
	Automation    *AutomationService
	AutomationRun *AutomationRunService
	LandQueue     *ServiceLandQueue

	gate   *activity.Gate
	leases storage.LeaseCoordinator
	nodeID string
	watch  *notification.WatchHub
}

// Stores supplies the metadata persistence backends required by [New].
type Stores struct {
	Auth       storage.AuthStore
	Blobs      storage.BlobStore
	Changesets storage.ChangesetStore
	Repository storage.RepositoryStore
	Slices     storage.SliceStore
	Agents     storage.AgentStore
	Checks     storage.CheckStore
	// Issues is optional: without it the IssueService is unavailable.
	Issues storage.IssueStore
	// Caches is optional: without it warm build-cache CacheService is unavailable.
	Caches storage.CacheStore
	// Releases is optional: without it the ReleaseService is unavailable.
	Releases storage.ReleaseStore
	// CodeIntel is optional: without it SCIP index upload/list/delete are unavailable (Tier-1 fallback still works).
	CodeIntel storage.CodeIntelStore
	// Notifications is optional: without it persisted inbox items are disabled.
	Notifications storage.NotificationStore
	// DomainEvents is optional: when set, WatchHub persists monotonic seq:<N>
	// domain events for clock-skew-free watch catch-up.
	DomainEvents storage.DomainEventStore
	// Blames is optional: without it every blame walks the file's history.
	Blames storage.BlameStore
	// Automations is optional: without it the trigger services are unavailable.
	Automations storage.AutomationStore
	// Projectors is optional: when set, catalog RPCs report projector freshness metadata.
	Projectors storage.ProjectorStore
}

// New builds all RPC handlers with optional integrations and background worker
// dependencies wired upfront.
func New(stores Stores, objectStore ObjectStore, analyticsClient analytics.Client, options ...Options) *Handlers {
	var opts Options
	if len(options) > 0 {
		opts = options[0]
	}
	validator := diffValidator{
		Blobs:      stores.Blobs,
		Repository: stores.Repository,
		Slices:     stores.Slices,
	}
	hub := runnerhub.New()
	checkLogs := pubsub.NewHub[*corev1.CheckRunLog](256)
	watch := notification.NewWatchHubWithEvents(opts.ClusterBus, stores.DomainEvents)
	stores.Checks = notification.WrapCheckStore(stores.Checks, watch)
	stores.Automations = notification.WrapAutomationStore(stores.Automations, watch)
	stores.Notifications = notification.WrapNotificationStore(stores.Notifications, watch)
	stores.Changesets = notification.WrapChangesetStore(stores.Changesets, watch)
	checkDispatcher := &checkDispatcher{
		Auth:        stores.Auth,
		Checks:      stores.Checks,
		Changesets:  stores.Changesets,
		Repository:  stores.Repository,
		Slices:      stores.Slices,
		Agents:      stores.Agents,
		Automations: stores.Automations,
		ObjectStore: objectStore,
		hub:         hub,
		checkLogs:   checkLogs,
		bus:         opts.ClusterBus,
		watch:       watch,
	}
	blobService := &BlobService{
		Auth:        stores.Auth,
		Blobs:       stores.Blobs,
		Slices:      stores.Slices,
		ObjectStore: objectStore,
		gate:        opts.ActivityGate,
		leases:      opts.LeaseCoordinator,
		nodeID:      opts.NodeID,
	}
	csCore := &changesetCore{
		Auth:            stores.Auth,
		Blobs:           stores.Blobs,
		Changesets:      stores.Changesets,
		Repository:      stores.Repository,
		Slices:          stores.Slices,
		Agents:          stores.Agents,
		Checks:          stores.Checks,
		Issues:          stores.Issues,
		Notifications:   stores.Notifications,
		Automations:     stores.Automations,
		ObjectStore:     objectStore,
		Analytics:       analyticsClient,
		validator:       validator,
		dispatcher:      checkDispatcher,
		blobService:     blobService,
		gitMirrorRunner: opts.GitMirrors,
		watch:           watch,
		Leases:          opts.LeaseCoordinator,
		NodeID:          opts.NodeID,
	}
	changesetSvc := &ChangesetService{changesetCore: csCore}
	checkSvc := &CheckService{
		Auth:          stores.Auth,
		Changesets:    stores.Changesets,
		Slices:        stores.Slices,
		Repository:    stores.Repository,
		Checks:        stores.Checks,
		Notifications: stores.Notifications,
		Automations:   stores.Automations,
		Agents:        stores.Agents,
		checkLogs:     checkLogs,
		dispatcher:    checkDispatcher,
		hub:           hub,
	}
	if opts.FlakeRetryPolicy != nil {
		checkSvc.SetFlakeRetryPolicy(*opts.FlakeRetryPolicy)
	}
	authSvc := &AuthService{
		Auth:               stores.Auth,
		Slices:             stores.Slices,
		Analytics:          analyticsClient,
		AgentSignupEnabled: opts.AgentSignupEnabled,
		ClerkUsers:         opts.ClerkUsers,
		OperatorSubjects:   opts.OperatorSubjects,
		ObjectStore:        objectStore,
		watch:              watch,
	}
	automationSvc := &AutomationService{
		Auth: stores.Auth, Agents: stores.Agents, Changesets: stores.Changesets, Slices: stores.Slices, Repository: stores.Repository, Checks: stores.Checks,
		Automations: stores.Automations, Projectors: stores.Projectors, Tree: TreeFiles{Repository: stores.Repository, Objects: objectStore},
	}
	runnerSvc := &RunnerService{
		Auth:              stores.Auth,
		Slices:            stores.Slices,
		Agents:            stores.Agents,
		Changesets:        stores.Changesets,
		Repository:        stores.Repository,
		Checks:            stores.Checks,
		Automations:       stores.Automations,
		Notifications:     stores.Notifications,
		Releases:          stores.Releases,
		ObjectStore:       objectStore,
		hub:               hub,
		checkLogs:         checkLogs,
		watch:             watch,
		dispatcher:        checkDispatcher,
		changesets:        changesetSvc,
		automationSvc:     automationSvc,
		gate:              opts.ActivityGate,
		bus:               opts.ClusterBus,
		leases:            opts.LeaseCoordinator,
		nodeID:            opts.NodeID,
		onCommitPublished: opts.OnCommitPublished,
	}
	landQueueCfg := opts.LandQueue
	prevLandChanged := landQueueCfg.OnEntryChanged
	landQueueCfg.OnEntryChanged = func(ctx context.Context, entry LandEntry) {
		if watch != nil {
			watch.NotifyChangesetForced(ctx, entry.ChangesetID, "changeset.updated")
			watch.NotifySlice(ctx, entry.Key.Account, entry.Key.Slice, "changeset.updated", entry.ChangesetID)
		}
		if prevLandChanged != nil {
			prevLandChanged(ctx, entry)
		}
	}
	landQueue := NewServiceLandQueue(changesetSvc, checkSvc, landQueueCfg)
	csCore.landQueue = landQueue
	codeIntelSvc := &CodeIntelService{
		Auth:        stores.Auth,
		Slices:      stores.Slices,
		Repository:  stores.Repository,
		Changesets:  stores.Changesets,
		CodeIntel:   stores.CodeIntel,
		ObjectStore: objectStore,
		Derived:     opts.Derived,
		SearchIndex: opts.SearchIndex,
		Leases:      opts.LeaseCoordinator,
		NodeID:      opts.NodeID,
	}

	h := &Handlers{
		Auth: authSvc,
		Repository: &RepositoryService{
			Auth:              stores.Auth,
			Blobs:             stores.Blobs,
			Changesets:        stores.Changesets,
			Repository:        stores.Repository,
			Slices:            stores.Slices,
			ObjectStore:       objectStore,
			Blames:            stores.Blames,
			Derived:           opts.Derived,
			SearchIndex:       opts.SearchIndex,
			CodeIntel:         codeIntelSvc,
			validator:         validator,
			changesetsCore:    csCore,
			gate:              opts.ActivityGate,
			onCommitPublished: opts.OnLocalCommitPublished,
		},
		Blob: blobService,
		Slice: &SliceService{
			Auth:            stores.Auth,
			Repository:      stores.Repository,
			Slices:          stores.Slices,
			Agents:          stores.Agents,
			Blobs:           stores.Blobs,
			Objects:         objectStore,
			Analytics:       analyticsClient,
			gitMirrorRunner: opts.GitMirrors,
			watch:           watch,
		},
		Workspace: &WorkspaceService{
			Auth:        stores.Auth,
			Repository:  stores.Repository,
			Slices:      stores.Slices,
			ObjectStore: objectStore,
			validator:   validator,
		},
		Changeset: changesetSvc,
		Stack:     &ChangesetStackService{changesetCore: csCore},
		Runner:    runnerSvc,
		Agent:     &AgentService{RunnerService: runnerSvc},
		Check:     checkSvc,
		Secret:    &SecretService{Auth: stores.Auth, Slices: stores.Slices},
		Issue: &IssueService{
			Auth:         stores.Auth,
			Slices:       stores.Slices,
			Agents:       stores.Agents,
			Issues:       stores.Issues,
			OnSliceEvent: watch.NotifySlice,
		},
		Cache: &CacheService{
			Auth:       stores.Auth,
			Slices:     stores.Slices,
			Changesets: stores.Changesets,
			Caches:     stores.Caches,
		},
		Release: &ReleaseService{
			Auth:              stores.Auth,
			Slices:            stores.Slices,
			Repository:        stores.Repository,
			Agents:            stores.Agents,
			Releases:          stores.Releases,
			ObjectStore:       objectStore,
			OnCLIReleaseReady: runnerSvc.NotifyCLIReleaseReady,
			OnSliceEvent:      watch.NotifySlice,
		},
		CodeIntel: codeIntelSvc,
		Notification: &NotificationService{
			Auth:                          stores.Auth,
			Changesets:                    stores.Changesets,
			Slices:                        stores.Slices,
			Checks:                        stores.Checks,
			Automations:                   stores.Automations,
			Notifications:                 stores.Notifications,
			Agents:                        stores.Agents,
			DomainEvents:                  stores.DomainEvents,
			ActionItems:                   authSvc,
			AuthorizeAutomationFolderRead: automationSvc.ensureAutomationFolderRunReadAccess,
			ListAccountRunners:            runnerSvc.listAuthorizedAccountRunners,
			AutomationRunProto:            automationRunProto,
			Watch:                         watch,
		},
		Automation: automationSvc,
		AutomationRun: &AutomationRunService{
			Auth: stores.Auth, Agents: stores.Agents, Changesets: stores.Changesets, Blobs: stores.Blobs, Slices: stores.Slices, Issues: stores.Issues, Repository: stores.Repository, Checks: stores.Checks,
			Automations: stores.Automations, Tree: TreeFiles{Repository: stores.Repository, Objects: objectStore},
			ChangesetService: changesetSvc,
			CodeIntel:        codeIntelSvc,
			latestCLIVersion: runnerSvc.LatestCLIVersion,
			watch:            watch,
		},
		LandQueue: landQueue,
		gate:      opts.ActivityGate,
		leases:    opts.LeaseCoordinator,
		nodeID:    opts.NodeID,
		watch:     watch,
	}
	checkDispatcher.reuseChecks = changesetSvc.reuseIdenticalTreeChecks
	if opts.GitMirrors != nil {
		h.Notification.Mirrors = opts.GitMirrors.Mirrors
		opts.GitMirrors.SetOnPushAlertChanged(h.Slice.notifyMirrorInbox)
		opts.GitMirrors.SetOnChangesetSubmitted(changesetSvc.NotifyExternalSubmitted)
		opts.GitMirrors.SetOnMirrorUpdated(func(ctx context.Context, account, slice string) {
			watch.NotifySlice(ctx, account, slice, "mirror.updated", "")
		})
	}
	if opts.AutomationEngine != nil {
		h.setAutomationEngine(opts.AutomationEngine)
	}
	if opts.Doorbell != nil {
		h.setDoorbell(opts.Doorbell)
	}
	if len(opts.CIRunners) > 0 {
		h.setCIRunners(opts.CIRunners)
	}
	return h
}

// Close shuts down stateful handler resources (speculative land queue,
// in-flight flake retry evaluations, and background doorbell rings).
func (h *Handlers) Close(ctx context.Context) error {
	if h == nil {
		return nil
	}
	var err error
	if h.LandQueue != nil {
		err = h.LandQueue.Close(ctx)
	}
	if h.Check != nil {
		h.Check.WaitFlakeRetries()
	}
	if h.Runner != nil {
		h.Runner.WaitDoorbellRings(ctx)
	}
	return err
}

func (h *Handlers) resolveGate(override *activity.Gate) *activity.Gate {
	if override != nil {
		return override
	}
	if h != nil && h.gate != nil {
		return h.gate
	}
	return activity.Default
}

// NewBlameWarmer constructs a standalone blame warmer worker for these handlers.
func (h *Handlers) NewBlameWarmer(gate *activity.Gate) *blame.Warmer {
	if h == nil || h.Repository == nil {
		return nil
	}
	w := h.Repository.NewBlameWarmer(h.resolveGate(gate))
	if w != nil {
		w.Coordinator = h.leases
		w.Owner = h.nodeID
	}
	return w
}

// CheckDispatchSweeper runs periodic CI check dispatch sweeps and recovery.
type CheckDispatchSweeper struct {
	runner *RunnerService
	gate   *activity.Gate
}

// NewCheckDispatchSweeper constructs a standalone check dispatch sweep worker.
func (h *Handlers) NewCheckDispatchSweeper(gate *activity.Gate) *CheckDispatchSweeper {
	if h == nil || h.Runner == nil {
		return nil
	}
	return &CheckDispatchSweeper{runner: h.Runner, gate: h.resolveGate(gate)}
}

// Run executes the check dispatch sweep loop until ctx is canceled.
func (w *CheckDispatchSweeper) Run(ctx context.Context) {
	if w == nil || w.runner == nil {
		return
	}
	w.runner.runCheckDispatchSweepWithGate(ctx, w.gate)
}

// GitBlobBackfillWorker backfills Git blob IDs for previously uploaded blobs.
type GitBlobBackfillWorker struct {
	blob *BlobService
	gate *activity.Gate
}

// NewGitBlobBackfillWorker constructs a standalone Git blob ID backfill worker.
func (h *Handlers) NewGitBlobBackfillWorker(gate *activity.Gate) *GitBlobBackfillWorker {
	if h == nil || h.Blob == nil {
		return nil
	}
	return &GitBlobBackfillWorker{blob: h.Blob, gate: h.resolveGate(gate)}
}

// Run executes the Git blob ID backfill loop until ctx is canceled.
func (w *GitBlobBackfillWorker) Run(ctx context.Context) {
	if w == nil || w.blob == nil {
		return
	}
	w.blob.runGitBlobBackfillWithGate(ctx, w.gate)
}

// Workers returns the enabled background worker loops for these handlers.
func (h *Handlers) Workers(opts WorkerOptions) []WorkerFunc {
	if h == nil {
		return nil
	}
	gate := h.resolveGate(opts.Gate)
	var workers []WorkerFunc
	if h.Runner != nil && h.Runner.bus != nil {
		workers = append(workers, h.Runner.runClusterBus)
	}
	if sweeper := h.NewCheckDispatchSweeper(gate); sweeper != nil {
		workers = append(workers, sweeper.Run)
	}
	if !opts.DisableBlameWarmer {
		if warmer := h.NewBlameWarmer(gate); warmer != nil {
			workers = append(workers, warmer.Run)
		}
	}
	if opts.GitBlobBackfill {
		if backfill := h.NewGitBlobBackfillWorker(gate); backfill != nil {
			workers = append(workers, backfill.Run)
		}
	}
	return workers
}

// NotifyCommitPublished wakes local event watch subscribers after commits
// publish asynchronously outside request handlers.
func (h *Handlers) NotifyCommitPublished() {
	if h != nil && h.watch != nil {
		h.watch.NotifyAll()
	}
}

// NotifyChangesetsReverted wakes local and cross-replica watch subscribers
// after async publish reverts one or more pending_publish changesets to draft.
func (h *Handlers) NotifyChangesetsReverted(ctx context.Context, changesetIDs []string) {
	if h == nil || h.watch == nil || len(changesetIDs) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, id := range changesetIDs {
		if id == "" {
			continue
		}
		h.watch.NotifyChangeset(ctx, id, "changeset.updated")
		if h.Changeset != nil && h.Changeset.Changesets != nil {
			if cs, err := h.Changeset.Changesets.Get(ctx, id); err == nil && cs != nil {
				h.Changeset.notifyChangesetSlice(ctx, cs, "changeset.updated", cs.GetId())
			}
		}
	}
}

// setAutomationEngine gives the automation services their engine, and the engine
// what runs check actions on CI daemons.
func (h *Handlers) setAutomationEngine(engine *automations.Engine) {
	h.Automation.Engine = engine
	h.AutomationRun.Engine = engine
	if engine != nil && h.Check != nil && h.Check.Checks != nil {
		engine.SetCheckStore(h.Check.Checks)
	}
	if engine != nil && h.watch != nil {
		engine.SetOnRunChanged(func(ctx context.Context, run storage.AutomationRun) {
			h.watch.NotifyAutomationRun(ctx, run)
			notifyAutomationRunSlices(ctx, h.Automation.Slices, h.Automation.Changesets, h.watch, run)
		})
		engine.SetOnRunLogWithStream(func(ctx context.Context, runID string, seq int64, stream, chunk string) {
			h.watch.NotifyRunLogWithSource(ctx, runID, notification.RunLogSignal{
				SourceRunID: runID,
				SourceKind:  "automation",
				Offset:      seq,
				Stream:      stream,
				Chunk:       chunk,
			})
		})
	}
	if engine != nil {
		engine.AddOnRunFinalized(func(ctx context.Context, finished storage.AutomationRun) {
			CleanupAutomationAgentRunWithWatch(ctx, h.Automation.Auth, h.AutomationRun.Issues, h.Automation.Slices, h.watch, finished)
		})
		if h.Notification != nil && h.Notification.Notifications != nil {
			notifDeps := notification.AutomationNotificationDeps{
				Auth:          h.Automation.Auth,
				Slices:        h.Automation.Slices,
				Automations:   h.Automation.Automations,
				Notifications: h.Notification.Notifications,
			}
			engine.AddOnRunFinalized(func(ctx context.Context, finished storage.AutomationRun) {
				notification.NotifyAutomationRunFinished(ctx, notifDeps, finished)
			})
		}
		if h.Runner != nil && h.Runner.hub != nil {
			runner := h.Runner
			engine.SetRunnerNotifier(
				runner.NotifyRunnerJobReady,
				runner.NotifyCancelAutomationRun,
			)
		}
	}
	if h.Changeset != nil && h.Changeset.dispatcher != nil {
		engine.SetCheckLauncher(h.Changeset.dispatcher)
		h.Changeset.dispatcher.Engine = engine
		if engine != nil {
			h.Changeset.dispatcher.onCheckRerun = engine.ReopenForCheckRerun
		} else {
			h.Changeset.dispatcher.onCheckRerun = nil
		}
	}
	if engine != nil && engine.TemplateLookup() == nil {
		engine.SetTemplateLookup(&sliceTemplateLookup{
			Repository: h.Automation.Repository,
			Slices:     h.Automation.Slices,
			Auth:       h.Automation.Auth,
		})
	}
}

func captureAnalytics(ctx context.Context, tracker analytics.Client, eventName string, props map[string]any) {
	if tracker == nil {
		return
	}
	subjectID, ok := authctx.SubjectID(ctx)
	if !ok || subjectID == "" {
		return
	}
	if info, ok := clientversion.FromContext(ctx); ok {
		enriched := make(map[string]any, len(props)+4)
		for k, v := range props {
			enriched[k] = v
		}
		if info.Client != "" {
			enriched[analytics.PropClientName] = info.Client
		}
		if info.Version != "" {
			enriched[analytics.PropClientVersion] = info.Version
		}
		if info.OS != "" {
			enriched[analytics.PropClientOS] = info.OS
		}
		if info.Arch != "" {
			enriched[analytics.PropClientArch] = info.Arch
		}
		props = enriched
	}
	tracker.Capture(ctx, analytics.Event{
		Name:       eventName,
		DistinctID: subjectID,
		Props:      props,
	})
}
