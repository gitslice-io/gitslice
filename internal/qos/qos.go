package qos

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/internal/metrics"
	"google.golang.org/grpc/metadata"
)

const (
	// PriorityHeader carries the client-declared workload priority on gRPC
	// metadata and HTTP headers ("interactive", "background", or "bulk").
	// Priority shedding is cooperative: clients may declare a lower priority
	// (downgrade) via this header, but may never upgrade a bulk-default method
	// to interactive.
	PriorityHeader = "x-gitslice-priority"
	// RetryAfterHeader is the standard HTTP/gRPC backoff hint header.
	RetryAfterHeader = "Retry-After"
	// ReasonHeader exposes the QoS rejection reason for diagnostics.
	ReasonHeader = "X-Gitslice-QoS-Reason"

	defaultMaxInflight             = 512
	defaultBulkShedThreshold       = 0.70
	defaultBackgroundShedThreshold = 0.85
	defaultMaxPerTenantInflight    = 256
	defaultTenantRPS               = 1000.0
	defaultTenantBurst             = 2000
	defaultTenantBucketTTL         = 10 * time.Minute
	defaultMaxTenantBuckets        = 16384
	defaultRetryAfter              = time.Second

	streamCheckRunPath = "/gitslice.core.v1.CheckService/StreamCheckRun"
	watchEventsPath    = "/gitslice.core.v1.NotificationService/WatchEvents"
)

// Priority identifies the workload scheduling class of a request.
// Lower numeric values represent higher priority.
type Priority uint8

const (
	// PriorityInteractive is the highest-priority class, reserved for human
	// foreground operations (ReadFiles, Checkout, ListDirectory, GetChangeset,
	// SubmitChangeset, web browsing).
	PriorityInteractive Priority = iota
	// PriorityBackground is for speculative or asynchronous user-adjacent work
	// (mountd read-ahead, sibling prefetch, --prefetch, background mirror syncs).
	PriorityBackground
	// PriorityBulk is the lowest-priority class (CI daemons, bulk agent scans,
	// batch imports).
	PriorityBulk
)

// String returns the canonical lowercase header representation of p.
func (p Priority) String() string {
	switch p {
	case PriorityInteractive:
		return "interactive"
	case PriorityBackground:
		return "background"
	case PriorityBulk:
		return "bulk"
	default:
		return "interactive"
	}
}

// ParsePriority parses a case-insensitive priority header value.
func ParsePriority(raw string) (Priority, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "interactive":
		return PriorityInteractive, true
	case "background":
		return PriorityBackground, true
	case "bulk":
		return PriorityBulk, true
	default:
		return PriorityInteractive, false
	}
}

func defaultMethodPriority(method string) Priority {
	switch {
	case strings.HasSuffix(method, "/ImportGitCommitBatch"),
		strings.HasSuffix(method, "/ImportGitRepository"),
		strings.HasSuffix(method, "/ImportGitRepositoryStream"):
		return PriorityBulk
	default:
		return PriorityInteractive
	}
}

// Classify determines a request's priority from an explicit header value and
// RPC method/path. Priority declaration via x-gitslice-priority is cooperative
// and downgrade-only: a header may lower priority relative to the method's
// default (e.g. marking ReadFiles as background or bulk), but can never upgrade
// a bulk-default method (such as ImportGitCommitBatch or
// ImportGitRepositoryStream) to background or interactive.
func Classify(headerValue, method string) Priority {
	base := defaultMethodPriority(method)
	if p, ok := ParsePriority(headerValue); ok && p > base {
		return p
	}
	return base
}

const (
	runnerConnectPath = "/gitslice.core.v1.RunnerService/Connect"
	daemonConnectPath = "/gitslice.core.v1.AgentService/Connect"
)

// IsExemptMethod reports whether method/path must bypass QoS load shedding:
// health probes, Prometheus metrics, and long-lived passive control/watch
// streams (RunnerService/Connect, legacy AgentService/Connect,
// CheckService/StreamCheckRun, NotificationService/WatchEvents) whose lifetimes
// would otherwise occupy active RPC concurrency slots indefinitely.
func IsExemptMethod(method string) bool {
	if method == "" {
		return false
	}
	return method == "/healthz" ||
		method == "/readyz" ||
		method == "/metrics" ||
		method == runnerConnectPath ||
		method == daemonConnectPath ||
		method == streamCheckRunPath ||
		method == watchEventsPath ||
		strings.HasPrefix(method, "/grpc.health.v1.Health/")
}

