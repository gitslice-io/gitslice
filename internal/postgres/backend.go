package postgres

import (
	"context"
	"time"

	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/internal/clusterbus"
	"gitslice.io/gitslice/internal/ratelimit"
	"gitslice.io/gitslice/internal/secretbox"
	"gitslice.io/gitslice/internal/storage"
)

func init() {
	storage.RegisterDriver(storage.DefaultDriver, OpenBackend)
}

// OpenBackend opens a PostgreSQL database and returns it as a backend-agnostic
// storage.Backend.
func OpenBackend(ctx context.Context, databaseURL string) (storage.Backend, error) {
	db, err := Open(ctx, databaseURL)
	if err != nil {
		return nil, err
	}
	return db.Backend(), nil
}

// Backend wraps *DB so it satisfies storage.Backend (and, for PostgreSQL,
// storage.ClusterBusProvider) without breaking callers that depend on concrete
// *postgres store types.
func (d *DB) Backend() storage.Backend {
	base := &backendAdapter{DB: d}
	if d.Dialect().Name() == storage.DefaultDriver {
		return &postgresBackendAdapter{backendAdapter: base}
	}
	return base
}

// SetSecretsBox configures the encryption box used by slice secret and
// per-user credential operations.
func (d *DB) SetSecretsBox(box *secretbox.Box) {
	if d == nil {
		return
	}
	if d.slices != nil {
		d.slices.Secrets = box
	}
	if d.auth != nil {
		d.auth.Secrets = box
	}
}

type backendAdapter struct {
	*DB
}

type postgresBackendAdapter struct {
	*backendAdapter
}

func (b *backendAdapter) Driver() string { return b.DB.Dialect().Name() }

func (b *backendAdapter) Auth() storage.AuthStore                   { return b.DB.Auth() }
func (b *backendAdapter) Blobs() storage.BlobStore                  { return b.DB.Blobs() }
func (b *backendAdapter) Repository() storage.RepositoryStore       { return b.DB.Repository() }
func (b *backendAdapter) Slices() storage.SliceStore                { return b.DB.Slices() }
func (b *backendAdapter) Changesets() storage.BackendChangesetStore { return b.DB.Changesets() }
func (b *backendAdapter) Agents() storage.AgentStore                { return b.DB.Agents() }
func (b *backendAdapter) Checks() storage.CheckStore                { return b.DB.Checks() }
func (b *backendAdapter) Automations() storage.AutomationStore      { return b.DB.Automations() }
func (b *backendAdapter) Events() storage.EventStore                { return b.DB.Events() }
func (b *backendAdapter) Blames() storage.BlameStore                { return b.DB.Blames() }
func (b *backendAdapter) GitMirrors() storage.GitMirrorStore        { return b.DB.GitMirrors() }
func (b *backendAdapter) Feedback() storage.FeedbackStore           { return b.DB.Feedback() }
func (b *backendAdapter) PackedObjects() packed.Index               { return b.DB.PackedObjects() }
func (b *backendAdapter) Coordinator() storage.LeaseCoordinator     { return b.DB.Coordinator() }

func (b *backendAdapter) NewRateLimiter(prefix string, ratePerSec float64, burst int, ttl time.Duration) ratelimit.QuotaLimiter {
	return b.DB.NewRateLimiter(prefix, ratePerSec, burst, ttl)
}

func (b *postgresBackendAdapter) NewClusterBus(databaseURL, channel, origin string) (clusterbus.Bus, error) {
	return clusterbus.NewPostgres(b.DB.SQLDB(), databaseURL, clusterbus.PostgresOptions{
		Channel: channel,
		Origin:  origin,
	})
}
