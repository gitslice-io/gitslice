package cache

import (
	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
)

// NewCommand builds the `gs cache` command group (`stats`, `status`, `prune`,
// with room for warm build-cache subcommands such as `mount`, `push`, and `list`).
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	cacheCmd := &cobra.Command{
		Use:   "cache",
		Short: "Inspect or prune this machine's local object cache",
		Long: "The object cache (~/.cache/gitslice, or GITSLICE_CACHE_DIR / GS_CLIENT_CACHE_DIR) holds file content " +
			"shared by every workspace and lazy mount on this machine. Once it grows past GITSLICE_CACHE_MAX_BYTES / " +
			"GS_CACHE_MAX (default 10GiB; off disables automatic pruning), gs removes the least recently used content " +
			"at most once an hour. Content only this machine has (lazy workspaces' checkpoints, sync conflicts, active " +
			"lazyfs entry references) is never removed.",
		Args: clibase.NoArgs("gs cache stats|status|prune"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunStatus(app, deps, *opts)
		},
	}

	statsCmd := &cobra.Command{
		Use:   "stats",
		Short: "Show object count, bytes, pack stats, configured max size, and access time bounds",
		Args:  clibase.NoArgs("gs cache stats"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunStats(app, deps, *opts)
		},
	}
	clibase.WithSchemaOutput[StatsOutput](statsCmd)
	cacheCmd.AddCommand(statsCmd)

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show the cache's size, its limit and how many objects are pinned",
		Args:  clibase.NoArgs("gs cache status"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunStatus(app, deps, *opts)
		},
	}
	cacheCmd.AddCommand(statusCmd)

	var (
		pruneMaxSize   string
		pruneMaxLegacy string
		pruneOlderThan string
		pruneDryRun    bool
	)
	pruneCmd := &cobra.Command{
		Use:   "prune",
		Short: "Evict least-recently-used cached objects by size limit or age cutoff",
		Long: "Evict least-recently-used objects from the local object cache until total size is under --max-size " +
			"(defaulting to GITSLICE_CACHE_MAX_BYTES / GS_CACHE_MAX, or 10GiB) and/or older than --older-than. " +
			"In-progress .tmp files and pinned objects (checkpoints, sync conflicts, active lazyfs references) are " +
			"always preserved. Unlinking cached objects is CoW/hardlink-safe and leaves active workspaces intact.",
		Args: clibase.NoArgs("gs cache prune [--max-size SIZE] [--older-than DURATION] [--dry-run]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			maxSize := pruneMaxSize
			if pruneMaxLegacy != "" {
				if maxSize != "" && maxSize != pruneMaxLegacy {
					return clibase.UserError(
						"conflicting_flags",
						"cannot pass different values for --max-size and --max",
						"Pass only --max-size (for example --max-size 2GiB).",
					)
				}
				maxSize = pruneMaxLegacy
			}
			return RunPruneWithOptions(app, deps, *opts, PruneOptions{
				MaxSize:   maxSize,
				OlderThan: pruneOlderThan,
				DryRun:    pruneDryRun,
			})
		},
	}
	pruneCmd.Flags().StringVar(&pruneMaxSize, "max-size", "", "evict least-recently-used objects until cache is under this size (e.g. 512MB, 2GiB, 10G)")
	pruneCmd.Flags().StringVar(&pruneMaxLegacy, "max", "", "alias for --max-size (e.g. 2G)")
	pruneCmd.Flags().StringVar(&pruneOlderThan, "older-than", "", "evict cached objects not accessed within this duration (e.g. 24h, 7d, 30m)")
	pruneCmd.Flags().BoolVar(&pruneDryRun, "dry-run", false, "report what would be evicted without deleting anything")
	cacheCmd.AddCommand(pruneCmd)

	return cacheCmd
}
