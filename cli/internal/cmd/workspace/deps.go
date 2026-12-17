package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// LazyHandle describes a mounted lazy workspace without importing
// internal/cmd/mount. Raw optionally carries the host's opaque
// *mount.LazyWorkspace pointer so host callbacks can forward it directly.
type LazyHandle struct {
	ID         string
	Root       string
	Rec        mountd.Record
	BaseCommit string
	Manifest   *lazyfs.Manifest
	Raw        any
}

// EffectiveBaseCommit returns the lazy workspace's current base commit ID.
func (h *LazyHandle) EffectiveBaseCommit() string {
	if h == nil {
		return ""
	}
	if h.Manifest != nil {
		return h.Manifest.CommitID()
	}
	if h.BaseCommit != "" {
		return h.BaseCommit
	}
	return h.Rec.BaseCommit
}

// LazyEditsSnapshot holds the result of a single "edits" IPC to the mount
// daemon so lazy sync can reuse it across dirty checks, checkpointing, and
// daemon rebase without extra IPCs.
type LazyEditsSnapshot struct {
	Raw        []lazyfs.Edit
	BaseCommit string
	BaseFiles  map[string]wsmeta.BaseSnapshotFile
	BaseDigest string
	LiveMount  bool
	Reported   any
	RawSnap    any
}

// OverlapWarningOutput is the structured representation of an advisory overlap
// warning emitted by gs status and gs sync.
type OverlapWarningOutput struct {
	Kind         string   `json:"kind"`
	ID           string   `json:"id"`
	Owner        string   `json:"owner,omitempty"`
	Pattern      string   `json:"pattern,omitempty"`
	Message      string   `json:"message,omitempty"`
	ExpiresAt    string   `json:"expires_at,omitempty"`
	MatchedPaths []string `json:"matched_paths,omitempty"`
	Summary      string   `json:"summary"`
}

