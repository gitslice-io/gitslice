// Command gitslice-server runs the Gitslice gRPC, Connect/HTTP JSON gateway,
// and optional Git smart HTTP server.
//
// # Usage
//
//	gitslice-server [flags]
//
// Configuration is loaded from environment variables via [server.ConfigFromEnv]
// and can be overridden with command-line flags. Pass -migrate-only to run
// PostgreSQL migrations and exit.
//
// # Key Flags
//
//   - -grpc-addr: gRPC listen address (env: GITSLICE_GRPC_ADDR, default 127.0.0.1:50051)
//   - -http-addr: HTTP/Connect gateway listen address; disabled when empty (env: GITSLICE_HTTP_ADDR)
//   - -git-http-addr: Git smart HTTP listen address; disabled when empty (env: GITSLICE_GIT_HTTP_ADDR)
//   - -database-url: metadata database connection URL (env: GITSLICE_DATABASE_URL)
//   - -object-store-root: local filesystem object store root (env: OBJECT_STORE_ROOT)
//   - -git-cache-root: Git projection cache directory (env: GITSLICE_GIT_CACHE_ROOT)
//   - -migrate: run database migrations on startup (env: GITSLICE_RUN_MIGRATIONS)
//   - -migrate-only: run database migrations and exit
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"gitslice.io/gitslice/server"
)