type priorityContextKey struct{}

// WithPriority attaches priority to ctx.
func WithPriority(ctx context.Context, p Priority) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, priorityContextKey{}, p)
}

// PriorityFromContext extracts the priority stored by WithPriority.
func PriorityFromContext(ctx context.Context) (Priority, bool) {
	if ctx == nil {
		return PriorityInteractive, false
	}
	p, ok := ctx.Value(priorityContextKey{}).(Priority)
	return p, ok
}

// WithOutgoingPriority attaches priority both to ctx and to gRPC outgoing
// metadata under x-gitslice-priority (replacing any prior value).
func WithOutgoingPriority(ctx context.Context, p Priority) context.Context {
	ctx = WithPriority(ctx, p)
	md, ok := metadata.FromOutgoingContext(ctx)
	var updated metadata.MD
	if ok {
		updated = md.Copy()
	} else {
		updated = metadata.MD{}
	}
	updated.Set(PriorityHeader, p.String())
	return metadata.NewOutgoingContext(ctx, updated)
}

// RejectionReason explains why QoS rejected or shed a request.
type RejectionReason string

const (
	ReasonBulkWatermark       RejectionReason = "bulk_watermark"
	ReasonBackgroundWatermark RejectionReason = "background_watermark"
	ReasonGlobalCapacity      RejectionReason = "global_capacity"
	ReasonTenantConcurrency   RejectionReason = "tenant_concurrency"
	ReasonTenantRateLimit     RejectionReason = "tenant_rate_limit"
)

// RejectionError is returned by Controller.Acquire when a request is shed or
// rejected by per-tenant fairness limits.
type RejectionError struct {
	Priority   Priority
	Reason     RejectionReason
	Tenant     string
	RetryAfter time.Duration
}

func (e *RejectionError) Error() string {
	return fmt.Sprintf("qos: request rejected (%s, priority=%s, retry_after=%s)", e.Reason, e.Priority, e.RetryAfter)
}

// RetryAfterSeconds returns RetryAfter rounded up to whole seconds (minimum 1).
func (e *RejectionError) RetryAfterSeconds() int {
	if e == nil || e.RetryAfter <= 0 {
		return 1
	}
	secs := int(math.Ceil(e.RetryAfter.Seconds()))
	if secs < 1 {
		return 1
	}
	return secs
}

// Config configures global concurrency watermarks and per-tenant QoS fairness.
type Config struct {
	// Disabled turns off QoS admission control entirely.
	Disabled bool
	// MaxInflight caps total concurrent in-flight requests across all classes.
	MaxInflight int
	// BulkShedThreshold is the global concurrency utilization [0, 1] at or
	// above which PriorityBulk requests are shed (default 0.70). Set a negative
	// value (or ExplicitBulkShedThreshold=true with 0) to shed all bulk traffic.
	BulkShedThreshold         float64
	ExplicitBulkShedThreshold bool
	// BackgroundShedThreshold is the global concurrency utilization [0, 1] at
	// or above which PriorityBackground requests are shed (default 0.85).
	BackgroundShedThreshold         float64
	ExplicitBackgroundShedThreshold bool
	// MaxPerTenantInflight caps concurrent in-flight requests for any single
	// tenant so one runaway caller cannot starve others.
	MaxPerTenantInflight int
	// TenantRPS configures the per-tenant token-bucket refill rate (0 disables
	// token-bucket throttling while preserving per-tenant concurrency limits).
	TenantRPS float64
	// TenantBurst configures the per-tenant token-bucket burst capacity.
	TenantBurst int
	// TenantBucketTTL controls eviction of idle per-tenant token buckets.
	TenantBucketTTL time.Duration
	// MaxTenantBuckets bounds the in-memory per-tenant token bucket table to
	// prevent unbounded growth under IP floods (default 16384).
	MaxTenantBuckets int
	// RetryAfter is the minimum Retry-After duration returned on rejections.
	RetryAfter time.Duration
	// HTTPClientIP optionally resolves the proxy-aware client IP key for
	// unauthenticated HTTP requests (e.g. honoring GITSLICE_TRUSTED_PROXIES).
	HTTPClientIP func(*http.Request) string
	// GRPCClientIP optionally resolves the proxy-aware client IP key for
	// unauthenticated gRPC requests (e.g. honoring GITSLICE_TRUSTED_PROXIES).
	GRPCClientIP func(context.Context) string
	// Now optionally overrides time.Now for deterministic tests.
	Now func() time.Time
}

