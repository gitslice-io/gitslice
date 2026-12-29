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
	"gitslice.io/gitslice/server/internal/blame"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
)

// ObjectStore is the content-addressed blob and tree storage interface used by
// service handlers.
type ObjectStore = objectstore.Store

// Options configures optional server integrations and runtime dependencies for
// service handlers.
type Options struct {
	WorkflowEngine         *WorkflowEngine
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
}

// WorkerFunc is a blocking background loop that exits when ctx is canceled.
type WorkerFunc func(ctx context.Context)

// WorkerOptions controls which background workers Handlers.Workers returns.
type WorkerOptions struct {
	DisableBlameWarmer bool
	GitBlobBackfill    bool
	Gate               *activity.Gate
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
	Check        *CheckService
	Secret       *SecretService
	Issue        *IssueService
	Cache        *CacheService
	Release      *ReleaseService
	CodeIntel    *CodeIntelService
	Notification *NotificationService
	Workflow     *WorkflowService
	WorkflowRun  *WorkflowRunService
	LandQueue    *ServiceLandQueue

	gate   *activity.Gate
	leases storage.LeaseCoordinator
	nodeID string
	watch  *notification.WatchHub
}

// Stores supplies the metadata persistence backends required by [New].
type Stores struct {
	Auth          storage.AuthStore
	Blobs         storage.BlobStore
	Changesets    storage.ChangesetStore
	Repository    storage.RepositoryStore
	Slices        storage.SliceStore
	Runners       storage.RunnerStore
	Workflows     storage.WorkflowV2Store
	Issues        storage.IssueStore
	Caches        storage.CacheStore
	Releases      storage.ReleaseStore
	CodeIntel     storage.CodeIntelStore
	Notifications storage.NotificationStore
	DomainEvents  storage.DomainEventStore
	Blames        storage.BlameStore
	Projectors    storage.ProjectorStore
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
	watch := notification.NewWatchHubWithEvents(opts.ClusterBus, stores.DomainEvents)
	stores.Workflows = notification.WrapWorkflowStore(stores.Workflows, watch)
	stores.Notifications = notification.WrapNotificationStore(stores.Notifications, watch)
	stores.Changesets = notification.WrapChangesetStore(stores.Changesets, watch)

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
		Runners:         stores.Runners,
		Workflows:       stores.Workflows,
		Issues:          stores.Issues,
		Notifications:   stores.Notifications,
		ObjectStore:     objectStore,
		Analytics:       analyticsClient,
		validator:       validator,
		blobService:     blobService,
		gitMirrorRunner: opts.GitMirrors,
		watch:           watch,
		Leases:          opts.LeaseCoordinator,
		NodeID:          opts.NodeID,
		engine:          opts.WorkflowEngine,
	}
	changesetSvc := &ChangesetService{changesetCore: csCore}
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
	checkSvc := &CheckService{
		Auth:          stores.Auth,
		Changesets:    stores.Changesets,
		Slices:        stores.Slices,
		Repository:    stores.Repository,
		Workflows:     stores.Workflows,
		Notifications: stores.Notifications,
		Runners:       stores.Runners,
		Objects:       objectStore,
		Engine:        opts.WorkflowEngine,
		watch:         watch,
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
	workflowSvc := &WorkflowService{
		Auth:       stores.Auth,
		Runners:    stores.Runners,
		Changesets: stores.Changesets,
		Slices:     stores.Slices,
		Repository: stores.Repository,
		Workflows:  stores.Workflows,
		Projectors: stores.Projectors,
		Engine:     opts.WorkflowEngine,
		Tree:       TreeFiles{Repository: stores.Repository, Objects: objectStore},
	}
	runnerSvc := &RunnerService{
		Auth:              stores.Auth,
		Slices:            stores.Slices,
		Runners:           stores.Runners,
		Changesets:        stores.Changesets,
		Repository:        stores.Repository,
		Workflows:         stores.Workflows,
		Notifications:     stores.Notifications,
		Releases:          stores.Releases,
		ObjectStore:       objectStore,
		hub:               hub,
		watch:             watch,
		changesets:        changesetSvc,
		workflowSvc:       workflowSvc,
		engine:            opts.WorkflowEngine,
		gate:              opts.ActivityGate,
		bus:               opts.ClusterBus,
		leases:            opts.LeaseCoordinator,
		nodeID:            opts.NodeID,
		onCommitPublished: opts.OnCommitPublished,
	}
	workflowRunSvc := &WorkflowRunService{
		Auth:             stores.Auth,
		Runners:          stores.Runners,
		Changesets:       stores.Changesets,
		Blobs:            stores.Blobs,
		Slices:           stores.Slices,
		Issues:           stores.Issues,
		Repository:       stores.Repository,
		Workflows:        stores.Workflows,
		Tree:             TreeFiles{Repository: stores.Repository, Objects: objectStore},
		ChangesetService: changesetSvc,
		CodeIntel:        codeIntelSvc,
		Engine:           opts.WorkflowEngine,
		watch:            watch,
		latestCLIVersion: runnerSvc.LatestCLIVersion,
	}
	runnerSvc.workflowRunSvc = workflowRunSvc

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
			Runners:         stores.Runners,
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
		Check:     checkSvc,
		Secret:    &SecretService{Auth: stores.Auth, Slices: stores.Slices},
		Issue: &IssueService{
			Auth:         stores.Auth,
			Slices:       stores.Slices,
			Runners:      stores.Runners,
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
			Runners:           stores.Runners,
			Releases:          stores.Releases,
			ObjectStore:       objectStore,
			OnCLIReleaseReady: runnerSvc.NotifyCLIReleaseReady,
			OnSliceEvent:      watch.NotifySlice,
		},
		CodeIntel: codeIntelSvc,
		Notification: &NotificationService{
			Auth:                        stores.Auth,
			Changesets:                  stores.Changesets,
			Slices:                      stores.Slices,
			Workflows:                   stores.Workflows,
			Notifications:               stores.Notifications,
			Runners:                     stores.Runners,
			DomainEvents:                stores.DomainEvents,
			ActionItems:                 authSvc,
			AuthorizeWorkflowFolderRead: workflowSvc.ensureFolderRunReadAccess,
			ListAccountRunners:          runnerSvc.listAuthorizedAccountRunners,
			WorkflowRunProto: func(_ context.Context, r storage.WorkflowRunRecord) *corev1.WorkflowRun {
				return workflowRunRecordToProto(r, nil, nil, nil)
			},
			Watch: watch,
		},
		Workflow:    workflowSvc,
		WorkflowRun: workflowRunSvc,
		LandQueue:   landQueue,
		gate:        opts.ActivityGate,
		leases:      opts.LeaseCoordinator,
		nodeID:      opts.NodeID,
		watch:       watch,
	}
	if opts.GitMirrors != nil {
		h.Notification.Mirrors = opts.GitMirrors.Mirrors
		opts.GitMirrors.SetOnPushAlertChanged(h.Slice.notifyMirrorInbox)
		opts.GitMirrors.SetOnChangesetSubmitted(changesetSvc.NotifyExternalSubmitted)
		opts.GitMirrors.SetOnMirrorUpdated(func(ctx context.Context, account, slice string) {
			watch.NotifySlice(ctx, account, slice, "mirror.updated", "")
		})
	}
	if opts.WorkflowEngine != nil {
		opts.WorkflowEngine.SetRunnerService(runnerSvc)
		opts.WorkflowEngine.SetWatchHub(watch)
		opts.WorkflowEngine.SetCodeIntel(codeIntelSvc)
	}
	if opts.Doorbell != nil {
		h.setDoorbell(opts.Doorbell)
	}
	if len(opts.CIRunners) > 0 {
		h.setCIRunners(opts.CIRunners)
	}
	return h
}

// Close shuts down stateful handler resources.
func (h *Handlers) Close(ctx context.Context) error {
	if h == nil {
		return nil
	}
	var err error
	if h.LandQueue != nil {
		err = h.LandQueue.Close(ctx)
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

// NewBlameWarmer constructs a standalone blame warmer worker.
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

// NotifyCommitPublished wakes local event watch subscribers after commits publish.
func (h *Handlers) NotifyCommitPublished() {
	if h != nil && h.watch != nil {
		h.watch.NotifyAll()
	}
}

// NotifyChangesetsReverted wakes watch subscribers after async publish reverts changesets.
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
