package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/servicetoken"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/internal/auth/clerk"
	"gitslice.io/gitslice/server/internal/auth/oidc"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/internal/objectstore/diskcache"
	"gitslice.io/gitslice/server/internal/objectstore/r2"
	"gitslice.io/gitslice/server/internal/outbound"
	"gitslice.io/gitslice/server/internal/qos"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/internal/secretbox"
	"gitslice.io/gitslice/server/storage"
)

// Config holds the full runtime configuration for a Gitslice server instance.
// Load defaults from environment variables with [ConfigFromEnv] and validate
// before startup with [Config.Validate].
type Config struct {
	Network      NetworkConfig
	Storage      StorageConfig
	Auth         AuthConfig
	Workers      WorkersConfig
	RateLimit    RateLimitConfig
	QoS          qos.Config
	Integrations IntegrationsConfig
	Cluster      ClusterConfig
	ClientPolicy ClientPolicyConfig
}

// ClusterConfig controls multi-replica High Availability behavior: cross-pod
// signaling (PostgreSQL LISTEN/NOTIFY), always-on worker mode, readiness
// probing, and Kubernetes-safe graceful draining.
type ClusterConfig struct {
	// NodeID identifies this server replica in cluster signals and singleton
	// worker leases (GITSLICE_NODE_ID; randomly generated when empty).
	NodeID string
	// DisableIdleSleep keeps background loops awake without waiting for local
	// HTTP traffic (GITSLICE_IDLE_SLEEP=0 or GITSLICE_DISABLE_IDLE_SLEEP=1).
	// Recommended for always-on HA clusters; leave false for Neon scale-to-zero.
	DisableIdleSleep bool
	// BusMode selects the cross-replica signaling backend
	// (GITSLICE_CLUSTER_BUS: "auto", "redis", "db", "postgres", or "none").
	// In "auto" (default), Redis is used when BusRedisURL is set; otherwise
	// the native DB bus (e.g. PostgreSQL LISTEN/NOTIFY) is enabled when
	// DisableIdleSleep is true.
	BusMode string
	// BusDatabaseURL optionally supplies a direct (non-pooled) PostgreSQL URL
	// for the dedicated LISTEN connection (GITSLICE_CLUSTER_BUS_DATABASE_URL).
	// Falls back to Storage.DatabaseURL when empty.
	BusDatabaseURL string
	// BusRedisURL supplies the redis:// or rediss:// URL for Redis/Valkey
	// Pub/Sub cross-replica signaling (GITSLICE_CLUSTER_BUS_REDIS_URL or
	// GITSLICE_REDIS_URL).
	BusRedisURL string
	// BusChannel overrides the Pub/Sub or LISTEN/NOTIFY channel name
	// (GITSLICE_CLUSTER_BUS_CHANNEL; defaults to "gitslice:cluster" for Redis
	// and "gitslice_cluster" for PostgreSQL).
	BusChannel string
	// ReadyzCheckDB causes /readyz to verify PostgreSQL connectivity
	// (GITSLICE_READYZ_CHECK_DB). Defaults to true when DisableIdleSleep is true.
	ReadyzCheckDB bool
	// ShutdownDrainDelay pauses after flipping /readyz to 503 and gRPC health
	// to NOT_SERVING before stopping listeners (GITSLICE_SHUTDOWN_DRAIN_DELAY),
	// allowing load balancers / Kubernetes Endpoints to stop routing new traffic.
	ShutdownDrainDelay time.Duration
	// ShutdownTimeout bounds graceful HTTP/gRPC draining after ShutdownDrainDelay
	// (GITSLICE_SHUTDOWN_TIMEOUT; default 5s).
	ShutdownTimeout time.Duration
}

// NetworkConfig configures listen addresses, CORS origins, self/web URLs, and
// outbound SSRF/proxy policies.
type NetworkConfig struct {
	GRPCAddr          string
	HTTPAddr          string
	HTTPAllowedOrigin string
	RequireStrictCORS bool
	GitHTTPAddr       string
	// WebBaseURL is the web app's origin, for links in trigger payloads and MCP
	// responses (GITSLICE_WEB_BASE_URL; defaults to the first allowed CORS origin).
	WebBaseURL string
	// SelfURL is the server's own URL that bypasses the CDN
	// (GITSLICE_SELF_URL, the Cloud Run service URL): the server asks itself
	// to build Git covers and push mirrors there, in a request of their own.
	SelfURL string
	// OutboundAllowPrivateTargets lets outbound requests use http and private
	// or loopback addresses. It is only for tests and local development.
	OutboundAllowPrivateTargets bool
	// OutboundAllowlist permits specific internal hosts ("git.corp.internal"),
	// wildcards ("*.corp.internal"), IPs, or CIDRs ("10.20.0.0/16") for
	// self-hosted Git mirrors and webhooks while still refusing cloud metadata
	// and link-local addresses (GITSLICE_OUTBOUND_ALLOWLIST).
	OutboundAllowlist []string
	// OutboundAllowInsecureHTTP allows http:// for explicitly allowlisted
	// internal targets (GITSLICE_OUTBOUND_ALLOW_INSECURE_HTTP=1).
	OutboundAllowInsecureHTTP bool
	// OutboundUseProxy honors HTTP_PROXY/HTTPS_PROXY/NO_PROXY for outbound
	// requests (GITSLICE_OUTBOUND_USE_PROXY=1).
	OutboundUseProxy bool
}