// IsZero reports whether cfg has no explicit fields set.
func (c Config) IsZero() bool {
	return !c.Disabled &&
		c.MaxInflight == 0 &&
		c.BulkShedThreshold == 0 &&
		!c.ExplicitBulkShedThreshold &&
		c.BackgroundShedThreshold == 0 &&
		!c.ExplicitBackgroundShedThreshold &&
		c.MaxPerTenantInflight == 0 &&
		c.TenantRPS == 0 &&
		c.TenantBurst == 0 &&
		c.TenantBucketTTL == 0 &&
		c.MaxTenantBuckets == 0 &&
		c.RetryAfter == 0
}

// DefaultConfig returns production-safe QoS defaults that protect interactive
// traffic under saturation while never flaking normal tests.
func DefaultConfig() Config {
	return Config{
		Disabled:                false,
		MaxInflight:             defaultMaxInflight,
		BulkShedThreshold:       defaultBulkShedThreshold,
		BackgroundShedThreshold: defaultBackgroundShedThreshold,
		MaxPerTenantInflight:    defaultMaxPerTenantInflight,
		TenantRPS:               defaultTenantRPS,
		TenantBurst:             defaultTenantBurst,
		TenantBucketTTL:         defaultTenantBucketTTL,
		MaxTenantBuckets:        defaultMaxTenantBuckets,
		RetryAfter:              defaultRetryAfter,
	}
}

// ConfigFromEnv builds a Config from GITSLICE_QOS_* environment variables.
func ConfigFromEnv() Config {
	cfg := DefaultConfig()
	if os.Getenv("GITSLICE_QOS_DISABLED") == "1" {
		cfg.Disabled = true
	}
	if v, ok := envInt("GITSLICE_QOS_MAX_INFLIGHT"); ok {
		if v > 0 {
			cfg.MaxInflight = v
		} else {
			slog.Warn("ignoring non-positive GITSLICE_QOS_MAX_INFLIGHT", "value", v)
		}
	}
	if v, ok := envFloat("GITSLICE_QOS_BULK_SHED_THRESHOLD"); ok {
		if v >= 0 && v <= 1 {
			cfg.BulkShedThreshold = v
			cfg.ExplicitBulkShedThreshold = true
		} else {
			slog.Warn("ignoring out-of-range GITSLICE_QOS_BULK_SHED_THRESHOLD", "value", v)
		}
	}
	if v, ok := envFloat("GITSLICE_QOS_BACKGROUND_SHED_THRESHOLD"); ok {
		if v >= 0 && v <= 1 {
			cfg.BackgroundShedThreshold = v
			cfg.ExplicitBackgroundShedThreshold = true
		} else {
			slog.Warn("ignoring out-of-range GITSLICE_QOS_BACKGROUND_SHED_THRESHOLD", "value", v)
		}
	}
	if v, ok := envInt("GITSLICE_QOS_MAX_PER_TENANT_INFLIGHT"); ok {
		if v >= 0 {
			cfg.MaxPerTenantInflight = v
		} else {
			slog.Warn("ignoring negative GITSLICE_QOS_MAX_PER_TENANT_INFLIGHT", "value", v)
		}
	}
	if v, ok := envFloat("GITSLICE_QOS_TENANT_RPS"); ok {
		if v >= 0 {
			cfg.TenantRPS = v
		} else {
			slog.Warn("ignoring negative GITSLICE_QOS_TENANT_RPS", "value", v)
		}
	}
	if v, ok := envInt("GITSLICE_QOS_TENANT_BURST"); ok {
		if v >= 0 {
			cfg.TenantBurst = v
		} else {
			slog.Warn("ignoring negative GITSLICE_QOS_TENANT_BURST", "value", v)
		}
	}
	if v, ok := envInt("GITSLICE_QOS_RETRY_AFTER_MS"); ok {
		if v > 0 {
			cfg.RetryAfter = time.Duration(v) * time.Millisecond
		} else {
			slog.Warn("ignoring non-positive GITSLICE_QOS_RETRY_AFTER_MS", "value", v)
		}
	}
	return cfg
}