// Deps supplies host CLI and sibling-domain callbacks so package workspace
// stays isolated from root cli and sibling internal/cmd/* packages.
type Deps struct {
	// WithDir returns an App and Deps bound to dir (used by `gs init <slice> <dir>`,
	// `gs workspace delete <dir>`, and `gs workspace info <dir>`).
	WithDir func(dir string) (clibase.App, Deps)

	// WorktreeHost returns the worktree.Host for the current working directory.
	WorktreeHost func() worktree.Host

	// AuthContext attaches bearer credentials from cfg onto ctx.
	// Optional: falls back to attaching Bearer <cfg.Token> metadata when nil.
	AuthContext func(ctx context.Context, cfg wsmeta.UserConfig) context.Context

	// DialServerLazy dials a non-blocking gRPC connection for offline-capable
	// status/delete operations. Optional: falls back to app.DialServer when nil.
	DialServerLazy func(ctx context.Context, addr string) (*grpc.ClientConn, error)

	// ObjectCache opens this machine's shared client object cache.
	ObjectCache func() (*clientcache.ObjectCache, error)

	// ResolveSliceRefInput resolves a slice argument (slice, account/slice,
	// legacy account:slice) against the user's active/default account.
	ResolveSliceRefInput func(ctx context.Context, cfg wsmeta.UserConfig, conn *grpc.ClientConn, value string) (*corev1.SliceRef, error)

	// CommitWorkspaceBase atomically updates .gs/{slice,base_snapshot,state}.json
	// and optionally updates or clears .gs/conflicts.json (preserving conflict
	// cache pinning). Optional: falls back to writing files directly under .gs/.
	CommitWorkspaceBase func(ws wsmeta.Config, state wsmeta.State, snapshot wsmeta.BaseSnapshot, conflicts *wsmeta.ConflictState) error

	// CommitWorkspaceMetadata updates .gs/{slice,state}.json and optionally
	// .gs/conflicts.json WITHOUT rewriting .gs/base_snapshot.bin (used for
	// lazy workspace syncs and no-op eager syncs). Optional: falls back to writing
	// metadata files directly under .gs/.
	CommitWorkspaceMetadata func(ws wsmeta.Config, state wsmeta.State, conflicts *wsmeta.ConflictState) error

	// ReadWorkspaceConflictState reads .gs/conflicts.json.
	// Optional: falls back to reading .gs/conflicts.json directly.
	ReadWorkspaceConflictState func() (wsmeta.ConflictState, bool, error)

	// Stack / snapshot materialization callbacks for eager checkout init --changeset
	// and stack sync.
	MaterializeWorkspaceSnapshot func(ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, ws wsmeta.Config, snapshot wsmeta.BaseSnapshot) error
	MaterializeSnapshotDeltaAt   func(ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, ws wsmeta.Config, root string, fromSnapshot, toSnapshot wsmeta.BaseSnapshot, onlyPaths map[string]bool) error

	// CollectPathOverlapWarnings queries open draft changesets
	// for advisory overlap warnings. Optional: no warnings when nil.
	CollectPathOverlapWarnings func(ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, sliceRef *corev1.SliceRef, targetPaths, excludeChangesetIDs []string) []OverlapWarningOutput

	// Lazy workspace / mount callbacks (bridged from internal/cmd/mount).
	RunInitLazyWithChangeset    func(ctx context.Context, opts clibase.Options, sliceArg, dirArg string, readOnly *bool, prefetch, redirects []string, backend *string, changeset string) error
	CurrentLazyWorkspace        func() (*LazyHandle, error)
	LazyWorkspaceAt             func(dir string) (mountd.Record, bool)
	MountRecords                func() ([]mountd.Record, error)
	UnmountLazyWorkspace        func(rec mountd.Record) error
	IsMounted                   func(path string) bool
	CallMountDaemon             func(id string, req mountd.ControlRequest) (mountd.ControlReply, error)
	MountStateDir               func(id string) string
	MountGsDir                  func(id string) string
	MountManifestPath           func(id, commitID string) string
	LoadMountManifest           func(rec mountd.Record) (*lazyfs.Manifest, error)
	FetchEditsSnapshot          func(lw *LazyHandle) (*LazyEditsSnapshot, error)
	SetLazyEditsCache           func(lw *LazyHandle, snap *LazyEditsSnapshot)
	ReportedEditsFromSnapshot   func(ctx context.Context, lw *LazyHandle, ws wsmeta.Config, snap *LazyEditsSnapshot) (*worktree.Edits, error)
	LazyBaseManifest            func(lw *LazyHandle) (*lazyfs.Manifest, error)
	LazyListingAt               func(ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, lw *LazyHandle, commitID string) (*lazyfs.Manifest, error)
	RebaseLazyWorkspace         func(lw *LazyHandle, newManifest *lazyfs.Manifest, resolve func(edit lazyfs.Edit) mountd.Resolution) (mountd.ControlReply, error)
	SwitchLazyWorkspace         func(ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, ws wsmeta.Config, lw *LazyHandle, newManifest *lazyfs.Manifest, snapshot wsmeta.BaseSnapshot) error
	LazyFileEditsDiff           func(ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, ws wsmeta.Config, lw *LazyHandle, newManifest *lazyfs.Manifest, edits []*corev1.FileEdit) (map[string]*lazyfs.BaseEntry, error)
	SwitchLazyWorkspaceWithDiff func(ctx context.Context, lw *LazyHandle, ws wsmeta.Config, newManifest *lazyfs.Manifest, diff map[string]*lazyfs.BaseEntry) error

	// TrustWorkspaceHooks trusts landed base .gitslice/hooks.yaml files in dir
	// (used by `gs init --trust-hooks`).
	TrustWorkspaceHooks func(ctx context.Context, dir string) ([]string, error)
	// TrustedHookPaths checks which landed base hook config paths in dir are
	// already trusted (e.g. via slice-level trust in trusted_hooks.json).
	TrustedHookPaths func(ctx context.Context, dir string) (map[string]bool, error)
}

