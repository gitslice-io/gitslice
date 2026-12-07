package stack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// LazyHandle describes an enclosing lazy workspace without importing
// internal/cmd/mount. Raw optionally carries the host's opaque
// *mount.LazyWorkspace pointer for forwarding into host callbacks.
type LazyHandle struct {
	BaseCommit string
	Raw        any
}

// LazyEditsSnapshot carries an opaque lazy-workspace edits snapshot along with
// whether it came from a live mount daemon.
type LazyEditsSnapshot struct {
	LiveMount bool
	Raw       any
}

// LazySwitchOptions configures SwitchLazyWorkspaceWithDiff so callers can pass
// a pre-fetched edits snapshot without re-querying the daemon.
type LazySwitchOptions struct {
	EditsSnap *LazyEditsSnapshot
}

// SwitchOutput is the structured JSON output for `gs switch` and `gs insert`,
// preserving the exact field names and tags of root changesetOutput.
type SwitchOutput struct {
	ChangesetID    string `json:"changeset_id"`
	PatchsetID     string `json:"patchset_id,omitempty"`
	PatchsetNumber int64  `json:"patchset_number,omitempty"`
	StackID        string `json:"dependency_id,omitempty"`
	WebURL         string `json:"web_url,omitempty"`
}

// Deps supplies host CLI, worktree, and lazy-workspace callbacks so package
// stack stays isolated from root cli and sibling command packages.
type Deps struct {
	// WorktreeHost returns the worktree.Host used for workspace file scanning,
	// snapshot materialization, conflict materialization, and overlay reads.
	WorktreeHost func() worktree.Host

	// AuthContext attaches bearer credentials from cfg onto ctx for direct gRPC calls.
	// Optional: falls back to attaching Bearer <cfg.Token> metadata when nil.
	AuthContext func(ctx context.Context, cfg workspace.UserConfig) context.Context

	// ObjectCache opens this machine's shared client object cache.
	// Optional: falls back to WorktreeHost().ObjectCache when nil.
	ObjectCache func() (*clientcache.ObjectCache, error)

	// LoadLocalState loads user config, workspace config, and workspace state.
	// Optional: falls back to app.ReadUserConfig, app.ReadWorkspaceConfig, and ReadWorkspaceState.
	LoadLocalState func() (workspace.UserConfig, workspace.Config, workspace.State, error)

	// WorkspaceRoot resolves the enclosing workspace root directory.
	// Optional: falls back to WorktreeHost().WorkspaceRoot or workspace.FindRoot(app.Cwd()).
	WorkspaceRoot func() (string, error)

	// ReadWorkspaceState reads .gs/state.json.
	// Optional: falls back to WorktreeHost().ReadWorkspaceState or reading .gs/state.json.
	ReadWorkspaceState func() (workspace.State, error)
	// WriteWorkspaceState writes .gs/state.json.
	// Optional: falls back to WorktreeHost().WriteWorkspaceState or writing .gs/state.json.
	WriteWorkspaceState func(state workspace.State) error
	// WriteWorkspaceConfig writes .gs/slice.json.
	// Optional: falls back to writing .gs/slice.json under WorkspaceRoot.
	WriteWorkspaceConfig func(ws workspace.Config) error
	// ReadBaseSnapshot reads .gs/base_snapshot.json.
	// Optional: falls back to WorktreeHost().ReadBaseSnapshot or workspace.ReadBaseSnapshot.
	ReadBaseSnapshot func() (workspace.BaseSnapshot, error)
	// ReadStackBaseSnapshot reads the base snapshot during stack switch
	// (distinct seam for test hooks counting base_snapshot.json reads).
	// Optional: falls back to ReadBaseSnapshot.
	ReadStackBaseSnapshot func() (workspace.BaseSnapshot, error)
	// WriteBaseSnapshot writes .gs/base_snapshot.json.
	// Optional: falls back to WorktreeHost().WriteBaseSnapshot or workspace.WriteBaseSnapshot.
	WriteBaseSnapshot func(snapshot workspace.BaseSnapshot) error
	// ReadWorkspaceConflictState reads .gs/conflicts.json and reports whether
	// any unresolved conflicts are recorded.
	// Optional: falls back to reading .gs/conflicts.json under WorkspaceRoot.
	ReadWorkspaceConflictState func() (workspace.ConflictState, bool, error)
	// WriteWorkspaceConflictState writes .gs/conflicts.json.
	// Optional: falls back to WorktreeHost().WriteWorkspaceConflictState or writing .gs/conflicts.json.
	WriteWorkspaceConflictState func(state workspace.ConflictState) error
	// ClearWorkspaceConflictState removes .gs/conflicts.json.
	// Optional: falls back to WorktreeHost().ClearWorkspaceConflictState or removing .gs/conflicts.json.
	ClearWorkspaceConflictState func() error
	// CommitWorkspaceBase updates slice.json, base_snapshot.json, state.json,
	// and optional conflicts.json to the same BaseCommitID in one step.
	// Optional: falls back to writing each metadata file via the callbacks above.
	CommitWorkspaceBase func(ws workspace.Config, state workspace.State, snapshot workspace.BaseSnapshot, conflicts *workspace.ConflictState) error

	// CurrentLazyWorkspace returns the enclosing lazy workspace handle, or nil
	// in an eager checkout workspace.
	CurrentLazyWorkspace func() (*LazyHandle, error)
	// FetchEditsSnapshotAllowOffline fetches raw edits from lw, allowing offline
	// fallback when the mount daemon is unreachable.
	FetchEditsSnapshotAllowOffline func(lw *LazyHandle) (*LazyEditsSnapshot, error)
	// FetchEditsSnapshot fetches raw edits from lw's live mount daemon.
	FetchEditsSnapshot func(lw *LazyHandle) (*LazyEditsSnapshot, error)
	// ReportedEditsAgainstAncestors computes filtered local edits in lw relative
	// to ancestorEdits using a pre-fetched edits snapshot.
	ReportedEditsAgainstAncestors func(ctx context.Context, lw *LazyHandle, ws workspace.Config, snap *LazyEditsSnapshot, ancestorEdits []*corev1.FileEdit) (worktree.Edits, error)
	// LazyFileEditsDiff computes a lazyfs base-entry diff for applying edits onto lw.
	LazyFileEditsDiff func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, lw *LazyHandle, newManifest *lazyfs.Manifest, edits []*corev1.FileEdit) (map[string]*lazyfs.BaseEntry, error)
	// SwitchLazyWorkspaceWithDiff applies a precomputed diff to a lazy workspace.
	SwitchLazyWorkspaceWithDiff func(ctx context.Context, lw *LazyHandle, ws workspace.Config, newManifest *lazyfs.Manifest, diff map[string]*lazyfs.BaseEntry, opts LazySwitchOptions) error
	// SwitchLazyWorkspace switches a lazy workspace to match snapshot (and optional newManifest).
	SwitchLazyWorkspace func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, lw *LazyHandle, newManifest *lazyfs.Manifest, snapshot workspace.BaseSnapshot) error

	// CurrentPatchsetChecks optionally overrides listing check runs for `gs stack`.
	// Optional: falls back to CurrentPatchsetChecks using CheckServiceClient.
	CurrentPatchsetChecks func(ctx context.Context, conn *grpc.ClientConn, changesetID, patchsetID string) []CheckOutput
}