func main() {
	if err := server.SetupLogging(); err != nil {
		slog.Warn("invalid logging configuration; using text logs", "error", err)
	}
	cfg := server.ConfigFromEnv()
	var (
		databaseURL         string
		migrateOnly         bool
		migrateAccountRefs  bool
		rollbackAccountRef  bool
		failStaleGitImports bool
		minStaleImportAge   time.Duration
		migrateAccount      string
		migrateAll          bool
		migrateExclude      string
		migrateDryRun       bool
		migrateApply        bool
		migrateVerify       bool
		migrateVerifyReb    bool
		allowSkippedSlices  bool
		migrateJSON         bool
	)
	flag.StringVar(&cfg.Network.GRPCAddr, "grpc-addr", cfg.Network.GRPCAddr, "gRPC listen address")
	flag.StringVar(&cfg.Network.HTTPAddr, "http-addr", cfg.Network.HTTPAddr, "HTTP JSON gateway listen address; disabled when empty")
	flag.StringVar(&cfg.Network.HTTPAllowedOrigin, "http-allowed-origin", cfg.Network.HTTPAllowedOrigin, "optional CORS Access-Control-Allow-Origin value for the HTTP JSON gateway")
	flag.StringVar(&cfg.Network.GitHTTPAddr, "git-http-addr", cfg.Network.GitHTTPAddr, "Git smart HTTP listen address; disabled when empty")
	flag.StringVar(&cfg.Storage.GitCacheRoot, "git-cache-root", cfg.Storage.GitCacheRoot, "Git projection cache root")
	flag.StringVar(&databaseURL, "database-url", "", "PostgreSQL connection URL (overrides GITSLICE_DATABASE_URL)")
	flag.StringVar(&cfg.Storage.ObjectStoreRoot, "object-store-root", cfg.Storage.ObjectStoreRoot, "prototype filesystem object store root")
	flag.StringVar(&cfg.Storage.ObjectStoreOverlayDir, "staging-object-overlay", cfg.Storage.ObjectStoreOverlayDir, "writable local filesystem overlay directory over read-only backing object storage (for staging migration rehearsals)")
	flag.StringVar(&cfg.Storage.ExpectedDatabase, "expected-database", cfg.Storage.ExpectedDatabase, "fail closed unless connected SQL database name matches this exact value (required when -staging-object-overlay is set)")
	flag.BoolVar(&cfg.Storage.RunMigrations, "migrate", cfg.Storage.RunMigrations, "run PostgreSQL migrations and seed development fixtures")
	flag.IntVar(&cfg.Workers.PublishBatchSize, "publish-batch-size", cfg.Workers.PublishBatchSize, "pending publish batch size")
	flag.DurationVar(&cfg.Workers.PublishInterval, "publish-interval", cfg.Workers.PublishInterval, "pending publish poll interval")
	flag.IntVar(&cfg.Workers.IndexBatchSize, "index-batch-size", cfg.Workers.IndexBatchSize, "derived-index outbox batch size")
	flag.DurationVar(&cfg.Workers.IndexInterval, "index-interval", cfg.Workers.IndexInterval, "derived-index outbox poll interval")
	flag.BoolVar(&migrateOnly, "migrate-only", false, "run database migrations and exit")
	flag.BoolVar(&migrateAccountRefs, "migrate-account-refs", false, "migrate legacy account(s) from refs/global/main to per-account refs and exit")
	flag.BoolVar(&rollbackAccountRef, "rollback-account-ref", false, "roll back a migrated account to refs/global/main (requires zero post-cutover mutations) and exit")
	flag.BoolVar(&failStaleGitImports, "fail-stale-git-imports", false, "audit or mark stale 'running' git_imports on refs/global/main as 'failed' for -migrate-account and exit")
	flag.DurationVar(&minStaleImportAge, "min-stale-import-age", 24*time.Hour, "minimum age since updated_at required for -fail-stale-git-imports (minimum 1h)")
	flag.StringVar(&migrateAccount, "migrate-account", "", "account slug for -migrate-account-refs, -rollback-account-ref, or -fail-stale-git-imports")
	flag.BoolVar(&migrateAll, "migrate-all", false, "migrate all legacy accounts still on refs/global/main")
	flag.StringVar(&migrateExclude, "migrate-exclude", "", "comma-separated account slugs to exclude from -migrate-all")
	flag.BoolVar(&migrateDryRun, "dry-run", true, "evaluate account-ref migration/rollback without mutating state (overridden by -apply)")
	flag.BoolVar(&migrateApply, "apply", false, "apply account-ref migration or rollback changes")
	flag.BoolVar(&migrateVerify, "verify", true, "verify integrity, projected Git HEAD SHA identity, and projectors after -migrate-account-refs -apply")
	flag.BoolVar(&migrateVerifyReb, "verify-rebuild", false, "also run strict RebuildDerivedIndexes + VerifyAccountRef after migration (recommended for staging rehearsals)")
	flag.BoolVar(&allowSkippedSlices, "allow-skipped-slices", false, "allow skipping cold Git projection for oversized unmirrored slices (must remain false for single-account production migrations unless independently verified)")
	flag.BoolVar(&migrateJSON, "json", false, "emit machine-readable JSON output for account-ref migration commands")
	flag.Parse()
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "database-url" {
			cfg.Storage.DatabaseURL = databaseURL
		}
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if migrateOnly {
		if err := server.Migrate(ctx, cfg); err != nil {
			slog.Error("migrate failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if migrateAccountRefs || rollbackAccountRef || failStaleGitImports {
		apply := migrateApply || !migrateDryRun
		opts := server.AccountRefMigrationCommandOptions{
			Account:             migrateAccount,
			All:                 migrateAll,
			Exclude:             []string{migrateExclude},
			Apply:               apply,
			Verify:              migrateVerify,
			VerifyRebuild:       migrateVerifyReb,
			AllowSkippedSlices:  allowSkippedSlices,
			ExpectedDatabase:    cfg.Storage.ExpectedDatabase,
			JSON:                migrateJSON,
			Rollback:            rollbackAccountRef,
			FailStaleGitImports: failStaleGitImports,
			MinStaleImportAge:   minStaleImportAge,
		}
		if _, err := server.RunAccountRefMigrationCommand(ctx, cfg, opts, os.Stdout); err != nil {
			slog.Error("account-ref migration command failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if err := server.Run(ctx, cfg); err != nil && ctx.Err() == nil {
		slog.Error("server failed", "error", err)
		os.Exit(1)
	}
}
