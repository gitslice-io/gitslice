package mount

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// InitChangesetTarget describes a resolved --changeset target passed to
// `gs init --lazy` or `gs mount`.
type InitChangesetTarget struct {
	Changeset    *corev1.Changeset
	Stack        *corev1.ChangesetStack
	BaseCommitID string
}

// CheckoutListing holds the slice metadata, commit ID, and tree entries
// returned by a checkout header or listing request.
type CheckoutListing struct {
	Slice    *corev1.Slice
	CommitID string
	Entries  []*corev1.TreeEntry
}

// CheckpointEdit describes a single file upsert or delete recorded in a
// local lazy-workspace checkpoint.
type CheckpointEdit struct {
	Op          string `json:"op"` // upsert or delete
	Path        string `json:"path"`
	ContentHash string `json:"content_hash,omitempty"`
	Mode        uint32 `json:"mode,omitempty"`
}

// AncestorAgentGuide describes a hydrated ancestor guide mirrored under .gs.
type AncestorAgentGuide struct {
	LocalPath  string `json:"local_path"`
	SourcePath string `json:"source_path"`
}

// AgentMetadata holds optional agent guide and config paths reported by
// `gs mount --json`.
type AgentMetadata struct {
	AgentGuides         []string
	AncestorAgentGuides []AncestorAgentGuide
	AgentConfigs        []string
}

// Deps supplies host CLI callbacks and runtime overrides that the mount
// command domain needs without importing the root cli package.
type Deps struct {
	// Home is the explicit home override (e.g. Runner.Home in isolated tests);
	// empty for normal host runs so XDG_DATA_HOME / XDG_RUNTIME_DIR apply.
	Home string
	// Env is the explicit environment override map (e.g. Runner.Env); nil for host runs.
	Env map[string]string
	// Insecure allows plaintext gRPC connections to non-loopback servers.
	Insecure bool
	// InsecureFromContext inspects ctx for per-invocation --insecure state.
	InsecureFromContext func(ctx context.Context) bool

	// ObjectCache opens this machine's shared client object cache.
	ObjectCache func() (*clientcache.ObjectCache, error)
	// PruneObjectCache optionally triggers best-effort object cache pruning.
	PruneObjectCache func()
	// DialLazy dials a read-only gRPC connection for mountd on-demand reads.
	DialLazy func(serverAddr string, insecure bool) (*grpc.ClientConn, error)
	// AuthContext attaches bearer credentials from cfg onto ctx.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context

	// ReceiveCheckoutListingAt fetches the slice listing at commitID (or head when empty).
	ReceiveCheckoutListingAt func(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache) (*CheckoutListing, error)
	// ReceiveCheckoutHeaderAt optionally overrides unary header resolution for --lazy-tree.
	ReceiveCheckoutHeaderAt func(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string) (*CheckoutListing, error)
	// ResolveInitChangesetTarget resolves sliceArg and optional --changeset for gs init --lazy / gs mount.
	ResolveInitChangesetTarget func(ctx context.Context, cfg workspace.UserConfig, conn *grpc.ClientConn, sliceArg, changesetArg string) (*InitChangesetTarget, *corev1.SliceRef, error)
	// ResolveStackAncestorEdits resolves ordered ancestor edits for an init --changeset stack.
	ResolveStackAncestorEdits func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, baseCommitID string, stack *corev1.ChangesetStack, targetChangesetID string) ([]*corev1.FileEdit, error)

	// DiscoverAgentMetadata populates agent_guides, ancestor_agent_guides, and
	// agent_configs in `gs mount --json` output.
	DiscoverAgentMetadata func(mountPath, gsDir string, includedPaths []string) AgentMetadata

	// ComputeReportedEdits computes .gitignore- and redirect-filtered workspace edit
	// paths for SwitchLazyWorkspaceWithDiff and returns an opaque payload for checkpointing.
	ComputeReportedEdits func(ctx context.Context, lw *LazyWorkspace, ws workspace.Config, snap *LazyEditsSnapshot) (reportedPaths map[string]bool, reportedPayload any, err error)
	// TakeSwitchCheckpoint saves an automatic checkpoint before replacing workspace files.
	TakeSwitchCheckpoint func(ctx context.Context, lw *LazyWorkspace, ws workspace.Config, message string, existing any, existingLoaded bool, reportedPayload any) error
	// AutoCheckpoint saves a best-effort automatic checkpoint before restore or rebase.
	AutoCheckpoint func(ctx context.Context, lw *LazyWorkspace, reason string, snap *LazyEditsSnapshot)

	// Delegated sibling commands built alongside mount in NewCommands.
	RunCheckpoint     func(ctx context.Context, opts clibase.Options, message string) error
	RunCheckpointList func(opts clibase.Options) error
	RunRewind         func(ctx context.Context, opts clibase.Options, selector string) error
	RunFork           func(ctx context.Context, opts clibase.Options, selector, dir string) error
	RunCacheStatus    func(opts clibase.Options) error
	RunCachePrune     func(opts clibase.Options, maxSize string, dryRun bool) error
}

