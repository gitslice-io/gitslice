package storage

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/ratelimit"
	"gitslice.io/gitslice/server/internal/secretbox"
)

// DefaultDriver is the metadata database driver used when GITSLICE_DATABASE_DRIVER is unset.
const DefaultDriver = "postgres"

// ObjectReader reads byte ranges from the object store during GC and integrity checks.
type ObjectReader interface {
	Get(context.Context, string, int64, int64) (io.ReadCloser, error)
}

// GCReport summarizes objects that are unreachable from live roots.
// It is advisory only; nothing is deleted.
type GCReport struct {
	Roots                      GCRoots  `json:"roots"`
	BlobCount                  int      `json:"blob_count"`
	ReachableBlobCount         int      `json:"reachable_blob_count"`
	ReachableTreeCount         int      `json:"reachable_tree_count"`
	OrphanBlobs                []string `json:"orphan_blobs"`
	OrphanBlobCount            int      `json:"orphan_blob_count"`
	OrphanTreeNodes            []string `json:"orphan_tree_nodes"`
	OrphanTreeCount            int      `json:"orphan_tree_count"`
	TreeNodeEnumerationLimited bool     `json:"tree_node_enumeration_limited"`
	AbandonedPatchsets         []string `json:"abandoned_patchsets"`
	AbandonedPatchsetCount     int      `json:"abandoned_patchset_count"`
	Notes                      []string `json:"notes,omitempty"`
}

// GCRoots counts live reachability roots inspected by ReportUnreachable.
type GCRoots struct {
	Refs           int `json:"refs"`
	LiveChangesets int `json:"live_changesets"`
	PendingPublish int `json:"pending_publish"`
}

// GCOptions configures advisory unreachable-object reporting.
type GCOptions struct {
	SampleLimit int
}

// BackendChangesetStore extends ChangesetStore with derived-index maintenance
// and async publisher wakeup registration.
type BackendChangesetStore interface {
	ChangesetStore
	DerivedIndexStore
	SetPendingPublishListener(fn func())
}

// PublishRevertedNotifier is optionally implemented by ChangesetStore backends
// to notify live watch hubs when async publish reverts one or more
// pending_publish changesets back to draft.
type PublishRevertedNotifier interface {
	SetPublishRevertedListener(fn func(changesetIDs []string))
}

// Backend is the unified metadata database contract used by the server and
// admin CLI. Concrete drivers (PostgreSQL today, TiDB/Spanner in the future)
// implement this interface and register themselves via RegisterDriver.
type Backend interface {
	Driver() string
	Migrate(ctx context.Context) error
	PingContext(ctx context.Context) error
	Close() error

	SetTreeStore(trees *treestore.Store)
	SetSecretsBox(box *secretbox.Box)

	Auth() AuthStore
	Blobs() BlobStore
	Repository() RepositoryStore
	Slices() SliceStore
	Changesets() BackendChangesetStore
	Agents() AgentStore
	Checks() CheckStore
	Automations() AutomationStore
	Events() EventStore
	DomainEvents() DomainEventStore
	Blames() BlameStore
	GitMirrors() GitMirrorStore
	Issues() IssueStore
	Releases() ReleaseStore
	CodeIntel() CodeIntelStore
	Notifications() NotificationStore
	Caches() CacheStore
	Projectors() ProjectorStore
	LandQueue() LandQueueStore
	PackedObjects() packed.Index
	Coordinator() LeaseCoordinator

	NewRateLimiter(prefix string, ratePerSec float64, burst int, ttl time.Duration) ratelimit.QuotaLimiter
	ReportUnreachable(ctx context.Context, objects ObjectReader, opts GCOptions) (GCReport, error)
}

// ClusterBusProvider is optionally implemented by storage backends that supply
// a native cross-replica signaling bus (for example PostgreSQL LISTEN/NOTIFY).
// Backends that do not implement it degrade cleanly to DB polling or an
// external bus.
type ClusterBusProvider interface {
	NewClusterBus(databaseURL, channel, origin string) (clusterbus.Bus, error)
}