// NewCommands builds the top-level dependency-stack commands:
// stack, deps, update-dependents (restack), switch, up, down, top, bottom,
// move, reorder, insert, and detach.
func NewCommands(app clibase.App, opts *clibase.Options, deps Deps) []*cobra.Command {
	depsCmd := &cobra.Command{
		Use:   "deps [dependency-tree]",
		Short: "Show dependent changesets",
		Args:  clibase.MaxArgs(1, "gs deps [dependency-tree]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunShow(app, deps, cmd.Context(), *opts, id)
		},
	}

	stackCmd := &cobra.Command{
		Use:   "stack [dependency-tree]",
		Short: "Show the dependency stack with titles, checks, approvals, and links",
		Args:  clibase.MaxArgs(1, "gs stack [dependency-tree]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := ""
			if len(args) > 0 {
				id = args[0]
			}
			return RunOverview(app, deps, cmd.Context(), *opts, id)
		},
	}
	clibase.WithSchemaOutput[StackOverviewOutput](stackCmd)

	restackChildren := false
	restackAll := false
	restackContinue := false
	updateDependentsCmd := &cobra.Command{
		Use:     "update-dependents [changeset]",
		Aliases: []string{"restack"},
		Short:   "Replay dependent changesets onto current base patchsets",
		Args:    clibase.MaxArgs(1, "gs update-dependents [changeset] [--children|--all|--continue]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if restackContinue {
				if len(args) > 0 || restackChildren || restackAll {
					return clibase.UserError("invalid_args", "--continue cannot be combined with [changeset], --children, or --all", "Run gs restack --continue after resolving conflicts.")
				}
				return RunRestackContinue(app, deps, cmd.Context(), *opts)
			}
			entry := ""
			if len(args) > 0 {
				entry = args[0]
			}
			return RunRestack(app, deps, cmd.Context(), *opts, entry, restackChildren, restackAll)
		},
	}
	updateDependentsCmd.Flags().BoolVar(&restackChildren, "children", restackChildren, "update the selected changeset and dependents")
	updateDependentsCmd.Flags().BoolVar(&restackAll, "all", restackAll, "update all sibling dependency subtrees")
	updateDependentsCmd.Flags().BoolVar(&restackContinue, "continue", restackContinue, "upload resolved conflicts for the active changeset and resume restacking dependents")

	switchCmd := &cobra.Command{
		Use:   "switch <changeset>",
		Short: "Set the active changeset",
		Args:  clibase.ExactArgs(1, "gs switch <changeset>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunSwitch(app, deps, cmd.Context(), *opts, args[0])
		},
	}

	upCmd := &cobra.Command{
		Use:   "up [changeset]",
		Short: "Switch to a dependent changeset",
		Args:  clibase.MaxArgs(1, "gs up [changeset]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			entry := ""
			if len(args) > 0 {
				entry = args[0]
			}
			return RunUp(app, deps, cmd.Context(), *opts, entry)
		},
	}

	downCmd := &cobra.Command{
		Use:   "down [steps]",
		Short: "Switch to a base changeset",
		Args:  clibase.MaxArgs(1, "gs down [steps]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			steps := 1
			if len(args) > 0 {
				var err error
				steps, err = clibase.ParsePositiveIntArg("steps", args[0])
				if err != nil {
					return err
				}
			}
			return RunDown(app, deps, cmd.Context(), *opts, steps)
		},
	}

	topCmd := &cobra.Command{
		Use:   "top",
		Short: "Switch to the top dependent changeset on the current path",
		Args:  clibase.NoArgs("gs top"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunTop(app, deps, cmd.Context(), *opts)
		},
	}

	bottomCmd := &cobra.Command{
		Use:   "bottom",
		Short: "Switch to the root changeset",
		Args:  clibase.NoArgs("gs bottom"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunBottom(app, deps, cmd.Context(), *opts)
		},
	}

	moveOnto := ""
	moveBefore := ""
	moveUp := false
	moveDown := false
	moveSiblingOrder := int64(0)
	moveCmd := &cobra.Command{
		Use:   "move [changeset]",
		Short: "Move or swap a changeset within the dependency tree",
		Args:  clibase.MaxArgs(1, "gs move [changeset] [--onto <base|root> | --before <changeset> | --up | --down]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			entry := ""
			if len(args) > 0 {
				entry = args[0]
			}
			return RunMoveWithOptions(app, deps, cmd.Context(), *opts, entry, StackMoveOptions{
				Onto:    moveOnto,
				OntoSet: cmd.Flags().Changed("onto"),
				Before:  moveBefore,
				Up:      moveUp,
				Down:    moveDown,
				Order:   moveSiblingOrder,
			})
		},
	}
	moveCmd.Flags().StringVar(&moveOnto, "onto", moveOnto, "new base changeset or root")
	moveCmd.Flags().StringVar(&moveBefore, "before", moveBefore, "insert immediately below this changeset")
	moveCmd.Flags().BoolVar(&moveUp, "up", moveUp, "swap one step toward the top of the stack")
	moveCmd.Flags().BoolVar(&moveDown, "down", moveDown, "swap one step toward the base of the stack")
	moveCmd.Flags().Int64Var(&moveSiblingOrder, "order", moveSiblingOrder, "sibling order under the new base")

	reorderCmd := &cobra.Command{
		Use:   "reorder <changeset> <changeset> [changeset...]",
		Short: "Reorder changesets in the active dependency tree from base to top",
		Args:  clibase.MinArgs(2, "gs reorder <changeset> <changeset> [changeset...]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunReorder(app, deps, cmd.Context(), *opts, args)
		},
	}
	clibase.WithSchemaOutput[StackOutput](reorderCmd)

	insertParent := ""
	insertMessage := ""
	insertTitle := ""
	insertCmd := &cobra.Command{
		Use:   "insert --base <changeset> --message <title>",
		Short: "Insert a new base changeset before the active dependent",
		Args:  clibase.NoArgs("gs insert --base <changeset> --message <title>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			msg, err := clibase.ReconcileTitleMessageFlags(cmd, "message", insertMessage, "title", insertTitle)
			if err != nil {
				return err
			}
			return RunInsert(app, deps, cmd.Context(), *opts, insertParent, msg)
		},
	}
	insertCmd.Flags().StringVar(&insertParent, "base", insertParent, "base changeset id or handle")
	insertCmd.Flags().StringVarP(&insertMessage, "message", "m", insertMessage, "changeset title")
	insertCmd.Flags().StringVar(&insertTitle, "title", insertTitle, "alias for --message")

	detachMessage := ""
	detachTitle := ""
	detachCmd := &cobra.Command{
		Use:   "detach <changeset>",
		Short: "Detach a dependent changeset into a new dependency tree",
		Args:  clibase.ExactArgs(1, "gs detach <changeset>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			msg, err := clibase.ReconcileTitleMessageFlags(cmd, "message", detachMessage, "title", detachTitle)
			if err != nil {
				return err
			}
			return RunDetach(app, deps, cmd.Context(), *opts, args[0], msg)
		},
	}
	detachCmd.Flags().StringVarP(&detachMessage, "message", "m", detachMessage, "new dependency title")
	detachCmd.Flags().StringVar(&detachTitle, "title", detachTitle, "alias for --message")

	return []*cobra.Command{
		stackCmd,
		depsCmd,
		updateDependentsCmd,
		switchCmd,
		upCmd,
		downCmd,
		topCmd,
		bottomCmd,
		moveCmd,
		reorderCmd,
		insertCmd,
		detachCmd,
	}
}