func (d Deps) authContext(ctx context.Context, cfg wsmeta.UserConfig) context.Context {
	if d.AuthContext != nil {
		return d.AuthContext(ctx, cfg)
	}
	if token := strings.TrimSpace(cfg.Token); token != "" {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	return ctx
}

func (d Deps) dialServerLazy(app clibase.App, ctx context.Context, addr string) (*grpc.ClientConn, error) {
	if d.DialServerLazy != nil {
		return d.DialServerLazy(ctx, addr)
	}
	return app.DialServer(ctx, addr)
}

func (d Deps) objectCache(app clibase.App) (*clientcache.ObjectCache, error) {
	if d.ObjectCache != nil {
		return d.ObjectCache()
	}
	home := app.HomeDir()
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return nil, err
		}
	}
	return clientcache.New(filepath.Join(home, ".gitslice", "cache"))
}

func (d Deps) worktreeHost(app clibase.App) worktree.Host {
	if d.WorktreeHost != nil {
		return d.WorktreeHost()
	}
	var dir, home string
	if app != nil {
		dir = app.Cwd()
		home = app.HomeDir()
	}
	h := worktree.Host{
		Dir:         dir,
		Home:        home,
		AuthContext: d.authContext,
		ObjectCache: func() (*clientcache.ObjectCache, error) { return d.objectCache(app) },
	}
	if app != nil {
		h.Stdout = app.Stdout()
		h.Stderr = app.Stderr()
		h.Cwd = app.Cwd
		h.HomeDir = func() (string, error) { return app.HomeDir(), nil }
		h.ReadUserConfig = app.ReadUserConfig
		h.ReadWorkspaceConfig = app.ReadWorkspaceConfig
	}
	return h
}

func (d Deps) isMounted(path string) bool {
	if d.IsMounted != nil {
		return d.IsMounted(path)
	}
	return mountd.IsMounted(path)
}

func (d Deps) currentLazyWorkspace() (*LazyHandle, error) {
	if d.CurrentLazyWorkspace != nil {
		return d.CurrentLazyWorkspace()
	}
	return nil, nil
}

func (d Deps) withDir(app clibase.App, dir string) (clibase.App, Deps, error) {
	if d.WithDir != nil {
		subApp, subDeps := d.WithDir(dir)
		return subApp, subDeps, nil
	}
	return nil, Deps{}, fmt.Errorf("workspace directory switching callback is not configured")
}

func (d Deps) readWorkspaceConflictState(app clibase.App) (wsmeta.ConflictState, bool, error) {
	if d.ReadWorkspaceConflictState != nil {
		return d.ReadWorkspaceConflictState()
	}
	var state wsmeta.ConflictState
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return state, false, err
	}
	err = wsmeta.ReadJSONFile(filepath.Join(root, ".gs", "conflicts.json"), &state)
	if errors.Is(err, os.ErrNotExist) {
		return state, false, nil
	}
	if err != nil {
		return state, false, err
	}
	return state, len(state.Conflicts) > 0, nil
}

