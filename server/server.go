package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/core/objectstore/cache"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/objectstore/latency"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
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
	"gitslice.io/gitslice/server/internal/objectstore/r2"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/internal/qos"
	"gitslice.io/gitslice/server/internal/ratelimit"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/internal/secretbox"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	// Registers gzip and zstd, so clients can compress batch calls (ReadFiles,
	// UploadBlobs, ImportGitCommitBatch) and their responses.
	_ "gitslice.io/gitslice/contracts/grpccomp"
	// Registers the built-in SQL storage backend drivers (PostgreSQL, MySQL, TiDB).
	_ "gitslice.io/gitslice/server/postgres"
	_ "google.golang.org/grpc/encoding/gzip"
)

// HTTP server deadlines. The Connect HTTP API carries small, fast requests, so
// all four deadlines are bounded. The Git smart-HTTP server can stream large,
// slow clone/fetch/push bodies, so only the header-read and idle deadlines are
// set (a body read/write deadline would abort legitimate large transfers).
const (
	gatewayReadHeaderTimeout = 10 * time.Second
	gatewayReadTimeout       = 30 * time.Second
	gatewayWriteTimeout      = 60 * time.Second
	gatewayIdleTimeout       = 120 * time.Second

	// serverShutdownTimeout bounds how long graceful HTTP drain waits before the
	// gRPC server is force-stopped; long-lived daemon Connect streams never go
	// idle on their own.
	serverShutdownTimeout = 5 * time.Second

	gitReadHeaderTimeout = 10 * time.Second
	gitIdleTimeout       = 120 * time.Second
)

type infra struct {
	db                  storage.Backend
	rawObjectStore      service.ObjectStore
	uncachedObjectStore service.ObjectStore
	objectStore         service.ObjectStore
	treeStore           *treestore.Store
	secrets             *secretbox.Box
}

func openInfra(ctx context.Context, cfg Config) (*infra, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	secrets, err := cfg.secretsBox()
	if err != nil {
		return nil, err
	}
	if secrets == nil {
		slog.Warn("GITSLICE_SECRETS_KEY is unset; secret storage and signed self-requests are disabled (set GITSLICE_REQUIRE_SECRETS_KEY=1 in production)")
	}
	db, err := storage.OpenWithOptions(ctx, cfg.Storage.DatabaseDriver, cfg.Storage.DatabaseURL, storage.OpenOptions{
		ReadDatabaseURL:  cfg.Storage.ReadDatabaseURL,
		ReadMaxOpenConns: cfg.Storage.ReadMaxOpenConns,
		PerAccountRefs:   cfg.Storage.PerAccountRefs,
	})
	if err != nil {
		return nil, err
	}
	db.SetSecretsBox(secrets)
	rawObjectStore, err := newObjectStore(cfg)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	uncachedObjectStore := packed.NewWithOptions(rawObjectStore, db.PackedObjects(), packed.Options{
		LocCacheSize: cfg.Storage.PackedLocCacheSize,
	})
	objectStore := cache.New(uncachedObjectStore, cfg.Storage.ObjectCacheBytes, 4<<20)
	treeStore := treestore.NewWithOptions(objectStore, treestore.Options{
		TreeFormat:         treestore.TreeFormat(cfg.Storage.TreeFormat),
		MaxFlatLeafEntries: cfg.Storage.TreeMaxFlatEntries,
	})
	db.SetTreeStore(treeStore)
	if archiver, ok := db.(storage.LogArchiver); ok {
		archiver.SetLogObjectStore(objectStore)
	}
	return &infra{
		db:                  db,
		rawObjectStore:      rawObjectStore,
		uncachedObjectStore: uncachedObjectStore,
		objectStore:         objectStore,
		treeStore:           treeStore,
		secrets:             secrets,
	}, nil
}

