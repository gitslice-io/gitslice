// Command gitslice-admin provides server storage administration and repair
// operations for a Gitslice deployment.
//
// # Subcommands
//
//   - rebuild-indexes: rebuild derived history/path indexes from source-of-truth commits (requires --yes)
//   - gc: report unreachable storage objects (--dry-run, --sample-limit)
//
// Pass --json (or --format json) for machine-readable output. Connection
// settings are read from GITSLICE_DATABASE_URL and OBJECT_STORE_ROOT.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/projector"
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

	gcDryRun := false
	gcSampleLimit := 0
	gcCmd := &cobra.Command{
		Use:   "gc",
		Short: "Report unreachable storage objects",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAdminGC(cmd.Context(), stdout, *jsonMode, gcDryRun, gcSampleLimit)
		},
	}
	gcCmd.Flags().BoolVar(&gcDryRun, "dry-run", gcDryRun, "report only; required because deletion is future work")
	gcCmd.Flags().IntVar(&gcSampleLimit, "sample-limit", gcSampleLimit, "maximum sample ids to print per category")

	migrateManifestsCmd := &cobra.Command{
		Use:   "migrate-slice-manifests",
		Short: "Materialize /<account>/.gitslice/slices/<slice>.yaml manifests for all existing slices",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAdminMigrateSliceManifests(cmd.Context(), stdout, *jsonMode)
		},
	}

	compactBatchSize := 100
	compactLogsCmd := &cobra.Command{
		Use:     "compact-logs",
		Aliases: []string{"compact-storage"},
		Short:   "Archive completed logs, blame snapshots, patchset payloads, and automation blobs to object storage and prune old SQL queue rows",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAdminCompactLogs(cmd.Context(), stdout, *jsonMode, compactBatchSize)
		},
	}
	compactLogsCmd.Flags().IntVar(&compactBatchSize, "batch-size", compactBatchSize, "number of runs/rows to compact per batch")

	projectCmd := &cobra.Command{
		Use:   "project",
		Short: "Inspect and reconcile commit-watermark FileProjectors",
	}
	var projStatusName string
	projectStatusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show projector_checkpoints watermarks and last errors",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAdminProjectStatus(cmd.Context(), stdout, *jsonMode, projStatusName)
		},
	}
	projectStatusCmd.Flags().StringVar(&projStatusName, "projector", "", "filter to one projector name (default: all)")

	var projRecName, projRecRef string
	projectReconcileCmd := &cobra.Command{
		Use:   "reconcile",
		Short: "Force full head-tree reconciliation for registered FileProjectors",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAdminProjectReconcile(cmd.Context(), stdout, *jsonMode, projRecName, projRecRef)
		},
	}
	projectReconcileCmd.Flags().StringVar(&projRecName, "projector", "", "reconcile only this projector name (default: all)")
	projectReconcileCmd.Flags().StringVar(&projRecRef, "ref", "", "reconcile only this ref (default: all active refs)")
	projectCmd.AddCommand(projectStatusCmd, projectReconcileCmd)

	root.AddCommand(rebuildCmd, gcCmd, migrateManifestsCmd, compactLogsCmd, projectCmd)
	return root
}

func runAdminProjectStatus(ctx context.Context, stdout io.Writer, jsonOutput bool, projectorName string) error {
	db, _, err := openAdminStores(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	cps, err := db.Projectors().ListProjectorCheckpoints(ctx, projectorName)
	if err != nil {
		return err
	}
	if jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"checkpoints": cps})
	}
	if len(cps) == 0 {
		fmt.Fprintln(stdout, "no projector checkpoints recorded")
		return nil
	}
	for _, cp := range cps {
		line := fmt.Sprintf("%s  ref=%s  v%d  commit=%s  updated=%s",
			cp.ProjectorName, cp.Ref, cp.SchemaVersion, cp.LastCommitID, cp.UpdatedAt.UTC().Format(time.RFC3339))
		if cp.LastError != "" {
			line += "  error=" + cp.LastError
		}
		fmt.Fprintln(stdout, line)
	}
	return nil
}

func runAdminProjectReconcile(ctx context.Context, stdout io.Writer, jsonOutput bool, projectorName, targetRef string) error {
	db, objectStore, err := openAdminStores(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	autoEngine := automations.NewEngine(automations.Stores{
		Auth:        db.Auth(),
		Slices:      db.Slices(),
		Repository:  db.Repository(),
		Automations: db.Automations(),
	}, automations.Options{Tree: service.TreeFiles{Repository: db.Repository(), Objects: objectStore}})
	runner := projector.NewRunner(projector.Config{
		Repo:        db.Repository(),
		Checkpoints: db.Projectors(),
	})
	runner.Register(&service.SliceManifestProjector{
		Auth:       db.Auth(),
		Repository: db.Repository(),
		Slices:     db.Slices(),
		Objects:    objectStore,
		Mirrors:    db.GitMirrors(),
	})
	runner.Register(autoEngine.NewTriggerProjector())
	stats, err := runner.Reconcile(ctx, projectorName, targetRef)
	if err != nil {
		return err
	}
	if jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(stats)
	}
	fmt.Fprintf(stdout, "reconciled %d ref(s): %d projector pass(es) (%d full), %d checkpoint(s) updated, %d error(s)\n",
		stats.RefsScanned, stats.ProjectorsRun, stats.FullReconciles, stats.CheckpointsMoved, stats.Errors)
	return nil
}

