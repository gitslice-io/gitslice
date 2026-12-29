package server

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"gitslice.io/gitslice/core/objectstore/cache"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/objectstore/latency"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/internal/metrics"
	"gitslice.io/gitslice/server/internal/objectstore/diskcache"
	"gitslice.io/gitslice/server/internal/objectstore/overlay"
	"gitslice.io/gitslice/server/internal/objectstore/r2"
	"gitslice.io/gitslice/server/internal/objectstore/resilient"
	"gitslice.io/gitslice/server/internal/secretbox"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
)

type infra struct {
	db                    storage.Backend
	rawObjectStore        service.ObjectStore
	uncachedObjectStore   service.ObjectStore
	diskCachedObjectStore service.ObjectStore
	objectStore           service.ObjectStore
	treeStore             *treestore.Store
	secrets               *secretbox.Box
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
	metrics.SetGlobalRefFreezeEnabled(cfg.Storage.FreezeGlobalRef)
	slog.Info(
		"configured account ref policy",
		"per_account_refs", cfg.Storage.PerAccountRefs,
		"freeze_global_ref", cfg.Storage.FreezeGlobalRef,
	)
	db, err := storage.OpenWithOptions(ctx, cfg.Storage.DatabaseDriver, cfg.Storage.DatabaseURL, storage.OpenOptions{
		ReadDatabaseURL:  cfg.Storage.ReadDatabaseURL,
		ReadMaxOpenConns: cfg.Storage.ReadMaxOpenConns,
		PerAccountRefs:   cfg.Storage.PerAccountRefs,
		FreezeGlobalRef:  cfg.Storage.FreezeGlobalRef,
	})
	if err != nil {
		return nil, err
	}
	if overlayDir := strings.TrimSpace(cfg.Storage.ObjectStoreOverlayDir); overlayDir != "" {
		if strings.TrimSpace(cfg.Storage.ExpectedDatabase) == "" {
			_ = db.Close()
			return nil, fmt.Errorf("staging object overlay requires -expected-database to guard against accidental writes to production")
		}
	}
	if expectedDB := strings.TrimSpace(cfg.Storage.ExpectedDatabase); expectedDB != "" {
		pgDB, ok := db.(storage.AccountRefMigrator)
		if !ok {
			_ = db.Close()
			return nil, fmt.Errorf("-expected-database requires SQL backend, got %T", db)
		}
		actualDB, derr := pgDB.CurrentDatabaseName(ctx)
		if derr != nil {
			_ = db.Close()
			return nil, fmt.Errorf("verify connected database name: %w", derr)
		}
		if actualDB != expectedDB {
			_ = db.Close()
			return nil, fmt.Errorf("database safety check failed: connected to %q, expected %q", actualDB, expectedDB)
		}
	}
	db.SetSecretsBox(secrets)
	rawObjectStore, err := newObjectStore(cfg)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	packBase := resilient.WrapPackReadBuffer(rawObjectStore)
	packedStore := packed.NewWithOptions(packBase, db.PackedObjects(), packed.Options{
		LocCacheSize: cfg.Storage.PackedLocCacheSize,
	})
	uncachedObjectStore := resilient.Wrap(packedStore, rawObjectStore, db.PackedObjects())
	if overlayDir := strings.TrimSpace(cfg.Storage.ObjectStoreOverlayDir); overlayDir != "" {
		writableOverlay, oerr := filesystem.New(overlayDir)
		if oerr != nil {
			_ = db.Close()
			return nil, oerr
		}
		slog.Info("using isolated writable object store overlay over read-only backing store", "overlay_dir", overlayDir)
		rawObjectStore = overlay.Wrap(writableOverlay, rawObjectStore)
		uncachedObjectStore = overlay.Wrap(writableOverlay, uncachedObjectStore)
	}
	diskCachedObjectStore := uncachedObjectStore
	if diskDir := strings.TrimSpace(cfg.Storage.ObjectDiskCacheDir); diskDir != "" && cfg.Storage.ObjectDiskCacheBytes > 0 {
		diskCachedObjectStore = diskcache.New(uncachedObjectStore, diskDir, cfg.Storage.ObjectDiskCacheBytes, diskcache.DefaultMaxObjectBytes)
		if diskCachedObjectStore != uncachedObjectStore {
			slog.Info("enabled local SSD object disk cache", "dir", diskDir, "max_bytes", cfg.Storage.ObjectDiskCacheBytes)
		}
	}
	objectStore := cache.New(diskCachedObjectStore, cfg.Storage.ObjectCacheBytes, 4<<20)
	treeStore := treestore.NewWithOptions(objectStore, treestore.Options{
		TreeFormat:         treestore.TreeFormat(cfg.Storage.TreeFormat),
		MaxFlatLeafEntries: cfg.Storage.TreeMaxFlatEntries,
	})
	db.SetTreeStore(treeStore)
	if archiver, ok := db.(storage.LogArchiver); ok {
		archiver.SetLogObjectStore(uncachedObjectStore)
	}
	return &infra{
		db:                    db,
		rawObjectStore:        rawObjectStore,
		uncachedObjectStore:   uncachedObjectStore,
		diskCachedObjectStore: diskCachedObjectStore,
		objectStore:           objectStore,
		treeStore:             treeStore,
		secrets:               secrets,
	}, nil
}

func (i *infra) Close() error {
	if i == nil || i.db == nil {
		return nil
	}
	return i.db.Close()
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