func (d Deps) worktreeHost(app clibase.App) worktree.Host {
	if d.WorktreeHost != nil {
		return d.WorktreeHost()
	}
	h := worktree.Host{
		AuthContext: d.authContext,
		ObjectCache: d.ObjectCache,
	}
	if app != nil {
		h.Dir = app.Cwd()
		h.Home = app.HomeDir()
		h.Stdout = app.Stdout()
		h.Stderr = app.Stderr()
		h.Cwd = app.Cwd
		h.HomeDir = func() (string, error) { return app.HomeDir(), nil }
		h.ReadUserConfig = app.ReadUserConfig
		h.ReadWorkspaceConfig = app.ReadWorkspaceConfig
	}
	if d.WorkspaceRoot != nil {
		h.WorkspaceRoot = d.WorkspaceRoot
	}
	if d.ReadWorkspaceState != nil {
		h.ReadWorkspaceState = d.ReadWorkspaceState
	}
	if d.WriteWorkspaceState != nil {
		h.WriteWorkspaceState = d.WriteWorkspaceState
	}
	if d.ReadBaseSnapshot != nil {
		h.ReadBaseSnapshot = d.ReadBaseSnapshot
	}
	if d.WriteBaseSnapshot != nil {
		h.WriteBaseSnapshot = d.WriteBaseSnapshot
	}
	if d.WriteWorkspaceConflictState != nil {
		h.WriteWorkspaceConflictState = d.WriteWorkspaceConflictState
	}
	if d.ClearWorkspaceConflictState != nil {
		h.ClearWorkspaceConflictState = d.ClearWorkspaceConflictState
	}
	return h
}