// StorageConfig configures the metadata database, object store (S3/R2 or
// prototype filesystem), Git projection cache, and secret encryption key.
type StorageConfig struct {
	// DatabaseDriver selects the metadata storage backend driver
	// (GITSLICE_DATABASE_DRIVER: "postgres", "mysql", or "tidb"; when empty,
	// inferred from DatabaseURL scheme or defaults to "postgres").
	DatabaseDriver string
	DatabaseURL    string
	// ReadDatabaseURL optionally points to a read replica for lag-tolerant
	// read-only queries (GITSLICE_READ_DATABASE_URL). When empty, all reads
	// reuse the primary DatabaseURL pool.
	ReadDatabaseURL string
	// ReadMaxOpenConns caps open connections on the read-replica pool
	// (GITSLICE_READ_DB_MAX_OPEN_CONNS). Zero uses the backend default.
	ReadMaxOpenConns int
	RunMigrations    bool
	ObjectStoreType  string
	ObjectStoreRoot  string
	// ObjectStoreOverlayDir optionally layers a writable local filesystem
	// overlay over the configured object store (treating R2/backing storage as
	// strictly read-only) for isolated staging migration rehearsals
	// (GITSLICE_STAGING_OBJECT_OVERLAY_DIR).
	ObjectStoreOverlayDir string
	// ExpectedDatabase optionally asserts the connected SQL database name inside
	// openInfra before any migration or command executes (fail-closed guard;
	// required whenever ObjectStoreOverlayDir is set).
	ExpectedDatabase string
	RequireR2        bool
	ObjectCacheBytes int64
	// ObjectDiskCacheDir optionally enables a bounded local SSD LRU cache for
	// immutable content-addressed objects (GITSLICE_OBJECT_DISK_CACHE_DIR;
	// disabled when empty).
	ObjectDiskCacheDir string
	// ObjectDiskCacheBytes caps the local SSD object cache size
	// (GITSLICE_OBJECT_DISK_CACHE_BYTES; default 4 GiB when ObjectDiskCacheDir
	// is set, 0 disables the disk cache).
	ObjectDiskCacheBytes int64
	// DerivedCacheBytes bounds the total estimated in-memory byte budget across
	// derived.Manager's LRU caches (GITSLICE_DERIVED_CACHE_BYTES; default 128 MiB).
	DerivedCacheBytes  int64
	ObjectStoreLatency time.Duration
	R2                 r2.Config
	// TreeFormat selects the Merkle tree node format written on mutations
	// (GITSLICE_TREE_FORMAT: "v2" (default), "auto", or "v1").
	TreeFormat string
	// TreeMaxFlatEntries sets the directory entry threshold above which "auto"
	// and "v2" modes write chunked binary gitslice.tree.v2 Prolly-tree nodes
	// (GITSLICE_TREE_MAX_FLAT_ENTRIES; default 1024).
	TreeMaxFlatEntries int
	// PackedLocCacheSize caps the 64-way lock-striped packed object location
	// LRU cache in entries (GITSLICE_PACKED_LOC_CACHE_SIZE; default 524288).
	PackedLocCacheSize int
	GitCacheRoot       string
	// GitCacheMaxBytes caps the on-disk Git projection cache size
	// (GITSLICE_GIT_CACHE_MAX_BYTES; default 4 GiB in ConfigFromEnv, 0 disables eviction).
	GitCacheMaxBytes  int64
	SecretsKey        string
	RequireSecretsKey bool
	// PerAccountRefs initializes newly created accounts with an isolated
	// refs/accounts/<account>/main ref instead of sharing refs/global/main
	// (GITSLICE_PER_ACCOUNT_REFS; default true in ConfigFromEnv; set to
	// 0/false/no/off to disable).
	PerAccountRefs bool
	// FreezeGlobalRef rejects mutating operations targeting physical
	// refs/global/main while preserving reads, parent-linked ancestry, and
	// derived-index rebuilds (GITSLICE_FREEZE_GLOBAL_REF; default false).
	FreezeGlobalRef bool
}

// AuthConfig configures caller authentication providers (dev, Clerk, OIDC, or
// service tokens), agent signup limits, and operator privileges.
type AuthConfig struct {
	Provider     string
	Clerk        clerk.Config
	OIDC         oidc.Config
	ServiceToken servicetoken.Config
	// AgentSignupEnabled turns on the unauthenticated AuthService/RegisterAgent
	// RPC; AgentSignupPerHour caps registrations per client IP.
	AgentSignupEnabled bool
	AgentSignupPerHour int
	// OperatorSubjects may create organization accounts
	// (GITSLICE_OPERATOR_SUBJECTS: subject ids separated by commas,
	// semicolons or spaces).
	OperatorSubjects []string
}

