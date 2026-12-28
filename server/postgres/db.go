package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/internal/sqldb"
)

const (
	defaultDBMaxOpenConns = 32
	defaultDBMaxIdleConns = 16
	publishPoolConns      = 4
	maxPublishPoolConns   = 16
)

// DBOptions configures optional database pool settings when opening a DB.
type DBOptions struct {
	// ReadDatabaseURL optionally points to a read replica for lag-tolerant
	// read-only queries (GITSLICE_READ_DATABASE_URL). When empty, all reads
	// reuse the primary pool.
	ReadDatabaseURL string
	// ReadMaxOpenConns caps open connections on the read-replica pool
	// (GITSLICE_READ_DB_MAX_OPEN_CONNS). When non-positive, falls back to
	// GITSLICE_READ_DB_MAX_OPEN_CONNS or defaultDBMaxOpenConns.
	ReadMaxOpenConns int
	// PerAccountRefs initializes newly created accounts with an isolated
	// refs/accounts/<account>/main ref (GITSLICE_PER_ACCOUNT_REFS).
	PerAccountRefs bool
	// FreezeGlobalRef rejects mutating operations targeting physical
	// refs/global/main (GITSLICE_FREEZE_GLOBAL_REF).
	FreezeGlobalRef bool
}

type DB struct {
	dialect        sqldb.Dialect
	db             *sql.DB
	readPool       *sql.DB
	publishDB      *sql.DB
	perAccountRefs bool
	globalFreeze   *globalRefFreezeState
	auth           *AuthStore
	blobs          *BlobStore
	repository     *RepositoryStore
	slices         *SliceStore
	changesets     *ChangesetStore
	agents         *AgentStore
	checks         *CheckStore
	events         *EventStore
	domainEvents   *DomainEventStore
	automations    *AutomationStore
	issues         *IssueStore
	releases       *ReleaseStore
	codeIntel      *CodeIntelStore
	notifications  *NotificationStore
	caches         *CacheStore
	projectors     *ProjectorStore
	landQueue      *LandQueueStore
	blames         *BlameStore
	mirrors        *GitMirrorStore
	packedObjects  *PackedObjectStore
	leases         *LeaseStore
	logObjects     objectstore.Store
}

func Open(ctx context.Context, databaseURL string) (*DB, error) {
	return OpenWithDialectAndOptions(ctx, defaultDialect, databaseURL, DBOptions{})
}

// OpenWithOptions opens a PostgreSQL metadata database with optional pool
// configuration such as a read-replica connection pool.
func OpenWithOptions(ctx context.Context, databaseURL string, opts DBOptions) (*DB, error) {
	return OpenWithDialectAndOptions(ctx, defaultDialect, databaseURL, opts)
}

// OpenWithDialect opens a metadata database using the supplied sqldb.Dialect
// and its configured database/sql driver.
func OpenWithDialect(ctx context.Context, dialect sqldb.Dialect, databaseURL string) (*DB, error) {
	return OpenWithDialectAndOptions(ctx, dialect, databaseURL, DBOptions{})
}