func runAdminCompactLogs(ctx context.Context, stdout io.Writer, jsonOutput bool, batchSize int) error {
	db, objectStore, err := openAdminStores(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	archiver, hasArchiver := db.(storage.LogArchiver)
	maintainer, hasMaintainer := db.(storage.SQLStorageMaintainer)
	if !hasArchiver && !hasMaintainer {
		return adminError{
			Code:    "unsupported_backend",
			Message: "database backend does not support storage compaction",
		}
	}
	if hasArchiver {
		archiver.SetLogObjectStore(objectStore)
	}
	now := time.Now().UTC()
	outboxBefore := now.Add(-storage.DefaultProcessedOutboxRetention)
	pendingBefore := now.Add(-storage.DefaultFinishedPendingPublishRetention)
	var totalLogs storage.LogCompactionStats
	var totalSQL storage.SQLCompactionStats
	for {
		var work int64
		if hasArchiver {
			stats, err := archiver.CompactRunLogs(ctx, batchSize)
			totalLogs.Add(stats)
			work += int64(stats.TotalRunsCompacted())
			if err != nil {
				return err
			}
		}
		if hasMaintainer {
			sqlStats, err := maintainer.CompactSQLStorage(ctx, batchSize, outboxBefore, pendingBefore)
			totalSQL.Add(sqlStats)
			work += sqlStats.TotalItemsProcessed()
			if err != nil {
				return err
			}
		}
		if work == 0 {
			break
		}
	}
	if jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"logs": totalLogs,
			"sql":  totalSQL,
		})
	}
	fmt.Fprintf(stdout, "compacted %d check run(s) (%d log rows deleted), %d automation run(s) (%d log rows deleted), %d blame snapshot(s), %d patchset(s), %d automation spec(s), %d automation data blob(s); pruned %d outbox row(s) and %d pending_publish row(s)\n",
		totalLogs.CheckRunsCompacted, totalLogs.CheckLogRowsDeleted,
		totalLogs.AutomationRunsCompacted, totalLogs.AutomationLogRowsDeleted,
		totalSQL.BlameSnapshotsOffloaded, totalSQL.PatchsetsOffloaded,
		totalSQL.AutomationSpecsOffloaded, totalSQL.AutomationDataOffloaded,
		totalSQL.OutboxRowsDeleted, totalSQL.PendingPublishRowsDeleted)
	return nil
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

func openAdminStores(ctx context.Context) (storage.Backend, *filesystem.Store, error) {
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
	perAccountRefs := adminEnvBoolOrDefault(os.Getenv("GITSLICE_PER_ACCOUNT_REFS"), true)
	freezeGlobalRef := adminEnvBoolOrDefault(os.Getenv("GITSLICE_FREEZE_GLOBAL_REF"), false)
	if freezeGlobalRef && !perAccountRefs {
		return nil, nil, adminError{
			Code:    "invalid_config",
			Message: "GITSLICE_FREEZE_GLOBAL_REF=true requires GITSLICE_PER_ACCOUNT_REFS=true",
			Hint:    "Enable GITSLICE_PER_ACCOUNT_REFS or disable GITSLICE_FREEZE_GLOBAL_REF.",
		}
	}
	db, err := storage.OpenWithOptions(ctx, os.Getenv("GITSLICE_DATABASE_DRIVER"), databaseURL, storage.OpenOptions{
		PerAccountRefs:  perAccountRefs,
		FreezeGlobalRef: freezeGlobalRef,
	})
	if err != nil {
		return nil, nil, err
	}
	objectStore, err := filesystem.New(objectStoreRoot)
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	db.SetTreeStore(treestore.New(objectStore))
	if archiver, ok := db.(storage.LogArchiver); ok {
		archiver.SetLogObjectStore(objectStore)
	}
	return db, objectStore, nil
}

func runAdminGC(ctx context.Context, stdout io.Writer, jsonOutput bool, dryRun bool, sampleLimit int) error {
	if !dryRun {
		return adminError{
			Code:    "dry_run_required",
			Message: "admin gc requires --dry-run",
			Hint:    "Deletion is future work; run gitslice-admin gc --dry-run to produce a report.",
		}
	}
	db, objectStore, err := openAdminStores(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	report, err := db.ReportUnreachable(ctx, objectStore, storage.GCOptions{SampleLimit: sampleLimit})
	if err != nil {
		return err
	}
	if jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	printAdminGCReport(stdout, report)
	return nil
}

func printAdminGCReport(w io.Writer, report storage.GCReport) {
	fmt.Fprintln(w, "storage lifecycle report (dry-run)")
	fmt.Fprintf(w, "roots: refs=%d live_changesets=%d pending_publish=%d\n", report.Roots.Refs, report.Roots.LiveChangesets, report.Roots.PendingPublish)
	fmt.Fprintf(w, "blobs: total=%d reachable=%d orphan=%d\n", report.BlobCount, report.ReachableBlobCount, report.OrphanBlobCount)
	printAdminGCSamples(w, "orphan blob samples", report.OrphanBlobs)
	if report.TreeNodeEnumerationLimited {
		fmt.Fprintln(w, "tree nodes: orphan enumeration limited")
	} else {
		fmt.Fprintf(w, "tree nodes: reachable=%d orphan=%d\n", report.ReachableTreeCount, report.OrphanTreeCount)
		printAdminGCSamples(w, "orphan tree node samples", report.OrphanTreeNodes)
	}
	fmt.Fprintf(w, "abandoned patchsets: count=%d\n", report.AbandonedPatchsetCount)
	printAdminGCSamples(w, "abandoned patchset samples", report.AbandonedPatchsets)
	for _, note := range report.Notes {
		fmt.Fprintf(w, "note: %s\n", note)
	}
}

func printAdminGCSamples(w io.Writer, label string, ids []string) {
	if len(ids) == 0 {
		return
	}
	fmt.Fprintf(w, "%s:\n", label)
	for _, id := range ids {
		fmt.Fprintf(w, "  %s\n", id)
	}
}

func adminEnvBoolOrDefault(value string, fallback bool) bool {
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
