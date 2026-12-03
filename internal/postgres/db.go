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

	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/sqldb"
)

const (
	defaultDBMaxOpenConns = 32
	defaultDBMaxIdleConns = 16
	publishPoolConns      = 2
)

type DB struct {
	dialect       sqldb.Dialect
	db            *sql.DB
	publishDB     *sql.DB
	auth          *AuthStore
	blobs         *BlobStore
	repository    *RepositoryStore
	slices        *SliceStore
	changesets    *ChangesetStore
	agents        *AgentStore
	checks        *CheckStore
	events        *EventStore
	automations   *AutomationStore
	feedback      *FeedbackStore
	blames        *BlameStore
	mirrors       *GitMirrorStore
	packedObjects *PackedObjectStore
	leases        *LeaseStore
}

func Open(ctx context.Context, databaseURL string) (*DB, error) {
	return OpenWithDialect(ctx, defaultDialect, databaseURL)
}

// OpenWithDialect opens a metadata database using the supplied sqldb.Dialect
// and its configured database/sql driver.
func OpenWithDialect(ctx context.Context, dialect sqldb.Dialect, databaseURL string) (*DB, error) {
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
	if maxConns >= publishPoolConns*2 {
		frontendConns = maxConns - publishPoolConns
		pdb, err := sql.Open(driverName, databaseURL)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		pdb.SetMaxOpenConns(publishPoolConns)
		pdb.SetMaxIdleConns(publishPoolConns)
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
	registerDBDialect(db, dialect)
	if publishDB != nil {
		registerDBDialect(publishDB, dialect)
	}
	postgres := &DB{dialect: dialect, db: db, publishDB: publishDB}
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
	if d.publishDB != nil && d.publishDB != d.db {
		unregisterDBDialect(d.publishDB)
		if err := d.publishDB.Close(); err != nil {
			firstErr = err
		}
	}
	unregisterDBDialect(d.db)
	if err := d.db.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// SQLDB exposes the underlying database pool for infrastructure helpers such
// as cluster signaling and distributed rate limiting.
func (d *DB) SQLDB() *sql.DB {
	return d.db
}

// PingContext verifies database connectivity (used by readiness probes).
func (d *DB) PingContext(ctx context.Context) error {
	return d.db.PingContext(ctx)
}

func (d *DB) SetTreeStore(trees *treestore.Store) {
	d.auth.trees = trees
	d.repository.trees = trees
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

// Blames returns the blame snapshot store (design/27_blame.md).
func (d *DB) Blames() *BlameStore {
	return d.blames
}

// GitMirrors returns the slice Git mirror store (design/35_git_mirrors.md).
func (d *DB) GitMirrors() *GitMirrorStore {
	return d.mirrors
}

// Feedback returns the feedback store (design/25_feedback.md).
func (d *DB) Feedback() *FeedbackStore {
	return d.feedback
}

// PackedObjects returns the Postgres byte-range index for packed object storage.
func (d *DB) PackedObjects() *PackedObjectStore {
	return d.packedObjects
}

// Coordinator returns the Postgres-backed singleton worker lease coordinator.
func (d *DB) Coordinator() *LeaseStore {
	return d.leases
}

func (d *DB) initStores() {
	d.auth = &AuthStore{db: d.db}
	d.blobs = &BlobStore{db: d.db}
	d.repository = &RepositoryStore{db: d.db}
	d.slices = &SliceStore{db: d.db}
	d.changesets = &ChangesetStore{
		db:         d.db,
		publishDB:  d.publishDB,
		repository: d.repository,
		slices:     d.slices,
	}
	d.agents = &AgentStore{db: d.db}
	d.checks = &CheckStore{db: d.db}
	d.events = &EventStore{db: d.db}
	d.automations = &AutomationStore{db: d.db}
	d.feedback = &FeedbackStore{db: d.db}
	d.blames = &BlameStore{db: d.db}
	d.mirrors = &GitMirrorStore{db: d.db}
	d.packedObjects = &PackedObjectStore{db: d.db, writeDB: d.publishDB}
	d.leases = &LeaseStore{db: d.db}
}