// WorkersConfig tunes batch sizes, polling intervals, backoff caps, and
// feature toggles for background publishing, indexing, blame, and backfill loops.
type WorkersConfig struct {
	PublishBatchSize      int
	PublishInterval       time.Duration
	PublishBackoffMax     time.Duration
	IndexBatchSize        int
	IndexInterval         time.Duration
	IndexBackoffMax       time.Duration
	DisableAsyncPublisher bool
	DisableIndexWorker    bool
	// DisableBlameWarmer disables eager background blame warming in favor of
	// lazy on-demand blame (GITSLICE_DISABLE_BLAME_WARMER; default true in
	// ConfigFromEnv; set to 0/false/no/off to enable the eager warmer).
	DisableBlameWarmer bool
	// DisableSearchShard turns off stateless searchshard indexing and query
	// acceleration (GITSLICE_DISABLE_SEARCHSHARD=1).
	DisableSearchShard bool
	// SearchShardTOCCacheSize caps the warm shard .toc LRU cache (default 128,
	// tuned to fit safely alongside ObjectCacheBytes on 1 GiB Cloud Run).
	SearchShardTOCCacheSize int
	// SearchShardTargetBytes sets the target raw source bytes per shard for
	// streaming in-process builds (default 16 MiB).
	SearchShardTargetBytes int64
	// SearchShardMaxAutoFiles bounds in-process cold full builds (default 50000).
	SearchShardMaxAutoFiles int
	// SearchCompactMinInterval debounces per-scope incremental shard compaction
	// when the scope's latest shard is fresher than this interval and delta
	// files remain within SearchCompactMaxDeltaFiles
	// (GITSLICE_SEARCH_COMPACT_MIN_INTERVAL; default 15m, 0 disables debouncing).
	SearchCompactMinInterval time.Duration
	// SearchCompactMaxDeltaFiles forces per-scope shard compaction once the
	// uncompacted file delta exceeds this count even inside
	// SearchCompactMinInterval (GITSLICE_SEARCH_COMPACT_MAX_DELTA_FILES; default 256).
	SearchCompactMaxDeltaFiles int
	// GitBlobBackfill turns on the background job that computes Git blob ids
	// for files uploaded before ids were recorded. It reads every such file
	// once, so it is off until asked for.
	GitBlobBackfill bool
	// PackCompactEnabled turns on periodic lease-coordinated packfile
	// compaction (GITSLICE_PACK_COMPACT_ENABLED; default true, set =0 to disable).
	PackCompactEnabled bool
	// PackCompactDryRun computes packfile compaction stats without rewriting
	// or deleting packs (GITSLICE_PACK_COMPACT_DRY_RUN=1; default false).
	PackCompactDryRun bool
	// PackCompactInterval controls how often packfile compaction runs
	// (GITSLICE_PACK_COMPACT_INTERVAL; default 6h).
	PackCompactInterval time.Duration
	// PackCompactMinLiveRatio is the live-byte ratio threshold in (0, 1] below
	// which a packfile is rewritten (GITSLICE_PACK_COMPACT_MIN_LIVE_RATIO;
	// default 0.50).
	PackCompactMinLiveRatio float64
	// SearchGCEnabled turns on periodic lease-coordinated search shard garbage
	// collection (GITSLICE_SEARCH_GC_ENABLED; default true, set =0 to disable).
	SearchGCEnabled bool
	// SearchGCDryRun computes search shard GC stats without deleting any
	// objects (GITSLICE_SEARCH_GC_DRY_RUN=1; default false).
	SearchGCDryRun bool
	// SearchGCInterval controls how often search shard GC runs
	// (GITSLICE_SEARCH_GC_INTERVAL; default 6h).
	SearchGCInterval time.Duration
	// SearchGCGracePeriod protects recently written search shards, manifests,
	// and commit pointers from reclamation (GITSLICE_SEARCH_GC_GRACE_PERIOD;
	// default 24h).
	SearchGCGracePeriod time.Duration
}

// RateLimitConfig configures per-subject RPC and per-IP HTTP rate limiting.
type RateLimitConfig struct {
	Disabled bool
	// Backend selects "memory" (default, in-process) or "postgres" (shared across
	// replicas via the UNLOGGED rate_limit_buckets table).
	Backend         string
	PerSubjectRPS   float64
	PerSubjectBurst int
	HTTPPerIPRPS    float64
	HTTPPerIPBurst  int
	// TrustedProxyCIDRs lists proxy IPs/CIDRs permitted to supply
	// X-Forwarded-For (GITSLICE_TRUSTED_PROXIES). When empty, loopback,
	// private, and link-local proxy peers are trusted.
	TrustedProxyCIDRs []string
}

// IntegrationsConfig configures external observability, analytics, automation
// dispatch, and Cloudflare CI doorbell integrations.
type IntegrationsConfig struct {
	MetricsToken        string
	RequireMetricsToken bool
	PostHogAPIKey       string
	PostHogHost         string
	PostHogEnvironment  string
	// WorkflowDispatchURL is the Cloudflare workflow dispatcher's origin
	// (GITSLICE_WORKFLOW_DISPATCH_URL), and WorkflowDispatchSecret the key the
	// server and dispatcher share (GITSLICE_WORKFLOW_DISPATCH_SECRET).
	// Without both, server-side HTTP workflows run, while hosted worker/bash
	// workflows fail closed with hosted_unavailable
	// (design/34_workflows_and_checks.md).
	WorkflowDispatchURL    string
	WorkflowDispatchSecret string
	// CallbackBaseURL is an optional direct origin (e.g. https://api.gitslice.io)
	// for wait_for_callback HTTP workflows when WorkflowDispatchURL is unset.
	CallbackBaseURL string
	// DoorbellURL is the Cloudflare doorbell Worker's origin
	// (GITSLICE_DOORBELL_URL), and DoorbellSecret the key the server and the
	// Worker share (GITSLICE_DOORBELL_SECRET). Without both, detached runners
	// poll and the server runs a local fallback deadline scheduler.
	DoorbellURL    string
	DoorbellSecret string
	// CIRunnerDaemons are the daemons the doorbell starts hosted runners
	// for when runs are queued (GITSLICE_CI_RUNNER_DAEMONS).
	CIRunnerDaemons []string
}