func (d Deps) insecureFromContext(ctx context.Context) bool {
	if d.InsecureFromContext != nil {
		return d.InsecureFromContext(ctx)
	}
	return false
}

func (d Deps) authContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if d.AuthContext != nil {
		return d.AuthContext(ctx, cfg)
	}
	return ctx
}

func (d Deps) objectCache() (*clientcache.ObjectCache, error) {
	if d.ObjectCache == nil {
		return nil, clibase.UserError("cache_unavailable", "object cache is not configured", "")
	}
	return d.ObjectCache()
}

// NewCommands builds gs mount (with list, status, discard, restart, top,
// changes, and redirect), gs unmount, gs fetch, gs restore, hidden gs mountd,
// gs checkpoint, gs rewind, gs fork, and gs cache.
func NewCommands(app clibase.App, opts *clibase.Options, deps Deps) []*cobra.Command {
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
		Args: clibase.RangeArgs(1, 2, "gs mount <dir>  |  gs mount --workspace <id> <dir>  |  gs mount <slice|account:slice> <dir>"),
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
			return RunMountWithOptions(app, deps, cmd.Context(), *opts, RunOptions{
				SliceArg:            slice,
				DirArg:              dir,
				WorkspaceID:         workspaceID,
				Foreground:          foreground,
				Debug:               debug,
				ReadOnly:            readOnlySetting,
				Prefetch:            prefetchSetting,
				Redirects:           redirectSetting,
				AgentConversationID: agentConversationID,
				Backend:             backendSetting,
				LazyTree:            lazyTreeSetting,
				Ensure:              ensure,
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
		Args:  clibase.NoArgs("gs mount list"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMountList(app, deps, *opts)
		},
	}
	statusCmd := &cobra.Command{
		Use:   "status [dir|id]",
		Short: "Show a lazy workspace's mount: base commit, fetches, errors",
		Args:  clibase.MaxArgs(1, "gs mount status [dir|id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) > 0 {
				selector = args[0]
			}
			return runMountStatus(app, deps, cmd.Context(), *opts, selector)
		},
	}
	discardYes := false
	discardCmd := &cobra.Command{
		Use:   "discard <dir|id>",
		Short: "Delete an unmounted lazy workspace and its local edits",
		Args:  clibase.ExactArgs(1, "gs mount discard <dir|id> --yes"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMountDiscard(app, deps, cmd.Context(), *opts, args[0], discardYes)
		},
	}
	discardCmd.Flags().BoolVar(&discardYes, "yes", false, "confirm: the local edits are deleted for good")

	var topInterval time.Duration
	topSort := "fetches"
	topCmd := &cobra.Command{
		Use:   "top [dir|id]",
		Short: "Show top processes accessing a lazy mount and active in-flight fetches",
		Args:  clibase.MaxArgs(1, "gs mount top [dir|id] [--interval 1s] [--sort fetches|bytes|opens]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) > 0 {
				selector = args[0]
			}
			return runMountTop(app, deps, cmd.Context(), *opts, selector, topInterval, topSort)
		},
	}
	topCmd.Flags().DurationVar(&topInterval, "interval", 0, "refresh periodically until interrupted (for example 1s)")
	topCmd.Flags().StringVar(&topSort, "sort", "fetches", "sort processes by: fetches, bytes, or opens")
	clibase.WithSchemaOutput[TopOutput](topCmd)

	var changesSince uint64
	changesCmd := &cobra.Command{
		Use:   "changes [dir|id]",
		Short: "Show recent local-layer changes recorded by a lazy mount's change journal",
		Args:  clibase.MaxArgs(1, "gs mount changes [dir|id] [--since N]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) > 0 {
				selector = args[0]
			}
			return runMountChanges(app, deps, cmd.Context(), *opts, selector, changesSince)
		},
	}
	changesCmd.Flags().Uint64Var(&changesSince, "since", 0, "only return events with sequence number greater than N")
	clibase.WithSchemaOutput[ChangesOutput](changesCmd)

	redirectCmd := &cobra.Command{
		Use:   "redirect",
		Short: "Redirect build-output paths in a lazy mount onto native local disk",
		RunE:  clibase.RequireSubcommand("mount redirect"),
	}
	clibase.MarkSchemaGroup(redirectCmd)

	redirectType, redirectTarget, redirectWorkspace := "auto", "", ""
	redirectAddCmd := &cobra.Command{
		Use:   "add <path>",
		Short: "Redirect a path inside a lazy mount to native local disk",
		Args:  clibase.ExactArgs(1, "gs mount redirect add <path> [--type auto|bind|symlink] [--target <dir>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMountRedirectAdd(app, deps, cmd.Context(), *opts, redirectWorkspace, args[0], redirectType, redirectTarget)
		},
	}
	redirectAddCmd.Flags().StringVar(&redirectType, "type", "auto", "redirection mode: auto, bind (Linux), or symlink")
	redirectAddCmd.Flags().StringVar(&redirectTarget, "target", "", "external native-disk directory (default: managed under mounts/<id>/redirects/<hash>)")
	redirectAddCmd.Flags().StringVar(&redirectWorkspace, "workspace", "", "target lazy workspace (id or directory); default: current directory")
	clibase.WithSchemaOutput[RedirectChangeOutput](redirectAddCmd)

	redirectListCmd := &cobra.Command{
		Use:   "list [dir|id]",
		Short: "List build-output redirections configured for a lazy mount",
		Args:  clibase.MaxArgs(1, "gs mount redirect list [dir|id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) > 0 {
				selector = args[0]
			}
			return runMountRedirectList(app, deps, cmd.Context(), *opts, selector)
		},
	}
	clibase.WithSchemaOutput[RedirectListOutput](redirectListCmd)

	redirectRemoveWorkspace := ""
	redirectRemoveCmd := &cobra.Command{
		Use:   "remove <path>",
		Short: "Remove a build-output redirection from a lazy mount",
		Args:  clibase.ExactArgs(1, "gs mount redirect remove <path>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMountRedirectRemove(app, deps, cmd.Context(), *opts, redirectRemoveWorkspace, args[0])
		},
	}
	redirectRemoveCmd.Flags().StringVar(&redirectRemoveWorkspace, "workspace", "", "target lazy workspace (id or directory); default: current directory")
	clibase.WithSchemaOutput[RedirectChangeOutput](redirectRemoveCmd)

	redirectFixupCmd := &cobra.Command{
		Use:   "fixup [dir|id]",
		Short: "Re-apply and repair configured build-output redirections on a mounted workspace",
		Args:  clibase.MaxArgs(1, "gs mount redirect fixup [dir|id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) > 0 {
				selector = args[0]
			}
			return runMountRedirectFixup(app, deps, cmd.Context(), *opts, selector)
		},
	}
	clibase.WithSchemaOutput[RedirectListOutput](redirectFixupCmd)

	redirectCmd.AddCommand(redirectAddCmd, redirectListCmd, redirectRemoveCmd, redirectFixupCmd)

	restartCmd := &cobra.Command{
		Use:   "restart",
		Short: "Gracefully restart the mount supervisor without unmounting lazy workspaces",
		Args:  clibase.NoArgs("gs mount restart"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMountRestart(app, deps, cmd.Context(), *opts)
		},
	}
	clibase.WithSchemaOutput[RestartOutput](restartCmd)

	mountCmd.AddCommand(listCmd, statusCmd, discardCmd, restartCmd, topCmd, changesCmd, redirectCmd)

	unmountCmd := &cobra.Command{
		Use:   "unmount <dir|id>",
		Short: "Unmount a lazy workspace; the workspace is kept",
		Args:  clibase.ExactArgs(1, "gs unmount <dir|id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunUnmount(app, deps, cmd.Context(), *opts, args[0])
		},
	}
	fetchWorkspace := ""
	fetchCmd := &cobra.Command{
		Use:   "fetch [path...]",
		Short: "Fetch a lazy workspace's files into the local cache, for offline work or a build",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMountFetch(app, deps, cmd.Context(), *opts, fetchWorkspace, args)
		},
	}
	fetchCmd.Flags().StringVar(&fetchWorkspace, "workspace", "", "the lazy workspace (id or directory); default: the one around the current directory")
	restoreAll := false
	restoreCmd := &cobra.Command{
		Use:   "restore <path>... | --all",
		Short: "Drop local edits in a lazy workspace, so the base shows again",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunRestore(app, deps, cmd.Context(), *opts, args, restoreAll)
		},
	}
	restoreCmd.Flags().BoolVar(&restoreAll, "all", false, "drop every local edit")
	mountdTakeover := false
	mountdCmd := &cobra.Command{
		Use:    "mountd",
		Short:  "Run the mount supervisor, the one process that serves a user's lazy workspaces",
		Hidden: true,
		Args:   clibase.NoArgs("gs mountd"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if mountdTakeover {
				return RunSupervisorTakeover(app, deps, cmd.Context())
			}
			return RunSupervisor(app, deps, cmd.Context())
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
		Args: clibase.NoArgs("gs checkpoint [-m message]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if deps.RunCheckpoint == nil {
				return clibase.UserError("unsupported", "checkpoint command is not configured", "")
			}
			return deps.RunCheckpoint(cmd.Context(), *opts, checkpointMessage)
		},
	}
	checkpointCmd.Flags().StringVarP(&checkpointMessage, "message", "m", "", "what the checkpoint is, for gs checkpoint list")
	checkpointCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List the workspace's checkpoints, newest first",
		Args:  clibase.NoArgs("gs checkpoint list"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if deps.RunCheckpointList == nil {
				return clibase.UserError("unsupported", "checkpoint list command is not configured", "")
			}
			return deps.RunCheckpointList(*opts)
		},
	})
	rewindCmd := &cobra.Command{
		Use:   "rewind [checkpoint]",
		Short: "Put a lazy workspace back to a checkpoint (default: the newest that differs from now)",
		Long: "gs rewind replaces the workspace's edits with a checkpoint's, on the same base. What it replaces is " +
			"saved as a checkpoint first, so a rewind can be undone with another. A checkpoint from before gs sync moved " +
			"the workspace is opened with gs fork instead.",
		Args: clibase.MaxArgs(1, "gs rewind [checkpoint]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if deps.RunRewind == nil {
				return clibase.UserError("unsupported", "rewind command is not configured", "")
			}
			selector := ""
			if len(args) == 1 {
				selector = args[0]
			}
			return deps.RunRewind(cmd.Context(), *opts, selector)
		},
	}
	forkCmd := &cobra.Command{
		Use:   "fork <checkpoint> <dir>",
		Short: "Mount a new lazy workspace at dir showing a checkpoint, on the base it was taken on",
		Args:  clibase.ExactArgs(2, "gs fork <checkpoint> <dir>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if deps.RunFork == nil {
				return clibase.UserError("unsupported", "fork command is not configured", "")
			}
			return deps.RunFork(cmd.Context(), *opts, args[0], args[1])
		},
	}
	cacheCmd := &cobra.Command{
		Use:   "cache",
		Short: "Show or prune this machine's object cache, shared by every workspace",
		Long: "The object cache (~/.cache/gitslice) holds file content for every workspace and lazy mount on this machine. " +
			"Once it is larger than GS_CACHE_MAX (default 10G; off turns pruning off), gs removes the least recently used " +
			"content, at most once an hour. Content only this machine has (lazy workspaces' checkpoints, sync conflicts) " +
			"is never removed, nor is anything used in the last six hours.",
		Args: clibase.NoArgs("gs cache status|prune"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if deps.RunCacheStatus == nil {
				return clibase.UserError("unsupported", "cache command is not configured", "")
			}
			return deps.RunCacheStatus(*opts)
		},
	}
	cacheCmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show the cache's size, its limit and how many objects are pinned",
		Args:  clibase.NoArgs("gs cache status"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if deps.RunCacheStatus == nil {
				return clibase.UserError("unsupported", "cache status command is not configured", "")
			}
			return deps.RunCacheStatus(*opts)
		},
	})
	pruneMax, pruneDryRun := "", false
	pruneCmd := &cobra.Command{
		Use:   "prune",
		Short: "Remove least recently used content until the cache is under its limit",
		Args:  clibase.NoArgs("gs cache prune [--max SIZE] [--dry-run]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if deps.RunCachePrune == nil {
				return clibase.UserError("unsupported", "cache prune command is not configured", "")
			}
			return deps.RunCachePrune(*opts, pruneMax, pruneDryRun)
		},
	}
	pruneCmd.Flags().StringVar(&pruneMax, "max", "", "prune down from this size instead of GS_CACHE_MAX (e.g. 2G)")
	pruneCmd.Flags().BoolVar(&pruneDryRun, "dry-run", false, "say what would be removed, and remove nothing")
	cacheCmd.AddCommand(pruneCmd)
	return []*cobra.Command{mountCmd, unmountCmd, fetchCmd, restoreCmd, mountdCmd, checkpointCmd, rewindCmd, forkCmd, cacheCmd}
}