func (i *infra) Close() error {
	if i == nil || i.db == nil {
		return nil
	}
	return i.db.Close()
}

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
	projectorRunner   *projector.Runner
	indexWorker       *indexworker.Worker
	pubRunner         *bgloop.Runner
	bus               clusterbus.Bus
	busCloser         io.Closer
	commitPublishedCh chan struct{}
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

	// Build the event dispatcher and wrapped stores before constructing
	// consumers (automationEngine, gitMirrors), then attach consumers before
	// StartWorkers launches any goroutine.
	dispatcher := events.NewDispatcher(events.Stores{
		Events:     db.Events(),
		Slices:     db.Slices(),
		Changesets: db.Changesets(),
		Checks:     db.Checks(),
		Issues:     db.Issues(),
		Auth:       db.Auth(),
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
		Decisions:     db.Decisions(),
		Caches:        db.Caches(),
		Releases:      db.Releases(),
		CodeIntel:     db.CodeIntel(),
		Notifications: db.Notifications(),
		AgentPause:    db.AgentPause(),
		Blames:        db.Blames(),
		Automations:   db.Automations(),
	}
	automationEngine := automations.NewEngine(automations.Stores{
		Auth:        db.Auth(),
		Automations: db.Automations(),
		Changesets:  db.Changesets(),
		Slices:      db.Slices(),
		Repository:  commitRepo,
		Checks:      stores.Checks,
		Issues:      db.Issues(),
		AgentPause:  db.AgentPause(),
	}, automations.Options{
		Tree:                service.TreeFiles{Repository: commitRepo, Objects: objectStore},
		DispatchURL:         cfg.Integrations.AutomationDispatchURL,
		CallbackBaseURL:     cfg.Integrations.CallbackBaseURL,
		DispatchSecret:      cfg.Integrations.AutomationDispatchSecret,
		TokenKey:            cfg.automationTokenKey(),
		AllowPrivateTargets: cfg.Network.OutboundAllowPrivateTargets,
		OutboundPolicy:      cfg.outboundPolicy(),
		EmitEvent: func(evCtx context.Context, ev storage.Event) {
			if _, err := db.Events().AppendEvent(context.WithoutCancel(evCtx), ev); err != nil {
				slog.WarnContext(evCtx, "record automation event", "event", ev.Kind, "error", err)
				return
			}
			dispatcher.Nudge()
		},
	})
	// Slice Git mirrors (design/35_git_mirrors.md): the dispatcher's drains
	// queue and claim pushes; the projector (below) does them.
	gitMirrors := &gitmirror.Runner{
		Mirrors:             db.GitMirrors(),
		Slices:              db.Slices(),
		Changesets:          db.Changesets(),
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
		Changesets:   db.Changesets(),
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
	dispatcher.SetSliceManifests(sliceManifestProjector)
	dispatcher.SetProjectRef(func(ctx context.Context, ref string) error {
		_, err := projectorRunner.RunRef(ctx, ref)
		return err
	})
	app.dispatcher = dispatcher

	// Build the versioned derived data manager (fsnodes + skeleton_manifests)
	// backed by ObjectStore, commitRepo, and the shared treestore.Store, wired
	// into both indexworker (async background derivation) and RepositoryService
	// (on-demand read helpers).
	derivedMgr, err := derived.NewDefaultManager(derived.Config{
		Objects: objectStore,
		Commits: commitRepo,
		Trees:   inf.treeStore,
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
		app.commitPublishedCh = make(chan struct{}, 1)
	}

	if !cfg.Workers.DisableIndexWorker {
		iw := indexworker.New(db.Changesets(), cfg.Workers.IndexBatchSize, cfg.Workers.IndexInterval, cfg.Workers.IndexBackoffMax)
		iw.SetGate(app.gate)
		iw.SetLeaseCoordinator(db.Coordinator(), nodeID)
		iw.SetDerivedManager(derivedMgr, derived.FsnodesName, derived.SkeletonManifestsName)
		if searchSvc != nil {
			iw.SetSearchIndexer(searchIndexerAdapter{svc: searchSvc})
		}
		app.indexWorker = iw
	}
	if !cfg.Workers.DisableAsyncPublisher {
		// A landed commit records changeset.submitted in its transaction.
		nudge := func() {
			if app.indexWorker != nil {
				app.indexWorker.Nudge()
			}
			if app.projectorRunner != nil {
				app.projectorRunner.Nudge()
			}
			dispatcher.Nudge()
			app.commitHydrator.Nudge()
			if app.handlers != nil {
				app.handlers.NotifyCommitPublished()
			}
			if app.commitPublishedCh != nil {
				select {
				case app.commitPublishedCh <- struct{}{}:
				default:
				}
			}
		}
		app.pubRunner = newLeasedPublisherRunner(
			db.Changesets(),
			cfg.Workers.PublishBatchSize,
			cfg.Workers.PublishInterval,
			cfg.Workers.PublishBackoffMax,
			nudge,
			app.gate,
			db.Coordinator(),
			nodeID,
			"",
		)
		db.Changesets().SetPendingPublishListener(app.pubRunner.Nudge)
	}

	dbell, err := doorbell.New(cfg.Integrations.DoorbellURL, cfg.Integrations.DoorbellSecret)
	if err != nil {
		return nil, err
	}
	var clerkUsers service.ClerkUserDirectory
	if users := clerk.NewUserClient(cfg.Auth.Clerk.SecretKey); users != nil {
		clerkUsers = users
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
		OnCommitPublished: func(string) {
			app.commitHydrator.Nudge()
		},
		Derived:     derivedMgr,
		SearchIndex: searchSvc,
	})
	app.handlers = handlers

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
		TokenKey:         service.DeriveEdgeTokenKey(cfg.Storage.SecretsKey),
	})
	gatewayMux = mountEdgeReadRoutes(gatewayMux, limiters.httpIPMiddleware()(qosCtrl.HTTPMiddleware()(withCORS(edgeReadHandler, cfg.Network.HTTPAllowedOrigin))))

	lis, err := net.Listen("tcp", cfg.Network.GRPCAddr)
	if err != nil {
		return nil, err
	}
	app.combinedLis = lis
	app.combinedServer = &http.Server{
		Handler:           newCombinedServerHandler(app.grpcServer, gatewayMux, app.gate),
		ReadHeaderTimeout: gatewayReadHeaderTimeout,
		IdleTimeout:       gatewayIdleTimeout,
	}

	if cfg.Network.HTTPAddr != "" {
		gatewayLis, err := net.Listen("tcp", cfg.Network.HTTPAddr)
		if err != nil {
			return nil, err
		}
		app.gatewayLis = gatewayLis
		app.gatewayServer = &http.Server{
			Handler:           app.gate.Middleware(gatewayMux),
			ReadHeaderTimeout: gatewayReadHeaderTimeout,
			ReadTimeout:       gatewayReadTimeout,
			WriteTimeout:      gatewayWriteTimeout,
			IdleTimeout:       gatewayIdleTimeout,
		}
	}
	if cfg.Network.GitHTTPAddr != "" {
		gitHTTPLis, err := net.Listen("tcp", cfg.Network.GitHTTPAddr)
		if err != nil {
			return nil, err
		}
		app.gitHTTPLis = gitHTTPLis
		app.gitHTTPServer = &http.Server{
			Handler: app.gate.Middleware(gitHandler),
			// Git clone/fetch/push transfers can be large and slow, so only the
			// header-read deadline (slowloris protection) and the idle-keepalive
			// deadline are bounded here; body read/write are left to the request
			// context and the body-size cap in the handler.
			ReadHeaderTimeout: gitReadHeaderTimeout,
			IdleTimeout:       gitIdleTimeout,
		}
	}

	ok = true
	return app, nil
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