func (d Deps) authContext(ctx context.Context, cfg workspace.UserConfig) context.Context {
	if d.AuthContext != nil {
		return d.AuthContext(ctx, cfg)
	}
	if token := strings.TrimSpace(cfg.Token); token != "" {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	return ctx
}

func (d Deps) objectCache(app clibase.App) (*clientcache.ObjectCache, error) {
	if d.ObjectCache != nil {
		return d.ObjectCache()
	}
	if d.WorktreeHost != nil {
		if h := d.WorktreeHost(); h.ObjectCache != nil {
			return h.ObjectCache()
		}
	}
	if app != nil && strings.TrimSpace(app.HomeDir()) != "" {
		return clientcache.New(clientcache.DefaultRoot(app.HomeDir(), app.Getenv))
	}
	return nil, fmt.Errorf("object cache is not configured")
}

func (d Deps) workspaceRoot(app clibase.App) (string, error) {
	if d.WorkspaceRoot != nil {
		return d.WorkspaceRoot()
	}
	if d.WorktreeHost != nil {
		if h := d.WorktreeHost(); h.WorkspaceRoot != nil {
			return h.WorkspaceRoot()
		}
	}
	if app == nil {
		return "", clibase.UserError("not_in_workspace", "not in a gitslice workspace", "Run gs init <slice|account:slice>.")
	}
	root, err := workspace.FindRoot(app.Cwd())
	return root, worktree.TranslateWorkspaceError(err)
}

func (d Deps) readWorkspaceState(app clibase.App) (workspace.State, error) {
	if d.ReadWorkspaceState != nil {
		return d.ReadWorkspaceState()
	}
	if d.WorktreeHost != nil {
		if h := d.WorktreeHost(); h.ReadWorkspaceState != nil {
			return h.ReadWorkspaceState()
		}
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return workspace.State{}, err
	}
	var st workspace.State
	if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &st); err != nil {
		return workspace.State{}, worktree.TranslateWorkspaceError(err)
	}
	return st, nil
}