type withCwdApp struct {
	clibase.App
	cwd string
}

func (a withCwdApp) Cwd() string { return a.cwd }

func translateWorkspaceError(err error) error {
	if err == nil {
		return nil
	}
	var reserved *workspace.ReservedPathError
	if errors.As(err, &reserved) {
		return clibase.UserError("reserved_path", reserved.Error(), "Choose a path outside .gs.")
	}
	var damaged *workspace.DamagedError
	if errors.As(err, &damaged) {
		return clibase.UserError("workspace_damaged", damaged.Error(),
			"Restore .gs/slice.json, or move the files you want to keep out and run gs init <slice|account:slice> in a new empty directory.")
	}
	if errors.Is(err, workspace.ErrNotInWorkspace) {
		return clibase.UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account:slice>.")
	}
	var outside *workspace.OutsideSliceError
	if errors.As(err, &outside) {
		return clibase.UserError("outside_slice", outside.Error(), "Use a path under the workspace's bound slice.")
	}
	return err
}

func ensureNotReservedGsPath(p string) error {
	return translateWorkspaceError(workspace.EnsureNotReservedGsPath(p))
}

func cleanConfinedRelPath(rel string) (string, error) {
	out, err := workspace.CleanConfinedRelPath(rel)
	return out, translateWorkspaceError(err)
}