// OpenWithDialectAndOptions opens a metadata database using the supplied
// sqldb.Dialect and optional pool settings (including an optional read replica).
func OpenWithDialectAndOptions(ctx context.Context, dialect sqldb.Dialect, databaseURL string, opts DBOptions) (*DB, error) {
	if dialect == nil {
		dialect = defaultDialect
	}
	if databaseURL == "" {
		return nil, fmt.Errorf("database URL is required")
	}
	driverName := dialect.DriverName()
	db, err := sql.Open(driverName, databaseURL)
	if err != nil {
		return nil, err
	}
	maxConns := defaultDBMaxOpenConns
	if raw := strings.TrimSpace(os.Getenv("GITSLICE_DB_MAX_OPEN_CONNS")); raw != "" {
		if parsed, parseErr := strconv.Atoi(raw); parseErr == nil && parsed > 0 {
			maxConns = parsed
		}
	}
	frontendConns := maxConns
	var publishDB *sql.DB
	if maxConns >= 4 {
		pubConns := min(max(publishPoolConns, maxConns*3/8), maxPublishPoolConns)
		if pubConns > maxConns/2 {
			pubConns = maxConns / 2
		}
		frontendConns = maxConns - pubConns
		pdb, err := sql.Open(driverName, databaseURL)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		pdb.SetMaxOpenConns(pubConns)
		pdb.SetMaxIdleConns(min(pubConns, defaultDBMaxIdleConns))
		pdb.SetConnMaxIdleTime(2 * time.Minute)
		pdb.SetConnMaxLifetime(30 * time.Minute)
		if err := pdb.PingContext(ctx); err != nil {
			_ = pdb.Close()
			_ = db.Close()
			return nil, err
		}
		publishDB = pdb
	}
	db.SetMaxOpenConns(frontendConns)
	db.SetMaxIdleConns(min(frontendConns, defaultDBMaxIdleConns))
	db.SetConnMaxIdleTime(2 * time.Minute)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		if publishDB != nil {
			_ = publishDB.Close()
		}
		_ = db.Close()
		return nil, err
	}
	var readPool *sql.DB
	if readURL := strings.TrimSpace(opts.ReadDatabaseURL); readURL != "" {
		readMaxConns := opts.ReadMaxOpenConns
		if readMaxConns <= 0 {
			readMaxConns = defaultDBMaxOpenConns
			if raw := strings.TrimSpace(os.Getenv("GITSLICE_READ_DB_MAX_OPEN_CONNS")); raw != "" {
				if parsed, parseErr := strconv.Atoi(raw); parseErr == nil && parsed > 0 {
					readMaxConns = parsed
				}
			}
		}
		rdb, err := sql.Open(driverName, readURL)
		if err != nil {
			if publishDB != nil {
				_ = publishDB.Close()
			}
			_ = db.Close()
			return nil, err
		}
		rdb.SetMaxOpenConns(readMaxConns)
		rdb.SetMaxIdleConns(min(readMaxConns, defaultDBMaxIdleConns))
		rdb.SetConnMaxIdleTime(2 * time.Minute)
		rdb.SetConnMaxLifetime(30 * time.Minute)
		// Validate replica connectivity once at startup; never ping on a timer
		// while idle so scale-to-zero / Idle-When-Unused stays intact.
		if err := rdb.PingContext(ctx); err != nil {
			_ = rdb.Close()
			if publishDB != nil {
				_ = publishDB.Close()
			}
			_ = db.Close()
			return nil, fmt.Errorf("read replica ping: %w", err)
		}
		readPool = rdb
	}
	registerDBDialect(db, dialect)
	if publishDB != nil {
		registerDBDialect(publishDB, dialect)
	}
	if readPool != nil {
		registerDBDialect(readPool, dialect)
	}
	postgres := &DB{
		dialect:        dialect,
		db:             db,
		readPool:       readPool,
		publishDB:      publishDB,
		perAccountRefs: opts.PerAccountRefs,
		globalFreeze:   newGlobalRefFreezeState(opts.FreezeGlobalRef),
	}
	postgres.initStores()
	return postgres, nil
}

// Dialect returns the active SQL dialect configured for this DB instance.
func (d *DB) Dialect() sqldb.Dialect {
	if d == nil || d.dialect == nil {
		return defaultDialect
	}
	return d.dialect
}