func (d Deps) commitWorkspaceBase(app clibase.App, ws wsmeta.Config, state wsmeta.State, snapshot wsmeta.BaseSnapshot, conflicts *wsmeta.ConflictState) error {
	if d.CommitWorkspaceBase != nil {
		return d.CommitWorkspaceBase(ws, state, snapshot, conflicts)
	}
	commitID := clibase.FirstNonEmpty(snapshot.CommitID, state.BaseCommitID, ws.BaseCommitID)
	if commitID != "" {
		ws.BaseCommitID = commitID
		state.BaseCommitID = commitID
		snapshot.CommitID = commitID
	}
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		if !clibase.IsUserErrorCode(err, "not_in_workspace") {
			return err
		}
		root = app.Cwd()
	}
	gsDir := filepath.Join(root, ".gs")
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		return err
	}
	if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "slice.json"), ws, 0o644); err != nil {
		return err
	}
	if err := wsmeta.WriteBaseSnapshot(root, snapshot); err != nil {
		return err
	}
	if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "state.json"), state, 0o644); err != nil {
		return err
	}
	if conflicts != nil {
		h := d.worktreeHost(app)
		if len(conflicts.Conflicts) > 0 {
			if h.WriteWorkspaceConflictState != nil {
				if err := h.WriteWorkspaceConflictState(*conflicts); err != nil {
					return err
				}
			} else if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "conflicts.json"), *conflicts, 0o644); err != nil {
				return err
			}
		} else {
			if h.ClearWorkspaceConflictState != nil {
				if err := h.ClearWorkspaceConflictState(); err != nil {
					return err
				}
			} else if err := os.Remove(filepath.Join(gsDir, "conflicts.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// commitWorkspaceMetadataOnly updates .gs/slice.json, .gs/state.json, and
// optionally .gs/conflicts.json without overwriting .gs/base_snapshot.bin.
func (d Deps) commitWorkspaceMetadataOnly(app clibase.App, ws wsmeta.Config, state wsmeta.State, conflicts *wsmeta.ConflictState) error {
	if d.CommitWorkspaceMetadata != nil {
		return d.CommitWorkspaceMetadata(ws, state, conflicts)
	}
	commitID := clibase.FirstNonEmpty(state.BaseCommitID, ws.BaseCommitID)
	if commitID != "" {
		ws.BaseCommitID = commitID
		state.BaseCommitID = commitID
	}
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		if !clibase.IsUserErrorCode(err, "not_in_workspace") {
			return err
		}
		root = app.Cwd()
	}
	gsDir := filepath.Join(root, ".gs")
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		return err
	}
	if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "slice.json"), ws, 0o644); err != nil {
		return err
	}
	if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "state.json"), state, 0o644); err != nil {
		return err
	}
	if conflicts != nil {
		h := d.worktreeHost(app)
		if len(conflicts.Conflicts) > 0 {
			if h.WriteWorkspaceConflictState != nil {
				if err := h.WriteWorkspaceConflictState(*conflicts); err != nil {
					return err
				}
			} else if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "conflicts.json"), *conflicts, 0o644); err != nil {
				return err
			}
		} else {
			if h.ClearWorkspaceConflictState != nil {
				if err := h.ClearWorkspaceConflictState(); err != nil {
					return err
				}
			} else if err := os.Remove(filepath.Join(gsDir, "conflicts.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (d Deps) collectPathOverlapWarnings(ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, sliceRef *corev1.SliceRef, targetPaths, excludeChangesetIDs []string) []OverlapWarningOutput {
	if d.CollectPathOverlapWarnings == nil {
		return nil
	}
	return d.CollectPathOverlapWarnings(ctx, conn, cfg, sliceRef, targetPaths, excludeChangesetIDs)
}

func workspaceRootFrom(dir string) (string, error) {
	root, err := wsmeta.FindRoot(dir)
	return root, worktree.TranslateWorkspaceError(err)
}

func readWorkspaceState(app clibase.App) (wsmeta.State, error) {
	var state wsmeta.State
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return state, err
	}
	err = wsmeta.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &state)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	return state, nil
}

func readBaseSnapshot(app clibase.App) (wsmeta.BaseSnapshot, error) {
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return wsmeta.BaseSnapshot{}, err
	}
	return wsmeta.ReadBaseSnapshot(root)
}

func loadLocalState(app clibase.App) (wsmeta.UserConfig, wsmeta.Config, wsmeta.State, error) {
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return wsmeta.UserConfig{}, wsmeta.Config{}, wsmeta.State{}, err
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return wsmeta.UserConfig{}, wsmeta.Config{}, wsmeta.State{}, err
	}
	state, err := readWorkspaceState(app)
	if err != nil {
		return wsmeta.UserConfig{}, wsmeta.Config{}, wsmeta.State{}, err
	}
	return cfg, ws, state, nil
}

func refuseInLazyWorkspace(cwd, what, instead string) error {
	root, err := workspaceRootFrom(cwd)
	if err != nil || mountd.LazyWorkspaceID(root) == "" {
		return nil
	}
	return clibase.UserError("lazy_workspace_unsupported", what+" does not apply to a lazy workspace (gs mount)", instead)
}
