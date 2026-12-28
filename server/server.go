package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/server/gitcompat"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/analytics"
	"gitslice.io/gitslice/server/internal/auth/clerk"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/bgloop"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/commitgraph"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/internal/indexworker"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/internal/qos"
	"gitslice.io/gitslice/server/internal/ratelimit"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	// Registers gzip and zstd, so clients can compress batch calls (ReadFiles,
	// UploadBlobs, ImportGitCommitBatch) and their responses.
	_ "gitslice.io/gitslice/contracts/grpccomp"
	// Registers the built-in SQL storage backend drivers (PostgreSQL, MySQL, TiDB).
	_ "gitslice.io/gitslice/server/postgres"
	_ "google.golang.org/grpc/encoding/gzip"
)

// App owns the fully wired server runtime: infrastructure, domain services,
// background workers, and network listeners/servers.
type App struct {
	cfg            Config
	nodeID         string
	infra          *infra
	tracker        analytics.Client
	gate           *activity.Gate
	limiters       *serverLimiters
	qosCtrl        *qos.Controller
	commitGraph    *commitgraph.IdDag
	commitHydrator *commitgraph.Hydrator
	derivedMgr     *derived.Manager
	searchSvc      *searchshard.Service
	draining       atomic.Bool

	readyMu       sync.Mutex
	lastReadyOKAt time.Time

	dispatcher        *events.Dispatcher
	automationEngine  *automations.Engine
	projectorRunner   *projector.Runner
	indexWorker       *indexworker.Worker
	pubRunner         *bgloop.Runner
	bus               clusterbus.Bus
	busCloser         io.Closer
	commitPublishedCh chan string
	handlers          *service.Handlers

	grpcServer     *grpc.Server
	healthServer   *health.Server
	combinedServer *http.Server
	combinedLis    net.Listener
	gatewayServer  *http.Server
	gatewayLis     net.Listener
	gitHTTPServer  *http.Server
	gitHTTPLis     net.Listener

	workers      workerGroup
	workerCancel context.CancelFunc
	shutdownOnce sync.Once
	closeOnce    sync.Once
}

// Run initializes the server runtime from cfg, starts background workers, and
// serves gRPC, HTTP/Connect, and Git smart HTTP traffic until ctx is cancelled
// or a listener fails.
func Run(ctx context.Context, cfg Config) error {
	app, err := buildApp(ctx, cfg)
	if err != nil {
		return err
	}
	defer app.Close()

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	app.workerCancel = cancelWorkers
	app.StartWorkers(workerCtx)

	return app.Serve(ctx)
}

