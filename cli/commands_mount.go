package cli

import (
	"time"

	"github.com/spf13/cobra"
)

// mountCommands builds gs mount (with list and status), gs unmount and gs
// fetch: lazy workspaces (design/30_lazy_workspaces.md).
func (r Runner) mountCommands(opts *commandOptions) []*cobra.Command {
	foreground, workspaceID, debug, readOnly, lazyTree, ensure, backend, agentConversationID := false, "", false, false, false, false, "auto", ""
	var prefetch, redirects []string
	mountCmd := &cobra.Command{
		Use:   "mount <dir>",
		Short: "Mount a lazy workspace again after an unmount or reboot (gs init --lazy creates one)",
		Long: `Mount a lazy workspace at a directory (Linux FUSE; macOS kext-less local NFSv3 by default, or macFUSE with --backend fuse). Create one
with gs init --lazy <slice> [dir]; gs mount <dir> brings it back, edits included,
after gs unmount or a reboot. (gs mount <slice> <dir> still creates one, as
gs init --lazy does.)

Only the listing is fetched, so mounting takes seconds, growing with the number
of files, not their size (2.6 s for 4,500 files, cold); a file's content is
fetched the first time something reads it, together with small files beside it,
and kept in the local cache (shared by every workspace on this machine). When
reads walk the tree (grep -r, rg, a build), the files ahead are fetched before
they are asked for; GS_READAHEAD=off turns that off. One background process serves all your lazy workspaces and exits
when the last is unmounted.

Edit with any tool. Edits stay in the workspace's local layer, on this machine,
until you run gs create or gs modify: nothing is uploaded before. Every workspace
command works as in a gs init workspace; gs restore drops local edits. gs sync
and switching between changesets (gs switch, up, down) move the mount without
rewriting or fetching files: files nobody changed take the new base, and a
changeset's files are fetched when something reads them. --prefetch <glob>
(relative to the mount, repeatable) fetches matching files in the background,
now and after every sync; --redirect <path> (relative to the mount, repeatable)
redirects heavy build-output directories onto native local disk.

Mounting the same directory again re-attaches the same workspace, edits
included; --workspace <id> re-attaches one at another path; --ensure succeeds as
a no-op when the directory is already mounted and healthy. gs mount list shows
them all; gs mount discard deletes one.`,
		Args: rangeArgs(1, 2, "gs mount <dir>  |  gs mount --workspace <id> <dir>  |  gs mount <slice|account:slice> <dir>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			slice, dir := "", args[0]
			if len(args) == 2 {
				slice, dir = args[0], args[1]
			}
			// --read-only changes the workspace only when given: the daemon's
			// own gs mount --foreground leaves what the record says.
			var readOnlySetting *bool
			if cmd.Flags().Changed("read-only") {
				readOnlySetting = &readOnly
			}
			// --prefetch replaces the workspace's patterns only when given.
			var prefetchSetting []string
			if cmd.Flags().Changed("prefetch") {
				prefetchSetting = append([]string{}, prefetch...)
			}
			var redirectSetting []string
			if cmd.Flags().Changed("redirect") {
				redirectSetting = append([]string{}, redirects...)
			}
			var backendSetting *string
			if cmd.Flags().Changed("backend") {
				backendSetting = &backend
			}
			var lazyTreeSetting *bool
			if cmd.Flags().Changed("lazy-tree") {
				lazyTreeSetting = &lazyTree
			}
			return r.runMountWithOptions(cmd.Context(), *opts, mountRunOptions{
				sliceArg:            slice,
				dirArg:              dir,
				workspaceID:         workspaceID,
				foreground:          foreground,
				debug:               debug,
				readOnly:            readOnlySetting,
				prefetch:            prefetchSetting,
				redirects:           redirectSetting,
				agentConversationID: agentConversationID,
				backend:             backendSetting,
				lazyTree:            lazyTreeSetting,
				ensure:              ensure,
			})
		},
	}
	mountCmd.Flags().BoolVar(&foreground, "foreground", false, "serve the mount in this process instead of a background daemon")
	mountCmd.Flags().StringVar(&workspaceID, "workspace", "", "re-attach the lazy workspace with this id (from gs mount list)")
	mountCmd.Flags().BoolVar(&readOnly, "read-only", false, "refuse writes")
	mountCmd.Flags().StringArrayVar(&prefetch, "prefetch", nil, "fetch files matching this glob (relative to the mount, such as 'acme/app/**/*.go') in the background; repeatable; kept for later mounts")
	mountCmd.Flags().StringArrayVar(&redirects, "redirect", nil, "redirect a mount-relative build-output path (such as 'acme/app/target') onto native local disk; repeatable; kept for later mounts")
	mountCmd.Flags().StringVar(&backend, "backend", "auto", "mount backend: auto, fuse, or nfs (macOS auto defaults to local NFSv3; Linux auto uses FUSE)")
	mountCmd.Flags().BoolVar(&lazyTree, "lazy-tree", false, "load subdirectories on demand via ListDirectory instead of fetching the full tree listing up front")
	mountCmd.Flags().BoolVar(&ensure, "ensure", false, "succeed without error if the workspace is already mounted and healthy")
	mountCmd.Flags().BoolVar(&debug, "debug-fuse", false, "log every FUSE request (with --foreground)")
	_ = mountCmd.Flags().MarkHidden("debug-fuse")
	mountCmd.Flags().StringVar(&agentConversationID, "agent-conversation", "", "link changesets in this workspace to an agent conversation id")
	_ = mountCmd.Flags().MarkHidden("agent-conversation")

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List the lazy workspaces on this machine, mounted or not",
		Args:  noArgs("gs mount list"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runMountList(*opts)
		},
	}
	statusCmd := &cobra.Command{
		Use:   "status [dir|id]",
		Short: "Show a lazy workspace's mount: base commit, fetches, errors",
		Args:  maxArgs(1, "gs mount status [dir|id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) > 0 {
				selector = args[0]
			}
			return r.runMountStatus(cmd.Context(), *opts, selector)
		},
	}
	discardYes := false
	discardCmd := &cobra.Command{
		Use:   "discard <dir|id>",
		Short: "Delete an unmounted lazy workspace and its local edits",
		Args:  exactArgs(1, "gs mount discard <dir|id> --yes"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runMountDiscard(cmd.Context(), *opts, args[0], discardYes)
		},
	}
	discardCmd.Flags().BoolVar(&discardYes, "yes", false, "confirm: the local edits are deleted for good")

	var topInterval time.Duration
	topSort := "fetches"
	topCmd := &cobra.Command{
		Use:   "top [dir|id]",
		Short: "Show top processes accessing a lazy mount and active in-flight fetches",
		Args:  maxArgs(1, "gs mount top [dir|id] [--interval 1s] [--sort fetches|bytes|opens]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) > 0 {
				selector = args[0]
			}
			return r.runMountTop(cmd.Context(), *opts, selector, topInterval, topSort)
		},
	}
	topCmd.Flags().DurationVar(&topInterval, "interval", 0, "refresh periodically until interrupted (for example 1s)")
	topCmd.Flags().StringVar(&topSort, "sort", "fetches", "sort processes by: fetches, bytes, or opens")
	withSchemaOutput[mountTopOutput](topCmd)

	var changesSince uint64
	changesCmd := &cobra.Command{
		Use:   "changes [dir|id]",
		Short: "Show recent local-layer changes recorded by a lazy mount's change journal",
		Args:  maxArgs(1, "gs mount changes [dir|id] [--since N]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) > 0 {
				selector = args[0]
			}
			return r.runMountChanges(cmd.Context(), *opts, selector, changesSince)
		},
	}
	changesCmd.Flags().Uint64Var(&changesSince, "since", 0, "only return events with sequence number greater than N")
	withSchemaOutput[mountChangesOutput](changesCmd)

	redirectCmd := &cobra.Command{
		Use:   "redirect",
		Short: "Redirect build-output paths in a lazy mount onto native local disk",
		RunE:  requireSubcommand("mount redirect"),
	}
	markSchemaGroup(redirectCmd)

	redirectType, redirectTarget, redirectWorkspace := "auto", "", ""
	redirectAddCmd := &cobra.Command{
		Use:   "add <path>",
		Short: "Redirect a path inside a lazy mount to native local disk",
		Args:  exactArgs(1, "gs mount redirect add <path> [--type auto|bind|symlink] [--target <dir>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runMountRedirectAdd(cmd.Context(), *opts, redirectWorkspace, args[0], redirectType, redirectTarget)
		},
	}
	redirectAddCmd.Flags().StringVar(&redirectType, "type", "auto", "redirection mode: auto, bind (Linux), or symlink")
	redirectAddCmd.Flags().StringVar(&redirectTarget, "target", "", "external native-disk directory (default: managed under mounts/<id>/redirects/<hash>)")
	redirectAddCmd.Flags().StringVar(&redirectWorkspace, "workspace", "", "target lazy workspace (id or directory); default: current directory")
	withSchemaOutput[mountRedirectChangeOutput](redirectAddCmd)

	redirectListCmd := &cobra.Command{
		Use:   "list [dir|id]",
		Short: "List build-output redirections configured for a lazy mount",
		Args:  maxArgs(1, "gs mount redirect list [dir|id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) > 0 {
				selector = args[0]
			}
			return r.runMountRedirectList(cmd.Context(), *opts, selector)
		},
	}
	withSchemaOutput[mountRedirectListOutput](redirectListCmd)

	redirectRemoveWorkspace := ""
	redirectRemoveCmd := &cobra.Command{
		Use:   "remove <path>",
		Short: "Remove a build-output redirection from a lazy mount",
		Args:  exactArgs(1, "gs mount redirect remove <path>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runMountRedirectRemove(cmd.Context(), *opts, redirectRemoveWorkspace, args[0])
		},
	}
	redirectRemoveCmd.Flags().StringVar(&redirectRemoveWorkspace, "workspace", "", "target lazy workspace (id or directory); default: current directory")
	withSchemaOutput[mountRedirectChangeOutput](redirectRemoveCmd)

	redirectFixupCmd := &cobra.Command{
		Use:   "fixup [dir|id]",
		Short: "Re-apply and repair configured build-output redirections on a mounted workspace",
		Args:  maxArgs(1, "gs mount redirect fixup [dir|id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) > 0 {
				selector = args[0]
			}
			return r.runMountRedirectFixup(cmd.Context(), *opts, selector)
		},
	}
	withSchemaOutput[mountRedirectListOutput](redirectFixupCmd)

	redirectCmd.AddCommand(redirectAddCmd, redirectListCmd, redirectRemoveCmd, redirectFixupCmd)

	restartCmd := &cobra.Command{
		Use:   "restart",
		Short: "Gracefully restart the mount supervisor without unmounting lazy workspaces",
		Args:  noArgs("gs mount restart"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runMountRestart(cmd.Context(), *opts)
		},
	}
	withSchemaOutput[mountRestartOutput](restartCmd)

	mountCmd.AddCommand(listCmd, statusCmd, discardCmd, restartCmd, topCmd, changesCmd, redirectCmd)

	unmountCmd := &cobra.Command{
		Use:   "unmount <dir|id>",
		Short: "Unmount a lazy workspace; the workspace is kept",
		Args:  exactArgs(1, "gs unmount <dir|id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runUnmount(cmd.Context(), *opts, args[0])
		},
	}
	fetchWorkspace := ""
	fetchCmd := &cobra.Command{
		Use:   "fetch [path...]",
		Short: "Fetch a lazy workspace's files into the local cache, for offline work or a build",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runMountFetch(cmd.Context(), *opts, fetchWorkspace, args)
		},
	}
	fetchCmd.Flags().StringVar(&fetchWorkspace, "workspace", "", "the lazy workspace (id or directory); default: the one around the current directory")
	restoreAll := false
	restoreCmd := &cobra.Command{
		Use:   "restore <path>... | --all",
		Short: "Drop local edits in a lazy workspace, so the base shows again",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runRestore(cmd.Context(), *opts, args, restoreAll)
		},
	}
	restoreCmd.Flags().BoolVar(&restoreAll, "all", false, "drop every local edit")
	mountdTakeover := false
	mountdCmd := &cobra.Command{
		Use:    "mountd",
		Short:  "Run the mount supervisor, the one process that serves a user's lazy workspaces",
		Hidden: true,
		Args:   noArgs("gs mountd"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if mountdTakeover {
				return r.runMountSupervisorTakeover(cmd.Context())
			}
			return r.runMountSupervisor(cmd.Context())
		},
	}
	mountdCmd.Flags().BoolVar(&mountdTakeover, "takeover", false, "gracefully take over live mounts from an already-running mount supervisor")
	checkpointMessage := ""
	checkpointCmd := &cobra.Command{
		Use:   "checkpoint",
		Short: "Save a lazy workspace's edits on this machine, to rewind to or fork later",
		Long: "gs checkpoint saves the workspace's edits (what gs status reports) on this machine; nothing is uploaded. " +
			"gs also takes one by itself before sync, switch, restore and rewind replace the workspace's files. " +
			"gs rewind [n] puts the workspace back to a checkpoint, and gs fork <n> <dir> mounts a new workspace from one.",
		Args: noArgs("gs checkpoint [-m message]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runCheckpoint(cmd.Context(), *opts, checkpointMessage)
		},
	}
	checkpointCmd.Flags().StringVarP(&checkpointMessage, "message", "m", "", "what the checkpoint is, for gs checkpoint list")
	checkpointCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List the workspace's checkpoints, newest first",
		Args:  noArgs("gs checkpoint list"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runCheckpointList(*opts)
		},
	})
	rewindCmd := &cobra.Command{
		Use:   "rewind [checkpoint]",
		Short: "Put a lazy workspace back to a checkpoint (default: the newest that differs from now)",
		Long: "gs rewind replaces the workspace's edits with a checkpoint's, on the same base. What it replaces is " +
			"saved as a checkpoint first, so a rewind can be undone with another. A checkpoint from before gs sync moved " +
			"the workspace is opened with gs fork instead.",
		Args: maxArgs(1, "gs rewind [checkpoint]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) == 1 {
				selector = args[0]
			}
			return r.runRewind(cmd.Context(), *opts, selector)
		},
	}
	forkCmd := &cobra.Command{
		Use:   "fork <checkpoint> <dir>",
		Short: "Mount a new lazy workspace at dir showing a checkpoint, on the base it was taken on",
		Args:  exactArgs(2, "gs fork <checkpoint> <dir>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runFork(cmd.Context(), *opts, args[0], args[1])
		},
	}
	cacheCmd := &cobra.Command{
		Use:   "cache",
		Short: "Show or prune this machine's object cache, shared by every workspace",
		Long: "The object cache (~/.cache/gitslice) holds file content for every workspace and lazy mount on this machine. " +
			"Once it is larger than GS_CACHE_MAX (default 10G; off turns pruning off), gs removes the least recently used " +
			"content, at most once an hour. Content only this machine has (lazy workspaces' checkpoints, sync conflicts) " +
			"is never removed, nor is anything used in the last six hours.",
		Args: noArgs("gs cache status|prune"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runCacheStatus(*opts)
		},
	}
	cacheCmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show the cache's size, its limit and how many objects are pinned",
		Args:  noArgs("gs cache status"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runCacheStatus(*opts)
		},
	})
	pruneMax, pruneDryRun := "", false
	pruneCmd := &cobra.Command{
		Use:   "prune",
		Short: "Remove least recently used content until the cache is under its limit",
		Args:  noArgs("gs cache prune [--max SIZE] [--dry-run]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return r.runCachePrune(*opts, pruneMax, pruneDryRun)
		},
	}
	pruneCmd.Flags().StringVar(&pruneMax, "max", "", "prune down from this size instead of GS_CACHE_MAX (e.g. 2G)")
	pruneCmd.Flags().BoolVar(&pruneDryRun, "dry-run", false, "say what would be removed, and remove nothing")
	cacheCmd.AddCommand(pruneCmd)
	return []*cobra.Command{mountCmd, unmountCmd, fetchCmd, restoreCmd, mountdCmd, checkpointCmd, rewindCmd, forkCmd, cacheCmd}
}