func (d Deps) writeWorkspaceState(app clibase.App, state workspace.State) error {
	if d.WriteWorkspaceState != nil {
		return d.WriteWorkspaceState(state)
	}
	if d.WorktreeHost != nil {
		if h := d.WorktreeHost(); h.WriteWorkspaceState != nil {
			return h.WriteWorkspaceState(state)
		}
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return err
	}
	dir := filepath.Join(root, ".gs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return workspace.WriteJSONFile(filepath.Join(dir, "state.json"), state, 0o644)
}

func (d Deps) writeWorkspaceConfig(app clibase.App, ws workspace.Config) error {
	if d.WriteWorkspaceConfig != nil {
		return d.WriteWorkspaceConfig(ws)
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return err
	}
	dir := filepath.Join(root, ".gs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return workspace.WriteJSONFile(filepath.Join(dir, "slice.json"), ws, 0o644)
}

func (d Deps) readBaseSnapshot(app clibase.App) (workspace.BaseSnapshot, error) {
	if d.ReadBaseSnapshot != nil {
		return d.ReadBaseSnapshot()
	}
	if d.WorktreeHost != nil {
		if h := d.WorktreeHost(); h.ReadBaseSnapshot != nil {
			return h.ReadBaseSnapshot()
		}
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return workspace.BaseSnapshot{}, err
	}
	snap, err := workspace.ReadBaseSnapshot(root)
	return snap, worktree.TranslateWorkspaceError(err)
}

func (d Deps) readStackBaseSnapshot(app clibase.App) (workspace.BaseSnapshot, error) {
	if d.ReadStackBaseSnapshot != nil {
		return d.ReadStackBaseSnapshot()
	}
	return d.readBaseSnapshot(app)
}

func (d Deps) writeBaseSnapshot(app clibase.App, snapshot workspace.BaseSnapshot) error {
	if d.WriteBaseSnapshot != nil {
		return d.WriteBaseSnapshot(snapshot)
	}
	if d.WorktreeHost != nil {
		if h := d.WorktreeHost(); h.WriteBaseSnapshot != nil {
			return h.WriteBaseSnapshot(snapshot)
		}
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return err
	}
	return workspace.WriteBaseSnapshot(root, snapshot)
}

func (d Deps) readWorkspaceConflictState(app clibase.App) (workspace.ConflictState, bool, error) {
	if d.ReadWorkspaceConflictState != nil {
		return d.ReadWorkspaceConflictState()
	}
	var state workspace.ConflictState
	root, err := d.workspaceRoot(app)
	if err != nil {
		return state, false, err
	}
	err = workspace.ReadJSONFile(filepath.Join(root, ".gs", "conflicts.json"), &state)
	if errors.Is(err, os.ErrNotExist) {
		return state, false, nil
	}
	if err != nil {
		return state, false, err
	}
	return state, len(state.Conflicts) > 0, nil
}

func (d Deps) writeWorkspaceConflictState(app clibase.App, state workspace.ConflictState) error {
	if d.WriteWorkspaceConflictState != nil {
		return d.WriteWorkspaceConflictState(state)
	}
	if d.WorktreeHost != nil {
		if h := d.WorktreeHost(); h.WriteWorkspaceConflictState != nil {
			return h.WriteWorkspaceConflictState(state)
		}
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return err
	}
	dir := filepath.Join(root, ".gs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return workspace.WriteJSONFile(filepath.Join(dir, "conflicts.json"), state, 0o644)
}

func (d Deps) clearWorkspaceConflictState(app clibase.App) error {
	if d.ClearWorkspaceConflictState != nil {
		return d.ClearWorkspaceConflictState()
	}
	if d.WorktreeHost != nil {
		if h := d.WorktreeHost(); h.ClearWorkspaceConflictState != nil {
			return h.ClearWorkspaceConflictState()
		}
	}
	root, err := d.workspaceRoot(app)
	if err != nil {
		return err
	}
	err = os.Remove(filepath.Join(root, ".gs", "conflicts.json"))
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (d Deps) commitWorkspaceBase(app clibase.App, ws workspace.Config, state workspace.State, snapshot workspace.BaseSnapshot, conflicts *workspace.ConflictState) error {
	if d.CommitWorkspaceBase != nil {
		return d.CommitWorkspaceBase(ws, state, snapshot, conflicts)
	}
	commitID := clibase.FirstNonEmpty(snapshot.CommitID, state.BaseCommitID, ws.BaseCommitID)
	if commitID != "" {
		ws.BaseCommitID = commitID
		state.BaseCommitID = commitID
		snapshot.CommitID = commitID
	}
	if err := d.writeWorkspaceConfig(app, ws); err != nil {
		return err
	}
	if err := d.writeBaseSnapshot(app, snapshot); err != nil {
		return err
	}
	if err := d.writeWorkspaceState(app, state); err != nil {
		return err
	}
	if conflicts != nil {
		if len(conflicts.Conflicts) > 0 {
			if err := d.writeWorkspaceConflictState(app, *conflicts); err != nil {
				return err
			}
		} else if err := d.clearWorkspaceConflictState(app); err != nil {
			return err
		}
	}
	return nil
}

func (d Deps) loadLocalState(app clibase.App) (workspace.UserConfig, workspace.Config, workspace.State, error) {
	if d.LoadLocalState != nil {
		return d.LoadLocalState()
	}
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, err
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, err
	}
	state, err := d.readWorkspaceState(app)
	if err != nil {
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, err
	}
	return cfg, ws, state, nil
}

func (d Deps) currentLazyWorkspace() (*LazyHandle, error) {
	if d.CurrentLazyWorkspace == nil {
		return nil, nil
	}
	return d.CurrentLazyWorkspace()
}

func (d Deps) fetchEditsSnapshotAllowOffline(lw *LazyHandle) (*LazyEditsSnapshot, error) {
	if d.FetchEditsSnapshotAllowOffline == nil {
		return nil, fmt.Errorf("lazy edits snapshot loader is not configured")
	}
	return d.FetchEditsSnapshotAllowOffline(lw)
}

func (d Deps) fetchEditsSnapshot(lw *LazyHandle) (*LazyEditsSnapshot, error) {
	if d.FetchEditsSnapshot == nil {
		return nil, fmt.Errorf("live lazy edits snapshot loader is not configured")
	}
	return d.FetchEditsSnapshot(lw)
}

func (d Deps) reportedEditsAgainstAncestors(ctx context.Context, lw *LazyHandle, ws workspace.Config, snap *LazyEditsSnapshot, ancestorEdits []*corev1.FileEdit) (worktree.Edits, error) {
	if d.ReportedEditsAgainstAncestors == nil {
		return worktree.Edits{}, fmt.Errorf("lazy reported edits loader is not configured")
	}
	return d.ReportedEditsAgainstAncestors(ctx, lw, ws, snap, ancestorEdits)
}

func (d Deps) lazyFileEditsDiff(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, lw *LazyHandle, newManifest *lazyfs.Manifest, edits []*corev1.FileEdit) (map[string]*lazyfs.BaseEntry, error) {
	if d.LazyFileEditsDiff == nil {
		return nil, fmt.Errorf("lazy file edits diff handler is not configured")
	}
	return d.LazyFileEditsDiff(ctx, conn, cfg, ws, lw, newManifest, edits)
}

func (d Deps) switchLazyWorkspaceWithDiff(ctx context.Context, lw *LazyHandle, ws workspace.Config, newManifest *lazyfs.Manifest, diff map[string]*lazyfs.BaseEntry, opts LazySwitchOptions) error {
	if d.SwitchLazyWorkspaceWithDiff == nil {
		return fmt.Errorf("lazy workspace diff switch handler is not configured")
	}
	return d.SwitchLazyWorkspaceWithDiff(ctx, lw, ws, newManifest, diff, opts)
}

func (d Deps) switchLazyWorkspace(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, lw *LazyHandle, newManifest *lazyfs.Manifest, snapshot workspace.BaseSnapshot) error {
	if d.SwitchLazyWorkspace == nil {
		return fmt.Errorf("lazy workspace switch handler is not configured")
	}
	return d.SwitchLazyWorkspace(ctx, conn, cfg, ws, lw, newManifest, snapshot)
}

func (d Deps) currentPatchsetChecks(ctx context.Context, conn *grpc.ClientConn, changesetID, patchsetID string) []CheckOutput {
	if d.CurrentPatchsetChecks != nil {
		return d.CurrentPatchsetChecks(ctx, conn, changesetID, patchsetID)
	}
	return CurrentPatchsetChecks(ctx, conn, changesetID, patchsetID)
}