func buildApp(ctx context.Context, cfg Config) (*App, error) {
	cfg.ApplyDefaults()
	inf, err := openInfra(ctx, cfg)
	if err != nil {
		return nil, err
	}
	nodeID := cfg.Cluster.NodeID
	if nodeID == "" {
		nodeID = clusterbus.NewNodeID()
	}
	gate := activity.NewIdle(activity.IdleAfter)
	if cfg.Cluster.DisableIdleSleep {
		gate = activity.NewAlwaysAwake()
	}
	app := &App{
		cfg:    cfg,
		nodeID: nodeID,
		infra:  inf,
		// Start background database loops idle until real user traffic arrives,
		// so a cold-booted instance poked only by health checks or metrics
		// scrapes lets Neon stay scaled to zero. Always-on HA deployments set
		// GITSLICE_IDLE_SLEEP=0 to use an always-awake gate.
		gate: gate,
	}
	ok := false
	defer func() {
		if !ok {
			app.Close()
		}
	}()

	tracker, err := analytics.New(cfg.Integrations.PostHogAPIKey, cfg.Integrations.PostHogHost, cfg.Integrations.PostHogEnvironment)
	if err != nil {
		slog.Warn("failed to initialize analytics; using no-op client", "error", err)
		tracker, err = analytics.New("", "", "")
		if err != nil {
			slog.Warn("failed to initialize no-op analytics client", "error", err)
		}
	}
	app.tracker = tracker

	db := inf.db
	objectStore := inf.objectStore

	resolvePrincipal, oidcProvider, err := newPrincipalResolverWithOIDC(db.Auth(), cfg)
	if err != nil {
		return nil, err
	}
	resolvePrincipal = cachedPrincipalResolver(resolvePrincipal, time.Now)

	if cfg.Storage.RunMigrations {
		if err := db.Migrate(ctx); err != nil {
			return nil, err
		}
	}

	// Wrap RepositoryStore with the in-memory segmented changelog (IdDag) so
	// ancestry, commit-log pagination, and merge-base queries serve from RAM
	// with transparent storage fallback. Hydration runs asynchronously in
	// StartWorkers (never blocking startup or the publish loop).
	graph := commitgraph.New()
	commitRepo := commitgraph.WrapRepository(db.Repository(), graph)
	app.commitGraph = graph
	app.commitHydrator = commitgraph.NewHydrator(commitRepo, storage.DefaultTargetRef, app.gate)
	app.commitHydrator.SetHydrateAllRefs(true)

	// Build the event dispatcher and wrapped stores before constructing
	// consumers (automationEngine, gitMirrors), then attach consumers before
	// StartWorkers launches any goroutine.
	dispatcher := events.NewDispatcher(events.Stores{
		Events:       db.Events(),
		DomainEvents: db.DomainEvents(),
		Slices:       db.Slices(),
		Changesets:   db.Changesets(),
		Checks:       db.Checks(),
		Issues:       db.Issues(),
		Auth:         db.Auth(),
	}, events.Options{
		WebBaseURL:  cfg.webBaseURL(),
		Gate:        app.gate,
		Coordinator: db.Coordinator(),
		Owner:       nodeID,
	})
	stores := service.Stores{
		Auth:          db.Auth(),
		Blobs:         db.Blobs(),
		Changesets:    events.WrapChangesets(db.Changesets(), dispatcher),
		Repository:    commitRepo,
		Slices:        events.WrapSlices(db.Slices(), dispatcher),
		Agents:        db.Agents(),
		Checks:        events.WrapChecks(db.Checks(), dispatcher),
		Issues:        events.WrapIssues(db.Issues(), dispatcher),
		Caches:        db.Caches(),
		Releases:      db.Releases(),
		CodeIntel:     db.CodeIntel(),
		Notifications: db.Notifications(),
		DomainEvents:  db.DomainEvents(),
		Blames:        db.Blames(),
		Automations:   db.Automations(),
		Projectors:    db.Projectors(),
	}
	automationEngine := automations.NewEngine(automations.Stores{
		Auth:        db.Auth(),
		Automations: db.Automations(),
		Changesets:  db.Changesets(),
		Slices:      db.Slices(),
		Repository:  commitRepo,
		Checks:      stores.Checks,
		Issues:      db.Issues(),
		Projectors:  db.Projectors(),
	}, automations.Options{
		Tree:                         service.TreeFiles{Repository: commitRepo, Objects: objectStore},
		DispatchURL:                  cfg.Integrations.AutomationDispatchURL,
		CallbackBaseURL:              cfg.Integrations.CallbackBaseURL,
		DispatchSecret:               cfg.Integrations.AutomationDispatchSecret,
		TokenKey:                     cfg.automationTokenKey(),
		AllowPrivateTargets:          cfg.Network.OutboundAllowPrivateTargets,
		OutboundPolicy:               cfg.outboundPolicy(),
		SliceWorkflowBindingsEnabled: &cfg.Integrations.EnableSliceWorkflowBindings,
		EmitEvent: func(evCtx context.Context, ev storage.Event) error {
			recCtx, cancel := context.WithTimeout(context.WithoutCancel(evCtx), 5*time.Second)
			_, err := db.Events().AppendEvent(recCtx, ev)
			cancel()
			if err != nil {
				slog.WarnContext(evCtx, "record automation event", "event", ev.Kind, "error", err)
				return err
			}
			dispatcher.Nudge()
			return nil
		},
		NudgeDispatcher: dispatcher.Nudge,
	})
	app.automationEngine = automationEngine
	// Slice Git mirrors (design/35_git_mirrors.md): the dispatcher's drains
	// queue and claim pushes; the projector (below) does them.
	gitMirrors := &gitmirror.Runner{
		Mirrors:             db.GitMirrors(),
		Slices:              db.Slices(),
		Changesets:          stores.Changesets,
		Checks:              db.Checks(),
		Events:              db.Events(),
		Auth:                db.Auth(),
		AllowPrivateTargets: cfg.Network.OutboundAllowPrivateTargets,
		OutboundPolicy:      cfg.outboundPolicy(),
		Nudge:               dispatcher.Nudge,
	}
	dispatcher.SetConsumers(automationEngine, gitMirrors)
	sliceManifestProjector := &service.SliceManifestProjector{
		Auth:         db.Auth(),
		Repository:   commitRepo,
		Slices:       db.Slices(),
		Objects:      objectStore,
		Mirrors:      db.GitMirrors(),
		MirrorRunner: gitMirrors,
	}
	projectorRunner := projector.NewRunner(projector.Config{
		Repo:        commitRepo,
		Checkpoints: db.Projectors(),
		Coordinator: db.Coordinator(),
		Owner:       nodeID,
		Gate:        app.gate,
	})
	projectorRunner.Register(sliceManifestProjector)
	projectorRunner.Register(automationEngine.NewTriggerProjector())
	app.projectorRunner = projectorRunner
	dispatcher.SetProjectRef(func(ctx context.Context, ref string) error {
		_, err := projectorRunner.RunRefIncremental(ctx, ref)
		return err
	})
	app.dispatcher = dispatcher

	// Build the versioned derived data manager (fsnodes + skeleton_manifests)
	// backed by ObjectStore, commitRepo, and the shared treestore.Store, wired
	// into both indexworker (async background derivation) and RepositoryService
	// (on-demand read helpers).
	derivedMgr, err := derived.NewDefaultManager(derived.Config{
		Objects:       objectStore,
		Commits:       commitRepo,
		Trees:         inf.treeStore,
		MaxCacheBytes: cfg.Storage.DerivedCacheBytes,
	})
	if err != nil {
		return nil, err
	}
	app.derivedMgr = derivedMgr

	// Build the stateless range-read searchshard service (design/42) backed
	// solely by ObjectStore, commitRepo, and the shared treestore.Store, wired
	// into both indexworker (async incremental shard compaction) and hosted MCP
	// search handlers.
	var searchSvc *searchshard.Service
	if !cfg.Workers.DisableSearchShard {
		searchSvc, err = searchshard.NewService(searchshard.ServiceConfig{
			Objects:        objectStore,
			PointerObjects: inf.rawObjectStore,
			BulkObjects:    inf.uncachedObjectStore,
			Commits:        commitRepo,
			Trees:          inf.treeStore,
			BuildOptions: searchshard.BuildOptions{
				TargetShardBytes: cfg.Workers.SearchShardTargetBytes,
				MaxFilesPerShard: 8192,
			},
			ReaderOptions: searchshard.ReaderOptions{
				TOCCacheSize: cfg.Workers.SearchShardTOCCacheSize,
			},
			MaxAutoIndexFiles: cfg.Workers.SearchShardMaxAutoFiles,
			Leases:            db.Coordinator(),
			NodeID:            nodeID,
		})
		if err != nil {
			return nil, err
		}
		app.searchSvc = searchSvc
	}

	var bus clusterbus.Bus
	if cfg.clusterBusEnabled() {
		if cfg.usesRedisClusterBus() {
			redisBus, err := clusterbus.NewRedis(cfg.Cluster.BusRedisURL, clusterbus.RedisOptions{
				Channel: cfg.Cluster.BusChannel,
				Origin:  nodeID,
			})
			if err != nil {
				return nil, err
			}
			bus = redisBus
			app.busCloser = redisBus
		} else if provider, ok := db.(storage.ClusterBusProvider); ok {
			dbBus, err := provider.NewClusterBus(cfg.clusterBusDatabaseURL(), cfg.Cluster.BusChannel, nodeID)
			if err != nil {
				return nil, err
			}
			bus = dbBus
		} else if cfg.clusterBusRequired() {
			return nil, fmt.Errorf("database driver %q does not support a native cluster bus; set GITSLICE_CLUSTER_BUS=redis or GITSLICE_CLUSTER_BUS=none", db.Driver())
		} else {
			slog.Info("database driver does not provide a native cluster bus; continuing with storage polling", "driver", db.Driver())
		}
	}
	app.bus = bus
	if bus != nil {
		app.commitPublishedCh = make(chan string, 16)
	}

	app.initIndexAndPublishWorkers(cfg, db, dispatcher, derivedMgr, searchSvc)

	dbell, err := doorbell.New(cfg.Integrations.DoorbellURL, cfg.Integrations.DoorbellSecret)
	if err != nil {
		return nil, err
	}
	var clerkUsers service.ClerkUserDirectory
	if users := clerk.NewUserClient(cfg.Auth.Clerk.SecretKey); users != nil {
		clerkUsers = users
	}
	notifyLocalCommitPublished := func(targetRef string) {
		app.commitHydrator.Nudge()
		if app.handlers != nil {
			app.handlers.NotifyCommitPublished()
		}
		if app.commitPublishedCh != nil {
			select {
			case app.commitPublishedCh <- targetRef:
			default:
			}
		}
	}
	handlers := service.New(stores, objectStore, tracker, service.Options{
		AutomationEngine:   automationEngine,
		Doorbell:           dbell,
		CIRunners:          cfg.Integrations.CIRunnerDaemons,
		OperatorSubjects:   cfg.Auth.OperatorSubjects,
		GitMirrors:         gitMirrors,
		AgentSignupEnabled: cfg.Auth.AgentSignupEnabled,
		ClerkUsers:         clerkUsers,
		ActivityGate:       app.gate,
		ClusterBus:         bus,
		LeaseCoordinator:   db.Coordinator(),
		NodeID:             nodeID,
		LandQueue: service.LandQueueConfig{
			Store:       db.LandQueue(),
			Coordinator: db.Coordinator(),
			NodeID:      nodeID,
		},
		OnCommitPublished: func(string) {
			app.commitHydrator.Nudge()
		},
		OnLocalCommitPublished: notifyLocalCommitPublished,
		Derived:                derivedMgr,
		SearchIndex:            searchSvc,
	})
	app.handlers = handlers
	if notifier, ok := db.Changesets().(storage.PublishRevertedNotifier); ok {
		notifier.SetPublishRevertedListener(func(changesetIDs []string) {
			handlers.NotifyChangesetsReverted(context.Background(), changesetIDs)
		})
	}
	if app.indexWorker != nil && handlers.CodeIntel != nil {
		app.indexWorker.SetCodeIntelFastForwarder(codeIntelFastForwardAdapter{svc: handlers.CodeIntel})
	}

	projector, err := gitcompat.NewProjector(gitcompat.ProjectorStores{
		Auth:       db.Auth(),
		Repository: commitRepo,
		Slices:     db.Slices(),
		Blobs:      db.Blobs(),
	}, objectStore, cfg.gitCacheRoot())
	if err != nil {
		return nil, err
	}
	projector.SetLeaseCoordinator(db.Coordinator(), nodeID)
	if cfg.Storage.GitCacheMaxBytes > 0 {
		projector.SetMaxCacheBytes(cfg.Storage.GitCacheMaxBytes)
	}
	gitcompatHandler := gitcompat.NewHandlerWithPrincipal(gitcompat.PrincipalResolver(resolvePrincipal), projector, handlers.Blob, handlers.Changeset)
	// Covers (internal/gitcompat/cover.go) are built in a request the server
	// sends itself, at its own URL; without one they are built in-process.
	if key := cfg.internalKey(); key != nil {
		gitcompatHandler.SetInternalKey(key)
		if cfg.Network.SelfURL != "" {
			projector.SetCompactRequester(gitcompat.SelfCompactRequester(cfg.Network.SelfURL, key))
		}
	}
	var mirrorRequest func(account, slice string)
	if key := cfg.internalKey(); key != nil && cfg.Network.SelfURL != "" {
		// Mirror pushes, like covers, run in a request to the server itself,
		// where Cloud Run gives them CPU. Release the mirror's lease if the
		// HTTP dispatch fails so it retries instead of wedging for 30m.
		mirrorRequest = gitcompat.SelfMirrorRequesterWithFailure(cfg.Network.SelfURL, key, func(account, slice string) {
			gitMirrors.ReleaseLeaseByRef(context.Background(), account, slice)
		})
	}
	// Wire mirror pusher, follower puller, and webhook handler BEFORE any worker
	// starts so dispatcher never observes a nil handler.
	gitMirrors.SetPusher(service.GitMirrorPusher(projector.PushMirror), mirrorRequest)
	gitMirrors.ReconcilePush = projector.ReconcileMirror
	gitMirrors.SetPuller((&service.GitMirrorPuller{
		Auth:                db.Auth(),
		Slices:              db.Slices(),
		Repository:          db.Repository(),
		Blobs:               db.Blobs(),
		Changesets:          stores.Changesets,
		ObjectStore:         objectStore,
		CacheRoot:           cfg.gitCacheRoot(),
		OutboundPolicy:      cfg.outboundPolicy(),
		AllowPrivateTargets: cfg.Network.OutboundAllowPrivateTargets,
		OnCommitPublished:   notifyLocalCommitPublished,
	}).Pull)
	gitMirrors.SetChangesetPusher(service.GitMirrorChangesetPusher(projector.PushChangesetMirror, projector.DeleteChangesetMirrorRef))
	gitcompatHandler.SetMirrorRunner(gitMirrors.Run)
	gitcompatHandler.SetGitHubWebhookHandler(gitMirrors.HandleGitHubWebhook)

	var rateFactory limiterFactory
	if cfg.usesDatabaseRateLimit() {
		rateFactory = func(prefix string, rps float64, burst int, ttl time.Duration) ratelimit.QuotaLimiter {
			return db.NewRateLimiter(prefix, rps, burst, ttl)
		}
	}
	limiters := newServerLimitersWithFactory(cfg, rateFactory)
	app.limiters = limiters
	qosCtrl := newServerQoSController(cfg, limiters)
	app.qosCtrl = qosCtrl
	app.grpcServer, app.healthServer = newPrincipalGRPCServerWithOpts(resolvePrincipal, handlers, limiters, grpcServerOpts{
		qosCtrl:      qosCtrl,
		clientPolicy: cfg.ClientPolicy,
		analytics:    tracker,
	})
	apiHandler := newPrincipalConnectHandler(resolvePrincipal, handlers, limiters, cfg.webBaseURL(), qosCtrl)
	gitHandler := limiters.httpIPMiddleware()(qosCtrl.HTTPMiddleware()(gitcompatHandler))
	var oidcHandler http.Handler
	if oidcProvider != nil {
		oidcHandler = newOIDCHTTPHandler(oidcProvider, db.Auth(), cfg)
	}
	gatewayMux := newHTTPHandlerWithOpts(apiHandler, gitHandler, cfg.Network.HTTPAllowedOrigin, cfg, true, limiters, httpHandlerOpts{
		readiness:   app.checkReady,
		oidcHandler: oidcHandler,
	})
	edgeReadHandler := NewEdgeReadHandler(EdgeReadHandlerConfig{
		ResolvePrincipal: resolvePrincipal,
		Auth:             db.Auth(),
		Blobs:            db.Blobs(),
		Repository:       commitRepo,
		Slices:           db.Slices(),
		ObjectStore:      objectStore,
		RawObjectStore:   inf.rawObjectStore,
		PackedObjects:    db.PackedObjects(),
		TokenKey:         service.DeriveEdgeTokenKey(cfg.Storage.SecretsKey),
	})
	gatewayMux = mountEdgeReadRoutes(gatewayMux, limiters.httpIPMiddleware()(qosCtrl.HTTPMiddleware()(withCORS(edgeReadHandler, cfg.Network.HTTPAllowedOrigin))))

	if err := app.initListeners(gatewayMux, gitHandler); err != nil {
		return nil, err
	}

	ok = true
	return app, nil
}