// ConfigFromEnv populates a [Config] from GITSLICE_* and provider environment
// variables with sensible local defaults.
func ConfigFromEnv() Config {
	return Config{
		Network: NetworkConfig{
			GRPCAddr:                    valueOrDefault(os.Getenv("GITSLICE_GRPC_ADDR"), "127.0.0.1:50051"),
			HTTPAddr:                    os.Getenv("GITSLICE_HTTP_ADDR"),
			HTTPAllowedOrigin:           os.Getenv("GITSLICE_HTTP_ALLOWED_ORIGIN"),
			RequireStrictCORS:           os.Getenv("GITSLICE_REQUIRE_STRICT_CORS") == "1",
			GitHTTPAddr:                 os.Getenv("GITSLICE_GIT_HTTP_ADDR"),
			WebBaseURL:                  os.Getenv("GITSLICE_WEB_BASE_URL"),
			SelfURL:                     os.Getenv("GITSLICE_SELF_URL"),
			OutboundAllowPrivateTargets: outboundPrivateTargets(),
			OutboundAllowlist:           outbound.ParseAllowlist(os.Getenv("GITSLICE_OUTBOUND_ALLOWLIST")),
			OutboundAllowInsecureHTTP:   envEnabled(os.Getenv("GITSLICE_OUTBOUND_ALLOW_INSECURE_HTTP")),
			OutboundUseProxy:            envEnabled(os.Getenv("GITSLICE_OUTBOUND_USE_PROXY")),
		},
		Storage: StorageConfig{
			DatabaseDriver:        strings.ToLower(strings.TrimSpace(os.Getenv("GITSLICE_DATABASE_DRIVER"))),
			DatabaseURL:           os.Getenv("GITSLICE_DATABASE_URL"),
			ReadDatabaseURL:       strings.TrimSpace(os.Getenv("GITSLICE_READ_DATABASE_URL")),
			ReadMaxOpenConns:      intValueOrDefault(strings.TrimSpace(os.Getenv("GITSLICE_READ_DB_MAX_OPEN_CONNS")), 0),
			RunMigrations:         os.Getenv("GITSLICE_RUN_MIGRATIONS") != "0",
			ObjectStoreType:       os.Getenv("OBJECT_STORE_TYPE"),
			ObjectStoreRoot:       os.Getenv("GITSLICE_OBJECT_STORE_ROOT"),
			ObjectStoreOverlayDir: strings.TrimSpace(os.Getenv("GITSLICE_STAGING_OBJECT_OVERLAY_DIR")),
			ExpectedDatabase:      strings.TrimSpace(os.Getenv("GITSLICE_EXPECTED_DATABASE")),
			RequireR2:             os.Getenv("GITSLICE_REQUIRE_R2") == "1" || os.Getenv("GITSLICE_REQUIRE_DURABLE_STORE") == "1",
			ObjectCacheBytes:      int64ValueOrDefault(os.Getenv("GITSLICE_OBJECT_CACHE_BYTES"), 256<<20),
			ObjectDiskCacheDir:    strings.TrimSpace(os.Getenv("GITSLICE_OBJECT_DISK_CACHE_DIR")),
			ObjectDiskCacheBytes:  int64ValueOrDefault(os.Getenv("GITSLICE_OBJECT_DISK_CACHE_BYTES"), diskcache.DefaultMaxBytes),
			DerivedCacheBytes:     int64ValueOrDefault(os.Getenv("GITSLICE_DERIVED_CACHE_BYTES"), derived.DefaultMaxCacheBytes),
			ObjectStoreLatency:    millisecondsDuration(os.Getenv("GITSLICE_OBJECT_STORE_LATENCY_MS")),
			R2:                    r2.ConfigFromEnv(),
			TreeFormat:            valueOrDefault(strings.ToLower(strings.TrimSpace(os.Getenv("GITSLICE_TREE_FORMAT"))), "v2"),
			TreeMaxFlatEntries:    intValueOrDefault(strings.TrimSpace(os.Getenv("GITSLICE_TREE_MAX_FLAT_ENTRIES")), treestore.DefaultMaxFlatLeafEntries),
			PackedLocCacheSize:    intValueOrDefault(strings.TrimSpace(os.Getenv("GITSLICE_PACKED_LOC_CACHE_SIZE")), packed.DefaultLocCacheSize),
			GitCacheRoot:          os.Getenv("GITSLICE_GIT_CACHE_ROOT"),
			GitCacheMaxBytes:      int64ValueOrDefault(os.Getenv("GITSLICE_GIT_CACHE_MAX_BYTES"), 4<<30),
			SecretsKey:            os.Getenv("GITSLICE_SECRETS_KEY"),
			RequireSecretsKey:     os.Getenv("GITSLICE_REQUIRE_SECRETS_KEY") == "1",
			PerAccountRefs:        envBoolOrDefault(os.Getenv("GITSLICE_PER_ACCOUNT_REFS"), true),
			FreezeGlobalRef:       envBoolOrDefault(os.Getenv("GITSLICE_FREEZE_GLOBAL_REF"), false),
		},
		Auth: AuthConfig{
			Provider:           os.Getenv("AUTH_PROVIDER"),
			Clerk:              clerk.ConfigFromEnv(),
			OIDC:               oidc.ConfigFromEnv(),
			ServiceToken:       servicetoken.ConfigFromEnv(),
			AgentSignupEnabled: envEnabled(os.Getenv("GITSLICE_AGENT_SIGNUP_ENABLED")),
			AgentSignupPerHour: intValueOrDefault(os.Getenv("GITSLICE_AGENT_SIGNUP_PER_HOUR"), 5),
			OperatorSubjects:   splitList(os.Getenv("GITSLICE_OPERATOR_SUBJECTS")),
		},
		Workers: WorkersConfig{
			PublishBatchSize:           intValueOrDefault(os.Getenv("GITSLICE_PUBLISH_BATCH_SIZE"), 128),
			PublishInterval:            time.Duration(intValueOrDefault(os.Getenv("GITSLICE_PUBLISH_INTERVAL_MS"), 25)) * time.Millisecond,
			PublishBackoffMax:          time.Duration(intValueOrDefault(os.Getenv("GITSLICE_PUBLISH_BACKOFF_MAX_MS"), 60000)) * time.Millisecond,
			IndexBatchSize:             intValueOrDefault(os.Getenv("GITSLICE_INDEX_BATCH_SIZE"), 128),
			IndexInterval:              time.Duration(intValueOrDefault(os.Getenv("GITSLICE_INDEX_INTERVAL_MS"), 25)) * time.Millisecond,
			IndexBackoffMax:            time.Duration(intValueOrDefault(os.Getenv("GITSLICE_INDEX_BACKOFF_MAX_MS"), 60000)) * time.Millisecond,
			DisableAsyncPublisher:      os.Getenv("GITSLICE_DISABLE_ASYNC_PUBLISHER") == "1",
			DisableIndexWorker:         os.Getenv("GITSLICE_DISABLE_INDEX_WORKER") == "1",
			DisableBlameWarmer:         envBoolOrDefault(os.Getenv("GITSLICE_DISABLE_BLAME_WARMER"), true),
			DisableSearchShard:         os.Getenv("GITSLICE_DISABLE_SEARCHSHARD") == "1",
			SearchShardTOCCacheSize:    intValueOrDefault(os.Getenv("GITSLICE_SEARCHSHARD_TOC_CACHE_SIZE"), 128),
			SearchShardTargetBytes:     int64ValueOrDefault(os.Getenv("GITSLICE_SEARCHSHARD_TARGET_BYTES"), 16<<20),
			SearchShardMaxAutoFiles:    intValueOrDefault(os.Getenv("GITSLICE_SEARCHSHARD_MAX_AUTO_FILES"), 50000),
			SearchCompactMinInterval:   durationOrDefault(os.Getenv("GITSLICE_SEARCH_COMPACT_MIN_INTERVAL"), searchshard.DefaultCompactMinInterval),
			SearchCompactMaxDeltaFiles: intValueOrDefault(os.Getenv("GITSLICE_SEARCH_COMPACT_MAX_DELTA_FILES"), searchshard.DefaultCompactMaxDeltaFiles),
			GitBlobBackfill:            os.Getenv("GITSLICE_GIT_BLOB_BACKFILL") == "1",
			PackCompactEnabled:         envBoolOrDefault(os.Getenv("GITSLICE_PACK_COMPACT_ENABLED"), true),
			PackCompactDryRun:          envEnabled(os.Getenv("GITSLICE_PACK_COMPACT_DRY_RUN")),
			PackCompactInterval:        durationOrDefault(os.Getenv("GITSLICE_PACK_COMPACT_INTERVAL"), defaultPackCompactInterval),
			PackCompactMinLiveRatio:    floatValueOrDefault(os.Getenv("GITSLICE_PACK_COMPACT_MIN_LIVE_RATIO"), packed.DefaultCompactMinLiveRatio),
			SearchGCEnabled:            envBoolOrDefault(os.Getenv("GITSLICE_SEARCH_GC_ENABLED"), true),
			SearchGCDryRun:             envBoolOrDefault(os.Getenv("GITSLICE_SEARCH_GC_DRY_RUN"), false),
			SearchGCInterval:           positiveDurationOrDefault(os.Getenv("GITSLICE_SEARCH_GC_INTERVAL"), defaultSearchGCInterval),
			SearchGCGracePeriod:        positiveDurationOrDefault(os.Getenv("GITSLICE_SEARCH_GC_GRACE_PERIOD"), searchshard.DefaultGCGracePeriod),
		},
		RateLimit: RateLimitConfig{
			Disabled: os.Getenv("GITSLICE_RATELIMIT_DISABLED") == "1",
			Backend:  strings.ToLower(strings.TrimSpace(os.Getenv("GITSLICE_RATELIMIT_BACKEND"))),
			// Per-subject limits are an anti-abuse ceiling, not fairness throttling.
			// They must sit well above a single authenticated user's legitimate bulk
			// traffic (e.g. `gs import` uploads blobs concurrently, one unary/stream
			// UploadBlob per blob), so the default is generous while still capping a
			// runaway client from saturating the publish pipeline / object store.
			PerSubjectRPS:     floatValueOrDefault(os.Getenv("GITSLICE_RATELIMIT_SUBJECT_RPS"), 500),
			PerSubjectBurst:   intValueOrDefault(os.Getenv("GITSLICE_RATELIMIT_SUBJECT_BURST"), 1000),
			HTTPPerIPRPS:      floatValueOrDefault(os.Getenv("GITSLICE_RATELIMIT_HTTP_RPS"), 30),
			HTTPPerIPBurst:    intValueOrDefault(os.Getenv("GITSLICE_RATELIMIT_HTTP_BURST"), 60),
			TrustedProxyCIDRs: splitList(os.Getenv("GITSLICE_TRUSTED_PROXIES")),
		},
		QoS: qos.ConfigFromEnv(),
		Integrations: IntegrationsConfig{
			MetricsToken:           os.Getenv("GITSLICE_METRICS_TOKEN"),
			RequireMetricsToken:    os.Getenv("GITSLICE_REQUIRE_METRICS_TOKEN") == "1",
			PostHogAPIKey:          os.Getenv("GITSLICE_POSTHOG_API_KEY"),
			PostHogHost:            os.Getenv("GITSLICE_POSTHOG_HOST"),
			PostHogEnvironment:     os.Getenv("GITSLICE_POSTHOG_ENV"),
			WorkflowDispatchURL:    firstNonEmptyEnv("GITSLICE_WORKFLOW_DISPATCH_URL", "GITSLICE_AUTOMATION_DISPATCH_URL", "GITSLICE_TRIGGER_DISPATCH_URL"),
			WorkflowDispatchSecret: firstNonEmptyEnv("GITSLICE_WORKFLOW_DISPATCH_SECRET", "GITSLICE_AUTOMATION_DISPATCH_SECRET", "GITSLICE_TRIGGER_DISPATCH_SECRET"),
			CallbackBaseURL:        os.Getenv("GITSLICE_CALLBACK_BASE_URL"),
			DoorbellURL:            os.Getenv("GITSLICE_DOORBELL_URL"),
			DoorbellSecret:         os.Getenv("GITSLICE_DOORBELL_SECRET"),
			CIRunnerDaemons:        splitList(os.Getenv("GITSLICE_CI_RUNNER_DAEMONS")),
		},
		Cluster: clusterConfigFromEnv(),
		ClientPolicy: ClientPolicyConfig{
			WarnCLIVersion:     strings.TrimSpace(os.Getenv("GITSLICE_WARN_CLI_VERSION")),
			MinCLIVersion:      strings.TrimSpace(os.Getenv("GITSLICE_MIN_CLI_VERSION")),
			DeprecationMessage: strings.TrimSpace(os.Getenv("GITSLICE_CLI_DEPRECATION_MESSAGE")),
		},
	}
}