func envInt(key string) (int, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		slog.Warn("ignoring invalid integer QoS env var", "key", key, "value", raw)
		return 0, false
	}
	return n, true
}

func envFloat(key string) (float64, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		slog.Warn("ignoring invalid float QoS env var", "key", key, "value", raw)
		return 0, false
	}
	return f, true
}

func normalizeConfig(cfg Config) Config {
	if cfg.MaxInflight <= 0 {
		cfg.MaxInflight = defaultMaxInflight
	}
	if cfg.BulkShedThreshold < 0 {
		cfg.BulkShedThreshold = 0
		cfg.ExplicitBulkShedThreshold = true
	} else if cfg.BulkShedThreshold == 0 && !cfg.ExplicitBulkShedThreshold {
		cfg.BulkShedThreshold = defaultBulkShedThreshold
	}
	if cfg.BulkShedThreshold > 1 {
		cfg.BulkShedThreshold = 1
	}
	if cfg.BackgroundShedThreshold < 0 {
		cfg.BackgroundShedThreshold = 0
		cfg.ExplicitBackgroundShedThreshold = true
	} else if cfg.BackgroundShedThreshold == 0 && !cfg.ExplicitBackgroundShedThreshold {
		cfg.BackgroundShedThreshold = defaultBackgroundShedThreshold
	}
	if cfg.BackgroundShedThreshold > 1 {
		cfg.BackgroundShedThreshold = 1
	}
	if cfg.BackgroundShedThreshold < cfg.BulkShedThreshold {
		cfg.BackgroundShedThreshold = cfg.BulkShedThreshold
	}
	if cfg.MaxPerTenantInflight > cfg.MaxInflight {
		cfg.MaxPerTenantInflight = cfg.MaxInflight
	}
	if cfg.TenantRPS > 0 && cfg.TenantBurst <= 0 {
		cfg.TenantBurst = max(1, int(math.Ceil(cfg.TenantRPS)))
	}
	if cfg.TenantBucketTTL <= 0 {
		cfg.TenantBucketTTL = defaultTenantBucketTTL
	}
	if cfg.MaxTenantBuckets <= 0 {
		cfg.MaxTenantBuckets = defaultMaxTenantBuckets
	}
	if cfg.RetryAfter <= 0 {
		cfg.RetryAfter = defaultRetryAfter
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return cfg
}

// Request describes an incoming request evaluated by Controller.Acquire.
type Request struct {
	Priority  Priority
	Tenant    string
	Method    string
	Transport string
}

type tenantBucket struct {
	tokens   float64
	lastSeen time.Time
}

// Controller enforces priority-based concurrency load shedding and per-tenant
// concurrency + token-bucket fairness.
type Controller struct {
	cfg Config

	mu                 sync.Mutex
	inflightTotal      int
	inflightByPriority [3]int
	tenantInflight     map[string]int
	tenantBuckets      map[string]*tenantBucket
	lastSweep          time.Time
}

// New constructs a QoS Controller with cfg (zero-valued thresholds receive
// safe defaults).
func New(cfg Config) *Controller {
	norm := normalizeConfig(cfg)
	return &Controller{
		cfg:            norm,
		tenantInflight: make(map[string]int),
		tenantBuckets:  make(map[string]*tenantBucket),
		lastSweep:      norm.Now(),
	}
}

// Config returns the effective normalized configuration.
func (c *Controller) Config() Config {
	if c == nil {
		return Config{Disabled: true}
	}
	return c.cfg
}

// Lease represents an acquired QoS concurrency slot. Callers MUST invoke
// Release (typically via defer lease.Release()) to return the slot.
// Release is safe to call multiple times or on a nil Lease.
type Lease struct {
	ctrl     *Controller
	priority Priority
	tenant   string
	released atomic.Bool
}

// Release returns the concurrency slot held by l. It is idempotent and safe
// for concurrent or repeated calls.
func (l *Lease) Release() {
	if l == nil || l.ctrl == nil {
		return
	}
	if !l.released.CompareAndSwap(false, true) {
		return
	}
	c := l.ctrl
	c.mu.Lock()
	if c.inflightTotal > 0 {
		c.inflightTotal--
	}
	if l.priority <= PriorityBulk && c.inflightByPriority[l.priority] > 0 {
		c.inflightByPriority[l.priority]--
	}
	if cur := c.tenantInflight[l.tenant]; cur <= 1 {
		delete(c.tenantInflight, l.tenant)
	} else {
		c.tenantInflight[l.tenant] = cur - 1
	}
	metrics.SetQoSInflight(l.priority.String(), c.inflightByPriority[l.priority])
	c.mu.Unlock()
}

// Acquire evaluates global concurrency watermarks and per-tenant fairness for
// req. If admitted, it returns a *Lease whose Release method MUST be deferred.
// If ctx is already canceled, Acquire returns ctx.Err() without consuming slots.
func (c *Controller) Acquire(ctx context.Context, req Request) (*Lease, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if c == nil || c.cfg.Disabled {
		return &Lease{}, nil
	}
	p := req.Priority
	if p > PriorityBulk {
		p = PriorityInteractive
	}
	tenant := strings.TrimSpace(req.Tenant)
	if tenant == "" {
		tenant = "anonymous"
	}

	c.mu.Lock()

	// 1. Global concurrency ceiling & priority watermarks.
	// Floor(max * threshold) reserves the top slots strictly for higher-priority
	// traffic (including MaxInflight=1 reserving the sole slot for interactive).
	if c.inflightTotal >= c.cfg.MaxInflight {
		c.mu.Unlock()
		return nil, c.reject(p, ReasonGlobalCapacity, tenant, c.cfg.RetryAfter, true)
	}
	bulkCap := int(math.Floor(float64(c.cfg.MaxInflight) * c.cfg.BulkShedThreshold))
	if p == PriorityBulk && c.inflightTotal >= bulkCap {
		c.mu.Unlock()
		return nil, c.reject(p, ReasonBulkWatermark, tenant, c.cfg.RetryAfter, true)
	}
	bgCap := int(math.Floor(float64(c.cfg.MaxInflight) * c.cfg.BackgroundShedThreshold))
	if p == PriorityBackground && c.inflightTotal >= bgCap {
		c.mu.Unlock()
		return nil, c.reject(p, ReasonBackgroundWatermark, tenant, c.cfg.RetryAfter, true)
	}

	// 2. Per-tenant concurrency fairness with priority headroom so a tenant's
	// own background/bulk work cannot starve its own interactive requests.
	if c.cfg.MaxPerTenantInflight > 0 {
		curTenant := c.tenantInflight[tenant]
		if curTenant >= c.cfg.MaxPerTenantInflight {
			c.mu.Unlock()
			return nil, c.reject(p, ReasonTenantConcurrency, tenant, c.cfg.RetryAfter, false)
		}
		if p == PriorityBulk {
			tBulkCap := int(math.Floor(float64(c.cfg.MaxPerTenantInflight) * c.cfg.BulkShedThreshold))
			if curTenant >= tBulkCap {
				c.mu.Unlock()
				return nil, c.reject(p, ReasonTenantConcurrency, tenant, c.cfg.RetryAfter, false)
			}
		} else if p == PriorityBackground {
			tBgCap := int(math.Floor(float64(c.cfg.MaxPerTenantInflight) * c.cfg.BackgroundShedThreshold))
			if curTenant >= tBgCap {
				c.mu.Unlock()
				return nil, c.reject(p, ReasonTenantConcurrency, tenant, c.cfg.RetryAfter, false)
			}
		}
	}

	// 3. Per-tenant token-bucket fairness.
	if c.cfg.TenantRPS > 0 {
		now := c.cfg.Now()
		if ok, wait := c.allowTenantTokenLocked(tenant, now); !ok {
			c.mu.Unlock()
			retryAfter := c.cfg.RetryAfter
			if wait > retryAfter {
				retryAfter = wait
			}
			return nil, c.reject(p, ReasonTenantRateLimit, tenant, retryAfter, false)
		}
	}

	// Admit request and update Prometheus gauge under lock so updates stay ordered.
	c.inflightTotal++
	c.inflightByPriority[p]++
	c.tenantInflight[tenant]++
	metrics.SetQoSInflight(p.String(), c.inflightByPriority[p])
	c.mu.Unlock()

	return &Lease{
		ctrl:     c,
		priority: p,
		tenant:   tenant,
	}, nil
}

func (c *Controller) reject(p Priority, reason RejectionReason, tenant string, retryAfter time.Duration, isShed bool) error {
	pLabel := p.String()
	rLabel := string(reason)
	if isShed {
		metrics.IncQoSShed(pLabel, rLabel)
	}
	metrics.IncQoSRejected(pLabel, rLabel)
	return &RejectionError{
		Priority:   p,
		Reason:     reason,
		Tenant:     tenant,
		RetryAfter: retryAfter,
	}
}

func (c *Controller) allowTenantTokenLocked(tenant string, now time.Time) (bool, time.Duration) {
	if now.Sub(c.lastSweep) >= c.cfg.TenantBucketTTL {
		for k, b := range c.tenantBuckets {
			if now.Sub(b.lastSeen) >= c.cfg.TenantBucketTTL {
				delete(c.tenantBuckets, k)
			}
		}
		c.lastSweep = now
	}
	b, ok := c.tenantBuckets[tenant]
	if !ok {
		if len(c.tenantBuckets) >= c.cfg.MaxTenantBuckets {
			c.evictTenantBucketsLocked(now)
		}
		b = &tenantBucket{
			tokens:   float64(c.cfg.TenantBurst),
			lastSeen: now,
		}
		c.tenantBuckets[tenant] = b
	} else {
		elapsed := now.Sub(b.lastSeen).Seconds()
		if elapsed > 0 {
			b.tokens += elapsed * c.cfg.TenantRPS
			if maxTokens := float64(c.cfg.TenantBurst); b.tokens > maxTokens {
				b.tokens = maxTokens
			}
		}
		b.lastSeen = now
	}
	if b.tokens < 1.0 {
		deficit := 1.0 - b.tokens
		wait := time.Duration(math.Ceil((deficit / c.cfg.TenantRPS) * float64(time.Second)))
		return false, wait
	}
	b.tokens -= 1.0
	return true, 0
}

// evictTenantBucketsLocked keeps tenantBuckets strictly bounded in O(1)
// amortized time by sampling entries rather than scanning huge tables on every
// new anonymous IP.
func (c *Controller) evictTenantBucketsLocked(now time.Time) {
	const sampleBudget = 64
	checked := 0
	var oldestKey string
	var oldestTime time.Time
	evicted := false
	for k, b := range c.tenantBuckets {
		if now.Sub(b.lastSeen) >= c.cfg.TenantBucketTTL {
			delete(c.tenantBuckets, k)
			evicted = true
		} else if oldestKey == "" || b.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = b.lastSeen
		}
		checked++
		if checked >= sampleBudget {
			break
		}
	}
	if !evicted && oldestKey != "" {
		delete(c.tenantBuckets, oldestKey)
	}
}