func (d *DB) Close() error {
	var firstErr error
	if d.readPool != nil && d.readPool != d.db {
		unregisterDBDialect(d.readPool)
		if err := d.readPool.Close(); err != nil {
			firstErr = err
		}
	}
	if d.publishDB != nil && d.publishDB != d.db {
		unregisterDBDialect(d.publishDB)
		if err := d.publishDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	unregisterDBDialect(d.db)
	if err := d.db.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// SQLDB exposes the underlying primary database pool for infrastructure helpers
// such as cluster signaling and distributed rate limiting.
func (d *DB) SQLDB() *sql.DB {
	return d.db
}

// ReadSQLDB exposes the read-replica pool when configured, or the primary pool
// otherwise.
//
// Read-replica routing policy (readDB()):
//   - Routed to readDB() with primary fallback on replica miss (append-only or
//     monotonic lookups that may follow a primary GetRef/publish and must not
//     fail under async replication lag; zero primary load on normal replica hits):
//   - PackedObjectStore: Lookup (fallback on sql.ErrNoRows).
//   - RepositoryStore: GetCommit (fallback on ErrNotFound), GetCommits
//     (fallback for missing IDs only), RootTreeForCommit / rootTreeIDForCommit
//     (fallback on ErrNotFound), HasCommitWithRootTree (fallback when !exists),
//     ListCommitChain (fallback when stopCommitID is missed or ErrNotFound),
//     CommitAncestry (fallback on ErrNotFound).
//   - Routed to readDB() directly (lag-tolerant derived/browsing reads):
//   - RepositoryStore: ListCommitPage*, ResolveCommitCandidates, FileChanges,
//     CurrentPathEntitiesByPrefixes*, CurrentPathEntitiesByPaths,
//     materializedHeadCommit/materializedPathEntryAt (self-validates commitID
//     and falls back to tree), GitImportsForCommits.
//   - BlameStore: BlameSnapshots.
//   - BlobStore: ListMissingGitBlobIDs.
//   - SliceStore: ListSorted (list/listSortedKeyset + hydration), ListDefinitionVersions.
//   - AuthStore: GetAccountProfile (UpdateAccountProfile reads back from primary).
//   - CheckStore: ListDaemonCheckRunsSince (runner throughput & latency rollups).
//   - Always kept on primary db (or publishDB) for strict read-your-own-write
//     and linearizability:
//   - All writes, mutations, transactions with locks, and Migrate.
//   - RepositoryStore.GetRef and ChangesetsForCommits.
//   - AuthStore sessions, API keys, roles, memberships, invitations, agents, org writes.
//   - ChangesetStore (submit, publish, conflict checks, path heads, stacks, outbox).
//   - SliceStore.Resolve, Get, CoveringIDsByPath, secrets, members, tags.
//   - BlobStore upload/validation lookups (GetByID*, GetByContentHash, SliceAssociations).
//   - AgentStore, CheckStore, EventStore, AutomationStore, IssueStore,
//     GitMirrorStore, LeaseStore, RateLimiter, and GC.
func (d *DB) ReadSQLDB() *sql.DB {
	return d.readDB()
}

func (d *DB) readDB() *sql.DB {
	if d.readPool != nil {
		return d.readPool
	}
	return d.db
}

// PingContext verifies database connectivity (used by readiness probes).
func (d *DB) PingContext(ctx context.Context) error {
	return d.db.PingContext(ctx)
}

func (d *DB) SetTreeStore(trees *treestore.Store) {
	d.auth.trees = trees
	d.repository.setTreeStore(trees)
	d.changesets.trees = trees
}

func (d *DB) Auth() *AuthStore {
	return d.auth
}

func (d *DB) Blobs() *BlobStore {
	return d.blobs
}

func (d *DB) Repository() *RepositoryStore {
	return d.repository
}

func (d *DB) Slices() *SliceStore {
	return d.slices
}

func (d *DB) Changesets() *ChangesetStore {
	return d.changesets
}

func (d *DB) Agents() *AgentStore {
	return d.agents
}

func (d *DB) Checks() *CheckStore {
	return d.checks
}

// Triggers returns the trigger run store (design/34_triggers.md).
func (d *DB) Automations() *AutomationStore {
	return d.automations
}

// Events returns the event log store used by triggers and Git mirrors.
func (d *DB) Events() *EventStore {
	return d.events
}

// DomainEvents returns the monotonically sequenced domain event store.
func (d *DB) DomainEvents() *DomainEventStore {
	return d.domainEvents
}

// Blames returns the blame snapshot store (design/27_blame.md).
func (d *DB) Blames() *BlameStore {
	return d.blames
}

// GitMirrors returns the slice Git mirror store (design/35_git_mirrors.md).
func (d *DB) GitMirrors() *GitMirrorStore {
	return d.mirrors
}

// Issues returns the slice-scoped issue tracker store.
func (d *DB) Issues() *IssueStore {
	return d.issues
}

// Releases returns the slice-scoped releases and assets store.
func (d *DB) Releases() *ReleaseStore {
	return d.releases
}

// CodeIntel returns the slice-scoped SCIP code intelligence index store.
func (d *DB) CodeIntel() *CodeIntelStore {
	return d.codeIntel
}

// Notifications returns the inbox notifications store.
func (d *DB) Notifications() *NotificationStore {
	return d.notifications
}

// Caches returns the warm build-cache snapshot metadata store (RFC 45).
func (d *DB) Caches() *CacheStore {
	return d.caches
}

// Projectors returns the FileProjector commit-head checkpoint store.
func (d *DB) Projectors() *ProjectorStore {
	return d.projectors
}

// LandQueue returns the durable speculative land queue store.
func (d *DB) LandQueue() *LandQueueStore {
	return d.landQueue
}

// PackedObjects returns the Postgres byte-range index for packed object storage.
func (d *DB) PackedObjects() *PackedObjectStore {
	return d.packedObjects
}

// Coordinator returns the Postgres-backed singleton worker lease coordinator.
func (d *DB) Coordinator() *LeaseStore {
	return d.leases
}

// SetPerAccountRefs enables or disables automatic per-account ref provisioning
// on newly created accounts.
func (d *DB) SetPerAccountRefs(enabled bool) {
	if d == nil {
		return
	}
	d.perAccountRefs = enabled
	if d.auth != nil {
		d.auth.perAccountRefs = enabled
	}
}

// SetFreezeGlobalRef enables or disables the read-only write freeze on
// physical refs/global/main across all stores attached to this DB instance.
func (d *DB) SetFreezeGlobalRef(enabled bool) {
	if d == nil {
		return
	}
	if d.globalFreeze == nil {
		d.globalFreeze = newGlobalRefFreezeState(enabled)
	} else {
		d.globalFreeze.set(enabled)
	}
}

// FreezeGlobalRef reports whether writes to physical refs/global/main are frozen.
func (d *DB) FreezeGlobalRef() bool {
	return d != nil && d.globalFreeze.isEnabled()
}

// GlobalRefFreezeRejections returns the cumulative count of writes rejected by
// the global ref freeze on this DB instance.
func (d *DB) GlobalRefFreezeRejections() int64 {
	if d == nil {
		return 0
	}
	return d.globalFreeze.rejectionCount()
}

func (d *DB) initStores() {
	if d.globalFreeze == nil {
		d.globalFreeze = newGlobalRefFreezeState(false)
	}
	d.leases = &LeaseStore{db: d.db}
	d.auth = &AuthStore{db: d.db, readPool: d.readPool, perAccountRefs: d.perAccountRefs, globalFreeze: d.globalFreeze}
	d.blobs = &BlobStore{db: d.db, readPool: d.readPool}
	d.repository = &RepositoryStore{db: d.db, readPool: d.readPool, leases: d.leases, globalFreeze: d.globalFreeze}
	d.slices = &SliceStore{db: d.db, readPool: d.readPool}
	d.changesets = &ChangesetStore{
		db:           d.db,
		readPool:     d.readPool,
		publishDB:    d.publishDB,
		objects:      d.logObjects,
		repository:   d.repository,
		slices:       d.slices,
		leases:       d.leases,
		globalFreeze: d.globalFreeze,
	}
	d.agents = &AgentStore{db: d.db}
	d.checks = &CheckStore{db: d.db, readPool: d.readPool, objects: d.logObjects}
	d.events = &EventStore{db: d.db}
	d.domainEvents = &DomainEventStore{db: d.db}
	d.automations = &AutomationStore{db: d.db, objects: d.logObjects}
	d.issues = &IssueStore{db: d.db, readPool: d.readPool}
	d.releases = &ReleaseStore{db: d.db, readPool: d.readPool}
	d.codeIntel = &CodeIntelStore{db: d.db, readPool: d.readPool}
	d.notifications = &NotificationStore{db: d.db}
	d.caches = &CacheStore{db: d.db, readPool: d.readPool}
	d.projectors = &ProjectorStore{db: d.db}
	d.landQueue = &LandQueueStore{db: d.db, readPool: d.readPool, globalFreeze: d.globalFreeze}
	d.blames = &BlameStore{db: d.db, readPool: d.readPool, objects: d.logObjects}
	d.mirrors = &GitMirrorStore{db: d.db}
	d.packedObjects = &PackedObjectStore{db: d.db, readPool: d.readPool, writeDB: d.publishDB}
}