// OpenOptions configures optional database pool behavior such as a
// read-replica connection pool.
type OpenOptions struct {
	// ReadDatabaseURL optionally points to a read replica for lag-tolerant
	// read-only queries. When empty, all queries use the primary pool.
	ReadDatabaseURL string
	// ReadMaxOpenConns caps open connections on the read-replica pool when
	// ReadDatabaseURL is set. Zero uses the backend default.
	ReadMaxOpenConns int
	// PerAccountRefs initializes newly created accounts with an isolated
	// refs/accounts/<account>/main ref (GITSLICE_PER_ACCOUNT_REFS).
	PerAccountRefs bool
	// FreezeGlobalRef rejects mutating operations targeting physical
	// refs/global/main while preserving historical reads and derived-index
	// maintenance (GITSLICE_FREEZE_GLOBAL_REF).
	FreezeGlobalRef bool
}

// OpenFunc opens a metadata storage backend from a driver-specific DSN/URL.
type OpenFunc func(ctx context.Context, databaseURL string) (Backend, error)

// OpenWithOptionsFunc opens a metadata storage backend from a driver-specific
// DSN/URL and optional pool configuration.
type OpenWithOptionsFunc func(ctx context.Context, databaseURL string, opts OpenOptions) (Backend, error)

var (
	driversMu sync.RWMutex
	drivers   = map[string]OpenWithOptionsFunc{}
)

// NormalizeDriver returns the canonical lowercase driver name, defaulting to
// DefaultDriver when empty.
func NormalizeDriver(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return DefaultDriver
	}
	return name
}

// InferDriver resolves the effective driver name from an explicit driver
// setting or, when empty, from the database URL scheme (mysql://, tidb://,
// postgres://, postgresql://), falling back to DefaultDriver.
func InferDriver(driver, databaseURL string) string {
	driver = strings.ToLower(strings.TrimSpace(driver))
	if driver != "" {
		return driver
	}
	lowerURL := strings.ToLower(strings.TrimSpace(databaseURL))
	switch {
	case strings.HasPrefix(lowerURL, "mysql://"):
		return "mysql"
	case strings.HasPrefix(lowerURL, "tidb://"):
		return "tidb"
	case strings.HasPrefix(lowerURL, "postgres://"), strings.HasPrefix(lowerURL, "postgresql://"):
		return "postgres"
	default:
		return DefaultDriver
	}
}

// RegisterDriver registers a storage backend opener by driver name.
func RegisterDriver(name string, open OpenFunc) {
	if open == nil {
		panic("storage: driver opener must not be nil")
	}
	RegisterDriverWithOptions(name, func(ctx context.Context, databaseURL string, _ OpenOptions) (Backend, error) {
		return open(ctx, databaseURL)
	})
}

// RegisterDriverWithOptions registers a storage backend opener that accepts
// optional pool configuration such as a read-replica URL.
func RegisterDriverWithOptions(name string, open OpenWithOptionsFunc) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		panic("storage: driver name must not be empty")
	}
	if open == nil {
		panic("storage: driver opener must not be nil")
	}
	driversMu.Lock()
	defer driversMu.Unlock()
	drivers[name] = open
}

// HasDriver reports whether driver (or DefaultDriver when empty) is registered.
func HasDriver(driver string) bool {
	name := NormalizeDriver(driver)
	driversMu.RLock()
	_, ok := drivers[name]
	driversMu.RUnlock()
	return ok
}

// RegisteredDrivers returns the sorted list of registered driver names.
func RegisteredDrivers() []string {
	driversMu.RLock()
	out := make([]string, 0, len(drivers))
	for name := range drivers {
		out = append(out, name)
	}
	driversMu.RUnlock()
	sort.Strings(out)
	return out
}

// Open opens a metadata storage backend using the named registered driver
// (or infers the driver from databaseURL when driver is empty).
func Open(ctx context.Context, driver, databaseURL string) (Backend, error) {
	return OpenWithOptions(ctx, driver, databaseURL, OpenOptions{})
}

// OpenWithOptions opens a metadata storage backend with additional pool
// options using the named registered driver (or inferred from databaseURL).
func OpenWithOptions(ctx context.Context, driver, databaseURL string, opts OpenOptions) (Backend, error) {
	name := InferDriver(driver, databaseURL)
	driversMu.RLock()
	opener, ok := drivers[name]
	driversMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("storage: unknown database driver %q (registered: %s)", name, strings.Join(RegisteredDrivers(), ", "))
	}
	return opener(ctx, databaseURL, opts)
}