func workspaceRootFrom(dir string) (string, error) {
	root, err := workspace.FindRoot(dir)
	return root, translateWorkspaceError(err)
}

func workspaceRelPath(ws workspace.Config, globalPath string) (string, error) {
	cleaned, err := workspace.CleanGlobalPath(globalPath)
	if err != nil {
		return "", err
	}
	if err := ensureNotReservedGsPath(cleaned); err != nil {
		return "", err
	}
	if paths.InAnyPrefix(ws.IncludedPaths, cleaned) {
		rel := strings.TrimPrefix(cleaned, "/")
		if rel == "" {
			return "", clibase.UserError("outside_slice", "path is outside the workspace slice: "+globalPath, "Use a file path under the workspace's bound slice.")
		}
		return rel, nil
	}
	return "", clibase.UserError("outside_slice", "path is outside the workspace slice: "+globalPath, "Use a path under the workspace's bound slice.")
}

func normalizedSnapshotMode(mode uint32) uint32 {
	if mode == 0 {
		return 0o100644
	}
	return mode
}

func sameWorkspaceMode(base, local uint32) bool {
	if base == local {
		return true
	}
	return workspace.IsSymlinkMode(base) && local == 0o100644
}

func envServerAddrOverride(app clibase.App) string {
	for _, key := range []string{"GS_SERVER_ADDR", "GITSLICE_GRPC_ADDR", "GITSLICE_SERVER_ADDR"} {
		if value := strings.TrimSpace(app.Getenv(key)); value != "" {
			return value
		}
	}
	return ""
}

func workspaceFilesLocation(includedPaths []string) string {
	if len(includedPaths) != 1 {
		return ""
	}
	p := strings.Trim(includedPaths[0], "/")
	if p == "" {
		return ""
	}
	return "./" + p
}

// RedirectPaths returns sorted configured redirect paths for JSON output.
func RedirectPaths(redirects []mountd.Redirect) []string {
	if len(redirects) == 0 {
		return nil
	}
	out := make([]string, 0, len(redirects))
	for _, rd := range redirects {
		if rd.Path != "" {
			out = append(out, rd.Path)
		}
	}
	if len(out) == 0 {
		return nil
	}
	// Preserve sorted output identically to workspace_info.go.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