// ApplyDefaults fills in zero-valued worker intervals and batch sizes with
// production defaults so programmatic callers (such as tests) do not have to
// populate them by hand.
func (c *Config) ApplyDefaults() {
	if c.Workers.PublishBatchSize <= 0 {
		c.Workers.PublishBatchSize = 128
	}
	if c.Workers.PublishInterval <= 0 {
		c.Workers.PublishInterval = defaultPublishInterval
	}
	if c.Workers.PublishBackoffMax <= 0 {
		c.Workers.PublishBackoffMax = defaultPublishMaxInterval
	}
	if c.Workers.IndexBatchSize <= 0 {
		c.Workers.IndexBatchSize = 128
	}
	if c.Workers.IndexInterval <= 0 {
		c.Workers.IndexInterval = defaultPublishInterval
	}
	if c.Workers.IndexBackoffMax <= 0 {
		c.Workers.IndexBackoffMax = 60 * time.Second
	}
	if c.Workers.PackCompactInterval <= 0 {
		c.Workers.PackCompactInterval = defaultPackCompactInterval
	}
	if c.Workers.PackCompactMinLiveRatio <= 0 {
		c.Workers.PackCompactMinLiveRatio = packed.DefaultCompactMinLiveRatio
	} else if c.Workers.PackCompactMinLiveRatio > 1 {
		c.Workers.PackCompactMinLiveRatio = 1
	}
	if c.Workers.SearchGCInterval <= 0 {
		c.Workers.SearchGCInterval = defaultSearchGCInterval
	}
	if c.Workers.SearchGCGracePeriod <= 0 {
		c.Workers.SearchGCGracePeriod = searchshard.DefaultGCGracePeriod
	}
}