func (a *App) runSliceManifestMigration(ctx context.Context) {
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

	// Run an initial drain on startup to clean up any pre-existing SQL log rows.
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
	defaultObjectGCInterval = 1 * time.Hour
	objectGCLeaseDuration   = 5 * time.Minute
)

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
		enabled:     parseObjectGCBoolEnv("GITSLICE_OBJECT_GC_ENABLED"),
		apply:       parseObjectGCBoolEnv("GITSLICE_OBJECT_GC_APPLY"),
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

func parseObjectGCBoolEnv(key string) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return false
	}
	v, err := strconv.ParseBool(raw)
	return err == nil && v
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
// collection over the configured object store when GITSLICE_OBJECT_GC_ENABLED=1.
// For safety, it runs in dry-run mode unless GITSLICE_OBJECT_GC_APPLY=1, and
// waits on the server's activity gate so idle deployments stay scaled to zero.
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
			runCtx, cancel := context.WithTimeout(leaseCtx, objectGCLeaseDuration-15*time.Second)
			defer cancel()
			stats, err := gcBackend.RunObjectGC(runCtx, a.infra.objectStore, a.buildObjectGCOptions(gcCfg, nil))
			if err != nil {
				if runCtx.Err() == nil {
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

// Serve runs the network servers until ctx is cancelled or a listener fails,
// then performs a graceful Shutdown before returning.
func (a *App) Serve(ctx context.Context) error {
	errCh := make(chan error, 3)
	go func() {
		slog.Info("gitslice server listening", "grpc_addr", a.combinedLis.Addr().String())
		errCh <- a.combinedServer.Serve(a.combinedLis)
	}()
	if a.gatewayServer != nil {
		go func() {
			slog.Info("gitslice http gateway listening", "http_addr", a.gatewayLis.Addr().String())
			errCh <- a.gatewayServer.Serve(a.gatewayLis)
		}()
	}
	if a.gitHTTPServer != nil {
		go func() {
			slog.Info("gitslice git http listening", "git_http_addr", a.gitHTTPLis.Addr().String())
			errCh <- a.gitHTTPServer.Serve(a.gitHTTPLis)
		}()
	}

	select {
	case <-ctx.Done():
		a.Shutdown()
		return ctx.Err()
	case err := <-errCh:
		a.Shutdown()
		if errors.Is(err, grpc.ErrServerStopped) || errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

var errServerDraining = errors.New("server is draining")

const (
	readyzPingTimeout = 2 * time.Second
	readyzCacheTTL    = time.Second
)

func (a *App) checkReady(ctx context.Context) error {
	if a.draining.Load() {
		return errServerDraining
	}
	if !a.cfg.Cluster.ReadyzCheckDB || a.infra == nil || a.infra.db == nil {
		return nil
	}
	a.readyMu.Lock()
	if !a.lastReadyOKAt.IsZero() && time.Since(a.lastReadyOKAt) < readyzCacheTTL {
		a.readyMu.Unlock()
		return nil
	}
	a.readyMu.Unlock()

	pingCtx, cancel := context.WithTimeout(ctx, readyzPingTimeout)
	defer cancel()
	if err := a.infra.db.PingContext(pingCtx); err != nil {
		slog.Warn("readiness db ping failed", "error", err)
		return err
	}
	a.readyMu.Lock()
	a.lastReadyOKAt = time.Now()
	a.readyMu.Unlock()
	return nil
}

// Shutdown drains HTTP/gRPC servers, cancels background workers, and waits for
// every worker goroutine to exit before returning.
func (a *App) Shutdown() {
	a.shutdownOnce.Do(func() {
		a.draining.Store(true)
		if a.healthServer != nil {
			a.healthServer.SetServingStatus("", healthv1.HealthCheckResponse_NOT_SERVING)
		}
		if delay := a.cfg.Cluster.ShutdownDrainDelay; delay > 0 {
			slog.Info("gitslice server draining before closing listeners", "delay", delay)
			time.Sleep(delay)
		}
		// Bound the HTTP drain: long-lived AgentService.Connect streams would
		// otherwise keep the combined server from ever going idle.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), a.cfg.shutdownTimeout())
		defer cancel()
		if a.combinedServer != nil {
			_ = a.combinedServer.Shutdown(shutdownCtx)
		}
		// gRPC is multiplexed over HTTP via grpcServer.ServeHTTP; that
		// serverHandlerTransport does not implement Drain(), so GracefulStop()
		// panics whenever a server stream is still open at shutdown (as the
		// daemon Connect stream always is). Stop() closes the handler
		// transports without draining, which is correct here because
		// combinedServer.Shutdown already drained in-flight HTTP/gRPC requests.
		if a.grpcServer != nil {
			a.grpcServer.Stop()
		}
		if a.gatewayServer != nil {
			_ = a.gatewayServer.Shutdown(shutdownCtx)
		}
		if a.gitHTTPServer != nil {
			_ = a.gitHTTPServer.Shutdown(shutdownCtx)
		}
		if a.handlers != nil {
			_ = a.handlers.Close(shutdownCtx)
		}
		if a.workerCancel != nil {
			a.workerCancel()
		}
		a.workers.Wait()
		if a.derivedMgr != nil {
			a.derivedMgr.Close()
		}
	})
}

// Close shuts down servers and workers, closes any unstarted listeners, flushes
// analytics, and closes the database pool.
func (a *App) Close() {
	a.closeOnce.Do(func() {
		a.Shutdown()
		if a.combinedLis != nil {
			_ = a.combinedLis.Close()
		}
		if a.gatewayLis != nil {
			_ = a.gatewayLis.Close()
		}
		if a.gitHTTPLis != nil {
			_ = a.gitHTTPLis.Close()
		}
		if a.tracker != nil {
			if err := a.tracker.Close(); err != nil {
				slog.Warn("failed to close analytics client", "error", err)
			}
		}
		if a.searchSvc != nil {
			a.searchSvc.Close()
		}
		if a.busCloser != nil {
			if err := a.busCloser.Close(); err != nil {
				slog.Warn("failed to close cluster bus", "error", err)
			}
		}
		if a.infra != nil {
			if err := a.infra.Close(); err != nil {
				slog.Warn("failed to close database", "error", err)
			}
		}
	})
}

// Migrate opens the configured metadata database, runs pending schema
// migrations, and closes the connection pool.
func Migrate(ctx context.Context, cfg Config) (err error) {
	inf, err := openInfra(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := inf.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	return inf.db.Migrate(ctx)
}

// newObjectStore selects the object store backend from config: Cloudflare R2 when
// OBJECT_STORE_TYPE=r2, otherwise the prototype filesystem store. An optional
// benchmark latency wrapper remains inside the cache installed by callers.
func newObjectStore(cfg Config) (service.ObjectStore, error) {
	var objectStore service.ObjectStore
	if cfg.usesR2() {
		store, err := r2.New(cfg.Storage.R2)
		if err != nil {
			return nil, err
		}
		objectStore = store
	} else {
		store, err := filesystem.New(cfg.Storage.ObjectStoreRoot)
		if err != nil {
			return nil, err
		}
		objectStore = store
	}
	if cfg.Storage.ObjectStoreLatency > 0 {
		objectStore = latency.New(objectStore, cfg.Storage.ObjectStoreLatency)
	}
	return objectStore, nil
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
