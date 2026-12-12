// Command gitslice-admin provides server storage administration and repair
// operations for a Gitslice deployment.
//
// # Subcommands
//
//   - rebuild-indexes: rebuild derived history/path indexes from source-of-truth commits (requires --yes)
//   - gc: run reachable-graph mark-and-sweep object-store GC (--dry-run | --apply, --grace, --batch-size)
//   - migrate-slice-manifests: materialize /<account>/.gitslice/slices/<slice>.yaml manifests
//
// Pass --json (or --format json) for machine-readable output. Connection
// settings are read from GITSLICE_DATABASE_URL and GITSLICE_OBJECT_STORE_ROOT.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
	_ "gitslice.io/gitslice/server/postgres"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
)

type adminError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

func (e adminError) Error() string {
	if e.Hint == "" {
		return e.Message
	}
	return e.Message + "\nhint: " + e.Hint
}

// adminGCConfig captures validated flags for `gitslice-admin gc`.
type adminGCConfig struct {
	DryRun     bool
	Apply      bool
	Grace      time.Duration
	BatchSize  int
	MaxObjects int
}

// adminGCResources bundles the backends opened for `gitslice-admin gc`.
type adminGCResources struct {
	Backend storage.ObjectGCBackend
	Objects objectstore.Store
	Caches  storage.CacheStore
	Close   func() error
}

// openAdminGCBackend is a test-overridable hook returning the GC backend,
// object store, optional warm build-cache store, and close function for
// `gitslice-admin gc`.
var openAdminGCBackend = defaultOpenAdminGCBackend

func defaultOpenAdminGCBackend(ctx context.Context) (adminGCResources, error) {
	db, objectStore, err := openAdminStores(ctx)
	if err != nil {
		return adminGCResources{}, err
	}
	gcBackend, ok := db.(storage.ObjectGCBackend)
	if !ok {
		_ = db.Close()
		return adminGCResources{}, adminError{
			Code:    "unsupported_backend",
			Message: "database backend does not support object-store GC",
		}
	}
	return adminGCResources{
		Backend: gcBackend,
		Objects: objectStore,
		Caches:  db.Caches(),
		Close:   db.Close,
	}, nil
}

func main() {
	os.Exit(runMain(os.Args[1:], os.Stdout, os.Stderr))
}

func runMain(args []string, stdout, stderr io.Writer) int {
	jsonMode := false
	root := newRootCommand(stdout, stderr, &jsonMode)
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	if err := root.ExecuteContext(context.Background()); err != nil {
		if jsonMode {
			var aErr adminError
			if !errors.As(err, &aErr) {
				aErr = adminError{Code: "command_failed", Message: err.Error()}
			}
			enc := json.NewEncoder(stderr)
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{"error": aErr})
		} else {
			fmt.Fprintln(stderr, err)
		}
		return 1
	}
	return 0
}