func (c Config) gitCacheRoot() string {
	if c.Storage.GitCacheRoot != "" {
		return c.Storage.GitCacheRoot
	}
	if c.Storage.ObjectStoreRoot != "" {
		return filepath.Join(c.Storage.ObjectStoreRoot, "git-cache")
	}
	return filepath.Join(os.TempDir(), "gitslice-git-cache")
}

func outboundPrivateTargets() bool {
	if value, ok := os.LookupEnv("GITSLICE_OUTBOUND_ALLOW_PRIVATE_TARGETS"); ok {
		return value == "1"
	}
	// Compatibility fallback for existing local and production configuration.
	return os.Getenv("GITSLICE_WEBHOOK_ALLOW_PRIVATE_TARGETS") == "1"
}

// internalKey signs the server's requests to itself. It is derived from the
// secrets key, which every instance holds; nil without one.
func (c Config) internalKey() []byte {
	if c.Storage.SecretsKey == "" {
		return nil
	}
	mac := hmac.New(sha256.New, []byte(c.Storage.SecretsKey))
	mac.Write([]byte("gitslice internal requests v1"))
	return mac.Sum(nil)
}

// workflowTokenKey derives a restart-stable HMAC key for workflow run
// capability tokens and callback URLs when GITSLICE_WORKFLOW_DISPATCH_SECRET is unset.
func (c Config) workflowTokenKey() []byte {
	if c.Storage.SecretsKey == "" {
		return nil
	}
	mac := hmac.New(sha256.New, []byte(c.Storage.SecretsKey))
	mac.Write([]byte("gitslice workflow tokens v2"))
	return mac.Sum(nil)
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func (c Config) usesR2() bool {
	switch strings.ToLower(strings.TrimSpace(c.Storage.ObjectStoreType)) {
	case "r2", "s3":
		return true
	default:
		return false
	}
}

func (c Config) outboundPolicy() outbound.Policy {
	return outbound.Policy{
		AllowPrivate:      c.Network.OutboundAllowPrivateTargets,
		Allowlist:         c.Network.OutboundAllowlist,
		AllowInsecureHTTP: c.Network.OutboundAllowInsecureHTTP,
		UseProxy:          c.Network.OutboundUseProxy,
	}
}

// Validate checks that required addresses, storage settings, auth options, and
// production safety guards in c are consistent before starting the server.
func (c Config) Validate() error {
	if c.Network.GRPCAddr == "" {
		return fmt.Errorf("grpc address is required")
	}
	if c.Storage.DatabaseURL == "" {
		return fmt.Errorf("GITSLICE_DATABASE_URL is required")
	}
	effectiveDriver := storage.InferDriver(c.Storage.DatabaseDriver, c.Storage.DatabaseURL)
	if !storage.HasDriver(effectiveDriver) {
		return fmt.Errorf("GITSLICE_DATABASE_DRIVER %q is not supported (available: %s)", effectiveDriver, strings.Join(storage.RegisteredDrivers(), ", "))
	}
	if c.Storage.ReadMaxOpenConns < 0 {
		return fmt.Errorf("GITSLICE_READ_DB_MAX_OPEN_CONNS must be non-negative")
	}
	if readURL := strings.TrimSpace(c.Storage.ReadDatabaseURL); readURL != "" && strings.TrimSpace(c.Storage.DatabaseDriver) == "" {
		readDriver := storage.InferDriver("", readURL)
		if readDriver != effectiveDriver {
			return fmt.Errorf("GITSLICE_READ_DATABASE_URL driver %q does not match GITSLICE_DATABASE_URL driver %q", readDriver, effectiveDriver)
		}
	}
	switch strings.ToLower(strings.TrimSpace(c.Storage.ObjectStoreType)) {
	case "", "filesystem", "r2", "s3":
	default:
		return fmt.Errorf("OBJECT_STORE_TYPE %q must be \"s3\", \"r2\", or \"filesystem\"", c.Storage.ObjectStoreType)
	}
	switch strings.ToLower(strings.TrimSpace(c.Storage.TreeFormat)) {
	case "", "auto", "v1", "v2":
	default:
		return fmt.Errorf("GITSLICE_TREE_FORMAT %q must be \"auto\", \"v1\", or \"v2\"", c.Storage.TreeFormat)
	}
	if c.Storage.TreeMaxFlatEntries < 0 {
		return fmt.Errorf("GITSLICE_TREE_MAX_FLAT_ENTRIES must be non-negative")
	}
	if c.Storage.PackedLocCacheSize < 0 {
		return fmt.Errorf("GITSLICE_PACKED_LOC_CACHE_SIZE must be non-negative")
	}
	if c.Storage.DerivedCacheBytes < 0 {
		return fmt.Errorf("GITSLICE_DERIVED_CACHE_BYTES must be non-negative")
	}
	if c.Storage.ObjectDiskCacheBytes < 0 {
		return fmt.Errorf("GITSLICE_OBJECT_DISK_CACHE_BYTES must be non-negative")
	}
	if c.Storage.GitCacheMaxBytes < 0 {
		return fmt.Errorf("GITSLICE_GIT_CACHE_MAX_BYTES must be non-negative")
	}
	// In production the object store must be durable S3/R2. GITSLICE_REQUIRE_DURABLE_STORE=1
	// (or GITSLICE_REQUIRE_R2=1) makes a non-durable store a hard startup failure so a config
	// slip can't silently route writes to the ephemeral filesystem store.
	if c.Storage.RequireR2 && !c.usesR2() {
		return fmt.Errorf("GITSLICE_REQUIRE_R2 / GITSLICE_REQUIRE_DURABLE_STORE is set but OBJECT_STORE_TYPE is %q, not \"s3\" or \"r2\": refusing to start with a non-durable object store", c.Storage.ObjectStoreType)
	}
	if c.Integrations.RequireMetricsToken && strings.TrimSpace(c.Integrations.MetricsToken) == "" {
		return fmt.Errorf("GITSLICE_REQUIRE_METRICS_TOKEN is set but GITSLICE_METRICS_TOKEN is empty")
	}
	if c.Network.RequireStrictCORS {
		for _, origin := range strings.Split(c.Network.HTTPAllowedOrigin, ",") {
			if strings.TrimSpace(origin) == "*" {
				return fmt.Errorf("GITSLICE_REQUIRE_STRICT_CORS is set but GITSLICE_HTTP_ALLOWED_ORIGIN contains a wildcard origin: refusing to start with a wildcard origin in strict mode")
			}
		}
	}
	if _, err := c.secretsBox(); err != nil {
		return err
	}
	if _, err := parseTrustedProxies(c.RateLimit.TrustedProxyCIDRs); err != nil {
		return err
	}
	if err := outbound.ValidatePolicy(c.outboundPolicy()); err != nil {
		return err
	}
	if err := c.ClientPolicy.Validate(); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(c.Auth.Provider)) {
	case "", "dev", "clerk":
	case "oidc":
		if err := c.Auth.OIDC.Validate(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("AUTH_PROVIDER %q must be \"clerk\", \"oidc\", or \"dev\"", c.Auth.Provider)
	}
	switch strings.ToLower(strings.TrimSpace(c.RateLimit.Backend)) {
	case "", "memory", "db", "postgres", "mysql", "tidb":
	default:
		return fmt.Errorf("GITSLICE_RATELIMIT_BACKEND %q must be \"memory\", \"db\", \"postgres\", \"mysql\", or \"tidb\"", c.RateLimit.Backend)
	}
	switch strings.ToLower(strings.TrimSpace(c.Cluster.BusMode)) {
	case "", "auto", "db", "postgres", "redis", "none":
	default:
		return fmt.Errorf("GITSLICE_CLUSTER_BUS %q must be \"auto\", \"redis\", \"db\", \"postgres\", or \"none\"", c.Cluster.BusMode)
	}
	if strings.EqualFold(strings.TrimSpace(c.Cluster.BusMode), "redis") {
		if strings.TrimSpace(c.Cluster.BusRedisURL) == "" {
			return fmt.Errorf("GITSLICE_CLUSTER_BUS=redis requires GITSLICE_CLUSTER_BUS_REDIS_URL (or GITSLICE_REDIS_URL)")
		}
	}
	if strings.TrimSpace(c.Cluster.BusRedisURL) != "" {
		if err := clusterbus.ValidateRedisURL(c.Cluster.BusRedisURL); err != nil {
			return fmt.Errorf("invalid GITSLICE_CLUSTER_BUS_REDIS_URL: %w", err)
		}
	}
	if c.Storage.FreezeGlobalRef && !c.Storage.PerAccountRefs {
		return fmt.Errorf("GITSLICE_FREEZE_GLOBAL_REF=true requires GITSLICE_PER_ACCOUNT_REFS=true: refusing to start with global ref frozen while legacy global account provisioning is enabled")
	}
	// The filesystem object store needs a root; R2 supplies its own location.
	if !c.usesR2() && c.Storage.ObjectStoreRoot == "" {
		return fmt.Errorf("GITSLICE_OBJECT_STORE_ROOT is required")
	}
	return nil
}

// webBaseURL is where the web app lives: GITSLICE_WEB_BASE_URL, or the
// first allowed CORS origin that is not a wildcard.
func (c Config) webBaseURL() string {
	if c.Network.WebBaseURL != "" {
		return strings.TrimRight(c.Network.WebBaseURL, "/")
	}
	for _, origin := range strings.Split(c.Network.HTTPAllowedOrigin, ",") {
		origin = strings.TrimSpace(origin)
		if origin != "" && !strings.Contains(origin, "*") {
			return strings.TrimRight(origin, "/")
		}
	}
	return ""
}

func (c Config) secretsBox() (*secretbox.Box, error) {
	if c.Storage.SecretsKey == "" {
		if c.Storage.RequireSecretsKey {
			return nil, fmt.Errorf("GITSLICE_REQUIRE_SECRETS_KEY is set but GITSLICE_SECRETS_KEY is empty")
		}
		return nil, nil
	}
	box, err := secretbox.New(c.Storage.SecretsKey)
	if err != nil {
		return nil, fmt.Errorf("GITSLICE_SECRETS_KEY is invalid: %w", err)
	}
	return box, nil
}

func valueOrDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func envEnabled(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true":
		return true
	default:
		return false
	}
}