// normalizeIPTenantKey collapses IPv6 addresses to their /64 prefix so an IPv6
// flood across addresses in one /64 shares a single bucket.
func normalizeIPTenantKey(rawHost string) string {
	host := strings.TrimSpace(rawHost)
	if host == "" {
		return "anonymous"
	}
	if strings.HasPrefix(host, "subject:") {
		return host
	}
	host = strings.TrimPrefix(host, "ip:")
	if idx := strings.IndexByte(host, '%'); idx >= 0 {
		host = host[:idx]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return "ip:" + host
	}
	addr = addr.Unmap()
	if addr.Is6() {
		if prefix, err := addr.Prefix(64); err == nil {
			return "ip:" + prefix.Masked().String()
		}
	}
	return "ip:" + addr.String()
}

// Snapshot summarizes current QoS utilization for diagnostics and tests.
type Snapshot struct {
	TotalInflight int
	Interactive   int
	Background    int
	Bulk          int
	ActiveTenants int
}

// Stats returns a point-in-time snapshot of active QoS concurrency.
func (c *Controller) Stats() Snapshot {
	if c == nil {
		return Snapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return Snapshot{
		TotalInflight: c.inflightTotal,
		Interactive:   c.inflightByPriority[PriorityInteractive],
		Background:    c.inflightByPriority[PriorityBackground],
		Bulk:          c.inflightByPriority[PriorityBulk],
		ActiveTenants: len(c.tenantInflight),
	}
}