func newRootCommand(stdout, stderr io.Writer, jsonMode *bool) *cobra.Command {
	format := "text"
	jsonFlag := false
	root := &cobra.Command{
		Use:           "gitslice-admin",
		Short:         "Gitslice server storage administration and repair commands",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if jsonFlag || format == "json" {
				*jsonMode = true
			}
			if format != "text" && format != "json" {
				return adminError{Code: "invalid_format", Message: "invalid output format " + format, Hint: "Use --format text, --format json, or --json."}
			}
			return nil
		},
	}
	root.PersistentFlags().StringVar(&format, "format", "text", "output format: text or json")
	root.PersistentFlags().BoolVar(&jsonFlag, "json", false, "emit JSON output")

	rebuildYes := false
	rebuildTargetRef := model.DefaultTargetRef
	rebuildCmd := &cobra.Command{
		Use:   "rebuild-indexes",
		Short: "Rebuild derived indexes from source-of-truth commits",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAdminRebuildIndexes(cmd.Context(), stdout, *jsonMode, rebuildTargetRef, rebuildYes)
		},
	}
	rebuildCmd.Flags().StringVar(&rebuildTargetRef, "target-ref", rebuildTargetRef, "target ref to rebuild")
	rebuildCmd.Flags().BoolVar(&rebuildYes, "yes", rebuildYes, "confirm derived index rebuild")

	gcCfg := adminGCConfig{
		Grace:     storage.DefaultObjectGCGracePeriod,
		BatchSize: storage.DefaultObjectGCBatchSize,
	}
	gcCmd := &cobra.Command{
		Use:   "gc",
		Short: "Run reachable-graph mark-and-sweep garbage collection over object storage",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAdminGC(cmd.Context(), stdout, *jsonMode, gcCfg)
		},
	}
	gcCmd.Flags().BoolVar(&gcCfg.DryRun, "dry-run", gcCfg.DryRun, "report reclaimable objects and bytes without deleting")
	gcCmd.Flags().BoolVar(&gcCfg.Apply, "apply", gcCfg.Apply, "delete unreachable objects older than --grace in batches")
	gcCmd.Flags().DurationVar(&gcCfg.Grace, "grace", gcCfg.Grace, "grace window protecting recently created objects from deletion")
	gcCmd.Flags().IntVar(&gcCfg.BatchSize, "batch-size", gcCfg.BatchSize, "maximum objects deleted per batch")
	gcCmd.Flags().IntVar(&gcCfg.MaxObjects, "max-objects", gcCfg.MaxObjects, "maximum unreachable objects to reclaim in one pass (0 = unlimited)")

	migrateManifestsCmd := &cobra.Command{
		Use:   "migrate-slice-manifests",
		Short: "Materialize /<account>/.gitslice/slices/<slice>.yaml manifests for all existing slices",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAdminMigrateSliceManifests(cmd.Context(), stdout, *jsonMode)
		},
	}

	root.AddCommand(rebuildCmd, gcCmd, migrateManifestsCmd)
	return root
}

func runAdminMigrateSliceManifests(ctx context.Context, stdout io.Writer, jsonOutput bool) error {
	db, objectStore, err := openAdminStores(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	summary, err := service.MigrateAllSliceManifests(ctx, service.SliceManifestMigrationDeps{
		Auth:       db.Auth(),
		Repository: db.Repository(),
		Slices:     db.Slices(),
		Blobs:      db.Blobs(),
		Objects:    objectStore,
		Mirrors:    db.GitMirrors(),
	})
	if err != nil {
		return err
	}
	if jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(summary)
	}
	fmt.Fprintf(stdout, "migrated %d/%d account(s): %d slice manifest(s) written, %d merge.yaml updated, %d slice(s) already migrated\n",
		summary.AccountsMigrated, summary.AccountsScanned, summary.ManifestsWritten, summary.MergeFilesUpdated, summary.SlicesSkipped)
	return nil
}

