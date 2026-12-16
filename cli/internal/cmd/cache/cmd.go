package cache

import (
	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
)

// NewCommand builds the `gs cache` command group (`stats`, `status`, `prune`,
// `mount`, `push`, `list`, and `delete`).
func NewCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	cacheCmd := &cobra.Command{
		Use:   "cache",
		Short: "Inspect or prune the local object cache and manage warm build-cache snapshots",
		Long: "Inspect or prune this machine's shared local object cache (~/.cache/gitslice, or " +
			"GITSLICE_CACHE_DIR / GS_CLIENT_CACHE_DIR, bounded by GITSLICE_CACHE_MAX_BYTES / GS_CACHE_MAX) " +
			"and hydrate, push, list, or delete remote warm build-cache snapshots configured in .gitslice/config.yaml (or legacy .gitslice/cache.yaml).",
		Args: clibase.NoArgs("gs cache stats|status|prune|mount|push|list|delete"),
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
			"In-progress .tmp files and pinned objects (sync conflicts, active lazyfs references) are " +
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

	var (
		mountName  string
		mountScope string
	)
	mountCmd := &cobra.Command{
		Use:   "mount",
		Short: "Hydrate warm build-cache mount(s) from .gitslice/config.yaml into the workspace",
		Long: "Resolve and materialize warm build-cache snapshots declared in .gitslice/config.yaml (or legacy .gitslice/cache.yaml) " +
			"(exact lockfile key first, then fallback key prefixes) into each mount_path using CoW cloning when supported. " +
			"Defaults to draft:<active-changeset> when a draft changeset is active (reading own draft then main), or main otherwise.",
		Args: clibase.NoArgs("gs cache mount [--name <name>] [--scope main|draft:<id>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunMount(app, deps, cmd.Context(), *opts, MountCmdOptions{
				Name:  mountName,
				Scope: mountScope,
			})
		},
	}
	mountCmd.Flags().StringVar(&mountName, "name", "", "hydrate only the named mount from .gitslice/config.yaml (or .gitslice/cache.yaml)")
	mountCmd.Flags().StringVar(&mountScope, "scope", "", "isolation scope to read (main or draft:<id>; defaults to active draft or main)")
	clibase.WithSchemaOutput[MountOutput](mountCmd)
	cacheCmd.AddCommand(mountCmd)

	var (
		pushName      string
		pushScope     string
		pushChangeset string
		pushForce     bool
	)
	pushCmd := &cobra.Command{
		Use:   "push",
		Short: "Upload and commit warm build-cache snapshot(s) from local mount directories",
		Long: "Scan local build directories declared in .gitslice/config.yaml (or legacy .gitslice/cache.yaml), upload only missing content-addressed blobs, " +
			"and commit warm build-cache snapshots via CacheService. Honors write_on: [manual] unless --force is passed. " +
			"Defaults to draft:<changeset-id> when --changeset or an active changeset is present, or main otherwise.",
		Args: clibase.NoArgs("gs cache push [--name <name>] [--scope main|draft:<id>] [--changeset <id>] [--force]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunPush(app, deps, cmd.Context(), *opts, PushCmdOptions{
				Name:      pushName,
				Scope:     pushScope,
				Changeset: pushChangeset,
				Force:     pushForce,
			})
		},
	}
	pushCmd.Flags().StringVar(&pushName, "name", "", "push only the named mount from .gitslice/config.yaml (or .gitslice/cache.yaml)")
	pushCmd.Flags().StringVar(&pushScope, "scope", "", "target isolation scope (main or draft:<id>; defaults to draft:<changeset> or main)")
	pushCmd.Flags().StringVar(&pushChangeset, "changeset", "", "associate snapshot with a changeset ID")
	pushCmd.Flags().BoolVar(&pushForce, "force", false, "push even if the mount's write_on policy omits manual")
	clibase.WithSchemaOutput[PushOutput](pushCmd)
	cacheCmd.AddCommand(pushCmd)

	var (
		listName           string
		listScope          string
		listSlice          string
		listLimit          int32
		listIncludeExpired bool
	)
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List remote warm build-cache snapshots for a slice",
		Args:  clibase.NoArgs("gs cache list [--name <name>] [--scope <scope>] [--slice <slice>] [--limit <n>] [--include-expired]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunList(app, deps, cmd.Context(), *opts, ListCmdOptions{
				Name:           listName,
				Scope:          listScope,
				Slice:          listSlice,
				Limit:          listLimit,
				IncludeExpired: listIncludeExpired,
			})
		},
	}
	listCmd.Flags().StringVar(&listName, "name", "", "filter snapshots by mount name")
	listCmd.Flags().StringVar(&listScope, "scope", "", "filter snapshots by isolation scope (main or draft:<id>)")
	listCmd.Flags().StringVar(&listSlice, "slice", "", "slice reference (defaults to current workspace slice)")
	listCmd.Flags().Int32Var(&listLimit, "limit", 0, "maximum snapshots to return (server default when 0)")
	listCmd.Flags().BoolVar(&listIncludeExpired, "include-expired", false, "include expired snapshots awaiting GC")
	clibase.WithSchemaOutput[ListOutput](listCmd)
	cacheCmd.AddCommand(listCmd)

	var deleteSlice string
	deleteCmd := &cobra.Command{
		Use:   "delete <snapshot-id>",
		Short: "Delete a remote warm build-cache snapshot by ID",
		Args:  clibase.ExactArgs(1, "gs cache delete <snapshot-id> [--slice <slice>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunDelete(app, deps, cmd.Context(), *opts, DeleteCmdOptions{
				SnapshotID: args[0],
				Slice:      deleteSlice,
			})
		},
	}
	deleteCmd.Flags().StringVar(&deleteSlice, "slice", "", "slice reference (defaults to current workspace slice)")
	clibase.WithSchemaOutput[DeleteOutput](deleteCmd)
	cacheCmd.AddCommand(deleteCmd)

	return cacheCmd
}