func envBoolOrDefault(value string, fallback bool) bool {
	raw := strings.ToLower(strings.TrimSpace(value))
	if raw == "" {
		return fallback
	}
	switch raw {
	case "yes", "on":
		return true
	case "no", "off":
		return false
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return parsed
}

func intValueOrDefault(value string, fallback int) int {
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func floatValueOrDefault(value string, fallback float64) float64 {
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(parsed) {
		return fallback
	}
	return parsed
}

// int64ValueOrDefault parses a non-negative int64 from value, falling back on
// empty/invalid input. Unlike intValueOrDefault, 0 is allowed (it disables the
// object cache).
func int64ValueOrDefault(value string, fallback int64) int64 {
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed < 0 {
		return fallback
	}
	return parsed
}

func millisecondsDuration(value string) time.Duration {
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed <= 0 || parsed > int64(math.MaxInt64)/int64(time.Millisecond) {
		return 0
	}
	return time.Duration(parsed) * time.Millisecond
}

// splitList splits a list separated by commas, semicolons or whitespace,
// dropping empty entries. Semicolons let Cloud Build pass a list inside its
// comma-delimited --set-env-vars value.
func splitList(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n'
	})
}

func clusterConfigFromEnv() ClusterConfig {
	disableIdle := envEnabled(os.Getenv("GITSLICE_DISABLE_IDLE_SLEEP"))
	if v, ok := os.LookupEnv("GITSLICE_IDLE_SLEEP"); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "0", "false", "off", "no":
			disableIdle = true
		case "1", "true", "on", "yes":
			disableIdle = false
		}
	}
	readyzCheckDB := disableIdle
	if v, ok := os.LookupEnv("GITSLICE_READYZ_CHECK_DB"); ok {
		readyzCheckDB = envEnabled(v)
	}
	busRedisURL := strings.TrimSpace(os.Getenv("GITSLICE_CLUSTER_BUS_REDIS_URL"))
	if busRedisURL == "" {
		busRedisURL = strings.TrimSpace(os.Getenv("GITSLICE_REDIS_URL"))
	}
	return ClusterConfig{
		NodeID:             strings.TrimSpace(os.Getenv("GITSLICE_NODE_ID")),
		DisableIdleSleep:   disableIdle,
		BusMode:            strings.ToLower(strings.TrimSpace(os.Getenv("GITSLICE_CLUSTER_BUS"))),
		BusDatabaseURL:     strings.TrimSpace(os.Getenv("GITSLICE_CLUSTER_BUS_DATABASE_URL")),
		BusRedisURL:        busRedisURL,
		BusChannel:         strings.TrimSpace(os.Getenv("GITSLICE_CLUSTER_BUS_CHANNEL")),
		ReadyzCheckDB:      readyzCheckDB,
		ShutdownDrainDelay: durationOrDefault(os.Getenv("GITSLICE_SHUTDOWN_DRAIN_DELAY"), 0),
		ShutdownTimeout:    durationOrDefault(os.Getenv("GITSLICE_SHUTDOWN_TIMEOUT"), serverShutdownTimeout),
	}
}