func runAdminRebuildIndexes(ctx context.Context, stdout io.Writer, jsonOutput bool, targetRef string, yes bool) error {
	if !yes {
		return adminError{
			Code:    "confirmation_required",
			Message: "rebuild-indexes requires --yes",
			Hint:    "Run gitslice-admin rebuild-indexes --yes after confirming no conflicting repair is running.",
		}
	}
	if strings.TrimSpace(targetRef) == "" {
		targetRef = model.DefaultTargetRef
	}
	db, objectStore, err := openAdminStores(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	_ = objectStore
	if err := db.Changesets().RebuildDerivedIndexes(ctx, targetRef); err != nil {
		return err
	}
	out := map[string]any{
		"target_ref": targetRef,
		"rebuilt":    true,
	}
	if jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	fmt.Fprintf(stdout, "rebuilt derived indexes for %s\n", targetRef)
	return nil
}

func openAdminStores(ctx context.Context) (storage.Backend, objectstore.Store, error) {
	databaseURL := os.Getenv("GITSLICE_DATABASE_URL")
	if databaseURL == "" {
		return nil, nil, adminError{
			Code:    "missing_config",
			Message: "GITSLICE_DATABASE_URL is required",
			Hint:    "Set GITSLICE_DATABASE_URL to the metadata database used by the server.",
		}
	}
	objectStoreRoot := os.Getenv("GITSLICE_OBJECT_STORE_ROOT")
	if objectStoreRoot == "" {
		return nil, nil, adminError{
			Code:    "missing_config",
			Message: "GITSLICE_OBJECT_STORE_ROOT is required",
			Hint:    "Set GITSLICE_OBJECT_STORE_ROOT to the filesystem object store root used by the server.",
		}
	}
	db, err := storage.Open(ctx, os.Getenv("GITSLICE_DATABASE_DRIVER"), databaseURL)
	if err != nil {
		return nil, nil, err
	}
	rawObjectStore, err := filesystem.New(objectStoreRoot)
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	objectStore := packed.New(rawObjectStore, db.PackedObjects())
	db.SetTreeStore(treestore.New(objectStore))
	if archiver, ok := db.(storage.LogArchiver); ok {
		archiver.SetLogObjectStore(objectStore)
	}
	return db, objectStore, nil
}

func validateAdminGCConfig(cfg adminGCConfig) error {
	if cfg.DryRun && cfg.Apply {
		return adminError{
			Code:    "conflicting_flags",
			Message: "cannot specify both --dry-run and --apply",
			Hint:    "Pass --dry-run to report reclaimable objects or --apply to delete them.",
		}
	}
	if !cfg.DryRun && !cfg.Apply {
		return adminError{
			Code:    "dry_run_required",
			Message: "admin gc requires --dry-run or --apply",
			Hint:    "Run gitslice-admin gc --dry-run to preview or gitslice-admin gc --apply to reclaim unreachable objects.",
		}
	}
	if cfg.Grace <= 0 {
		return adminError{
			Code:    "invalid_grace",
			Message: "--grace must be greater than 0",
			Hint:    "Specify a positive duration such as --grace 24h.",
		}
	}
	if cfg.BatchSize <= 0 {
		return adminError{
			Code:    "invalid_batch_size",
			Message: "--batch-size must be greater than 0",
			Hint:    "Specify a positive integer such as --batch-size 500.",
		}
	}
	if cfg.MaxObjects < 0 {
		return adminError{
			Code:    "invalid_max_objects",
			Message: "--max-objects must be >= 0",
			Hint:    "Pass 0 for unlimited or a positive integer cap.",
		}
	}
	return nil
}

func runAdminGC(ctx context.Context, stdout io.Writer, jsonOutput bool, cfg adminGCConfig) error {
	if err := validateAdminGCConfig(cfg); err != nil {
		return err
	}
	res, err := openAdminGCBackend(ctx)
	if err != nil {
		return err
	}
	if res.Close != nil {
		defer res.Close()
	}
	stats, err := res.Backend.RunObjectGC(ctx, res.Objects, storage.ObjectGCOptions{
		GracePeriod: cfg.Grace,
		DryRun:      !cfg.Apply,
		BatchSize:   cfg.BatchSize,
		MaxObjects:  cfg.MaxObjects,
		ExtraRoots:  storage.LiveCacheExtraRootsFunc(res.Caches, nil),
	})
	if err != nil {
		return err
	}
	if jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(stats)
	}
	printAdminObjectGCStats(stdout, stats)
	return nil
}

func printAdminObjectGCStats(w io.Writer, stats storage.ObjectGCStats) {
	mode := "apply"
	verb := "reclaimed"
	if stats.DryRun {
		mode = "dry-run"
		verb = "reclaimable"
	}
	fmt.Fprintf(w, "object store gc (%s)\n", mode)
	fmt.Fprintf(w, "roots scanned: %d\n", stats.RootsScanned)
	fmt.Fprintf(w, "trees visited: %d\n", stats.TreesVisited)
	fmt.Fprintf(w, "live blobs: %d\n", stats.LiveBlobs)
	fmt.Fprintf(w, "candidates scanned: %d\n", stats.CandidatesScanned)
	fmt.Fprintf(w, "%s: %d object(s) (%d bytes)\n", verb, stats.ReclaimedObjects, stats.ReclaimedBytes)
	fmt.Fprintf(w, "skipped (grace window): %d\n", stats.SkippedGraceWindow)
	fmt.Fprintf(w, "duration: %dms\n", stats.DurationMs)
}