func (c Config) clusterBusEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(c.Cluster.BusMode)) {
	case "db", "postgres", "redis":
		return true
	case "none":
		return false
	default: // "", "auto"
		return strings.TrimSpace(c.Cluster.BusRedisURL) != "" || c.Cluster.DisableIdleSleep
	}
}

func (c Config) usesRedisClusterBus() bool {
	switch strings.ToLower(strings.TrimSpace(c.Cluster.BusMode)) {
	case "redis":
		return true
	case "", "auto":
		return strings.TrimSpace(c.Cluster.BusRedisURL) != ""
	default:
		return false
	}
}

func (c Config) clusterBusRequired() bool {
	switch strings.ToLower(strings.TrimSpace(c.Cluster.BusMode)) {
	case "db", "postgres":
		return true
	default:
		return false
	}
}

func (c Config) usesDatabaseRateLimit() bool {
	switch strings.ToLower(strings.TrimSpace(c.RateLimit.Backend)) {
	case "db", "postgres", "mysql", "tidb":
		return true
	default:
		return false
	}
}

func (c Config) clusterBusDatabaseURL() string {
	if url := strings.TrimSpace(c.Cluster.BusDatabaseURL); url != "" {
		return url
	}
	return c.Storage.DatabaseURL
}

func (c Config) shutdownTimeout() time.Duration {
	if c.Cluster.ShutdownTimeout > 0 {
		return c.Cluster.ShutdownTimeout
	}
	return serverShutdownTimeout
}

func durationOrDefault(value string, fallback time.Duration) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return fallback
	}
	return d
}

func positiveDurationOrDefault(value string, fallback time.Duration) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}
