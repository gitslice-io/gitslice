package workspace

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"

	"gitslice.io/gitslice/cli/clibase"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// SyncDriver abstracts eager checkouts (gs init) vs lazy mounts (gs mount)
// during gs sync and gs modify --sync so orchestration stays free of
// interleaved mode branches.
type SyncDriver interface {
	IsLazy() bool
	WorkingFiles(ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, ws wsmeta.Config, base wsmeta.BaseSnapshot) (map[string]worktree.WorkingFile, error)
	RemoteFiles(ctx, callCtx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, repo corev1.RepositoryServiceClient, ws wsmeta.Config, newBaseCommitID string) (map[string]worktree.RemoteFile, error)
	BackupUncommitted(localDirtyPaths []string) (string, error)
	ApplySyncPlan(ctx, callCtx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, ws wsmeta.Config, oldBaseCommitID, newBaseCommitID string, base wsmeta.BaseSnapshot, current map[string]worktree.WorkingFile, remoteFiles map[string]worktree.RemoteFile, plan worktree.SyncPlan, hasActiveStack, dropLocalLayer bool) error
	ApplyStackSnapshot(ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, ws wsmeta.Config, activeStack *corev1.ChangesetStack, state *wsmeta.State, newBaseCommitID string, remoteSnapshot wsmeta.BaseSnapshot) error
}

// NewSyncDriver chooses a lazy or eager SyncDriver for the workspace at root.
func NewSyncDriver(app clibase.App, deps Deps, root string) (SyncDriver, error) {
	lazy, err := deps.currentLazyWorkspace()
	if err != nil {
		return nil, err
	}
	if lazy != nil {
		return NewLazySyncDriver(app, deps, lazy), nil
	}
	return NewEagerSyncDriver(app, deps, root), nil
}

// NewEagerSyncDriver constructs a SyncDriver for an eager checkout rooted at root.
func NewEagerSyncDriver(app clibase.App, deps Deps, root string) SyncDriver {
	return &eagerSyncDriver{app: app, deps: deps, root: root}
}

// NewLazySyncDriver constructs a SyncDriver for a lazy workspace handle.
func NewLazySyncDriver(app clibase.App, deps Deps, lazy *LazyHandle) SyncDriver {
	return &lazySyncDriver{app: app, deps: deps, lazy: lazy}
}

type eagerSyncDriver struct {
	app  clibase.App
	deps Deps
	root string
}

func (d *eagerSyncDriver) IsLazy() bool { return false }

func (d *eagerSyncDriver) WorkingFiles(_ context.Context, _ *grpc.ClientConn, _ wsmeta.UserConfig, ws wsmeta.Config, base wsmeta.BaseSnapshot) (map[string]worktree.WorkingFile, error) {
	return worktree.ScanFiles(d.deps.worktreeHost(d.app), ws, base.Files)
}

func (d *eagerSyncDriver) RemoteFiles(_, callCtx context.Context, _ *grpc.ClientConn, _ wsmeta.UserConfig, repo corev1.RepositoryServiceClient, ws wsmeta.Config, newBaseCommitID string) (map[string]worktree.RemoteFile, error) {
	return worktree.RemoteWorkspaceFiles(callCtx, repo, ws, newBaseCommitID)
}

func (d *eagerSyncDriver) BackupUncommitted(localDirtyPaths []string) (string, error) {
	return wsmeta.BackupUncommittedEdits(d.root, localDirtyPaths)
}

func (d *eagerSyncDriver) ApplySyncPlan(ctx, callCtx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, ws wsmeta.Config, oldBaseCommitID, newBaseCommitID string, base wsmeta.BaseSnapshot, current map[string]worktree.WorkingFile, remoteFiles map[string]worktree.RemoteFile, plan worktree.SyncPlan, hasActiveStack, _ bool) error {
	if hasActiveStack {
		// With an open dependency tree, the restack moves the workspace after server RPCs succeed.
		return nil
	}
	return ApplySyncPlan(ctx, callCtx, repo, cache, d.root, ws, oldBaseCommitID, newBaseCommitID, base, current, remoteFiles, plan)
}

func (d *eagerSyncDriver) ApplyStackSnapshot(ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, ws wsmeta.Config, activeStack *corev1.ChangesetStack, state *wsmeta.State, newBaseCommitID string, remoteSnapshot wsmeta.BaseSnapshot) error {
	if d.deps.MaterializeWorkspaceSnapshot == nil {
		return fmt.Errorf("workspace snapshot materialization callback is not configured")
	}
	if state.CurrentChangesetID == "" {
		return d.deps.MaterializeWorkspaceSnapshot(ctx, conn, cfg, ws, remoteSnapshot)
	}
	if entry := StackEntryByChangesetSelector(activeStack, state.CurrentChangesetID); entry != nil && entry.Changeset != nil {
		state.CurrentPatchsetID = entry.Changeset.CurrentPatchsetId
	}
	activeStack.BaseCommitId = newBaseCommitID
	targetSnapshot, err := worktree.StackSnapshotThroughChangesetFromBase(ctx, d.deps.worktreeHost(d.app), conn, cfg, ws, remoteSnapshot, activeStack, state.CurrentChangesetID)
	if err != nil {
		return err
	}
	return d.deps.MaterializeWorkspaceSnapshot(ctx, conn, cfg, ws, targetSnapshot)
}

type lazySyncDriver struct {
	app         clibase.App
	deps        Deps
	lazy        *LazyHandle
	newManifest *lazyfs.Manifest
}

func (d *lazySyncDriver) IsLazy() bool { return true }

func (d *lazySyncDriver) WorkingFiles(ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, ws wsmeta.Config, base wsmeta.BaseSnapshot) (map[string]worktree.WorkingFile, error) {
	return LazyWorkingFiles(d.app, d.deps, ctx, conn, cfg, ws, base)
}

func (d *lazySyncDriver) RemoteFiles(ctx, _ context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, _ corev1.RepositoryServiceClient, ws wsmeta.Config, newBaseCommitID string) (map[string]worktree.RemoteFile, error) {
	if d.deps.LazyListingAt == nil {
		return nil, fmt.Errorf("lazy listing callback is not configured")
	}
	manifest, err := d.deps.LazyListingAt(ctx, conn, cfg, d.lazy, newBaseCommitID)
	if err != nil {
		return nil, err
	}
	d.newManifest = manifest
	return ManifestRemoteFiles(ws, manifest)
}

func (d *lazySyncDriver) BackupUncommitted(_ []string) (string, error) {
	return "", nil
}

func (d *lazySyncDriver) ApplySyncPlan(_, callCtx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, _ wsmeta.Config, oldBaseCommitID, newBaseCommitID string, base wsmeta.BaseSnapshot, current map[string]worktree.WorkingFile, remoteFiles map[string]worktree.RemoteFile, plan worktree.SyncPlan, hasActiveStack, dropLocalLayer bool) error {
	if hasActiveStack {
		// With a dependency tree, the restack moves the workspace.
		return nil
	}
	return SyncLazyWorkspace(d.deps, callCtx, repo, cache, d.lazy, d.newManifest, oldBaseCommitID, newBaseCommitID, base, current, remoteFiles, plan, dropLocalLayer)
}

func (d *lazySyncDriver) ApplyStackSnapshot(ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, ws wsmeta.Config, activeStack *corev1.ChangesetStack, state *wsmeta.State, newBaseCommitID string, remoteSnapshot wsmeta.BaseSnapshot) error {
	if d.deps.LazyFileEditsDiff != nil && d.deps.SwitchLazyWorkspaceWithDiff != nil {
		if state.CurrentChangesetID != "" {
			if entry := StackEntryByChangesetSelector(activeStack, state.CurrentChangesetID); entry != nil && entry.Changeset != nil {
				state.CurrentPatchsetID = entry.Changeset.CurrentPatchsetId
			}
			activeStack.BaseCommitId = newBaseCommitID
			ancestorEdits, err := worktree.ResolveStackAncestorEdits(ctx, d.deps.worktreeHost(d.app), conn, cfg, newBaseCommitID, activeStack, state.CurrentChangesetID)
			if err != nil {
				return err
			}
			diff, err := d.deps.LazyFileEditsDiff(ctx, conn, cfg, ws, d.lazy, d.newManifest, ancestorEdits)
			if err != nil {
				return err
			}
			return d.deps.SwitchLazyWorkspaceWithDiff(ctx, d.lazy, ws, d.newManifest, diff)
		}
		return d.deps.SwitchLazyWorkspaceWithDiff(ctx, d.lazy, ws, d.newManifest, map[string]*lazyfs.BaseEntry{})
	}
	if d.deps.SwitchLazyWorkspace == nil {
		return fmt.Errorf("lazy workspace switch callback is not configured")
	}
	if state.CurrentChangesetID != "" {
		if entry := StackEntryByChangesetSelector(activeStack, state.CurrentChangesetID); entry != nil && entry.Changeset != nil {
			state.CurrentPatchsetID = entry.Changeset.CurrentPatchsetId
		}
		activeStack.BaseCommitId = newBaseCommitID
		targetSnapshot, err := worktree.StackSnapshotThroughChangesetFromBase(ctx, d.deps.worktreeHost(d.app), conn, cfg, ws, remoteSnapshot, activeStack, state.CurrentChangesetID)
		if err != nil {
			return err
		}
		return d.deps.SwitchLazyWorkspace(ctx, conn, cfg, ws, d.lazy, d.newManifest, targetSnapshot)
	}
	return d.deps.SwitchLazyWorkspace(ctx, conn, cfg, ws, d.lazy, d.newManifest, remoteSnapshot)
}

// ApplySyncPlan writes a sync plan's result into an eager gs init workspace.
func ApplySyncPlan(ctx, callCtx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, root string, ws wsmeta.Config, oldBaseCommitID, newBaseCommitID string, base wsmeta.BaseSnapshot, current map[string]worktree.WorkingFile, remoteFiles map[string]worktree.RemoteFile, plan worktree.SyncPlan) error {
	// RunSync already prefetched this plan's blobs into the cache;
	// prefetching again would only re-hash every cached blob on disk.
	progress := clibase.StartProgress(ctx, "syncing", "paths", len(plan.RemoteDeletes)+len(plan.RemoteUpserts)+len(plan.MergedFiles)+len(plan.Conflicts))
	defer progress.Finish()
	for _, p := range plan.RemoteDeletes {
		if err := worktree.RemoveWorkspaceFile(root, ws, current, p); err != nil {
			return err
		}
		progress.Add(1)
	}
	for _, file := range plan.RemoteUpserts {
		if err := worktree.WriteWorkspaceRemoteFile(callCtx, repo, cache, root, ws, current, newBaseCommitID, file); err != nil {
			return err
		}
		progress.Add(1)
	}
	for _, file := range plan.MergedFiles {
		if err := worktree.WriteWorkspaceMergedFile(root, ws, current, file); err != nil {
			return err
		}
		progress.Add(1)
	}
	for _, conflict := range plan.Conflicts {
		if err := worktree.MaterializeConflict(callCtx, repo, cache, root, ws, oldBaseCommitID, newBaseCommitID, base, current, remoteFiles, conflict); err != nil {
			return err
		}
		progress.Add(1)
	}
	return nil
}

// LazyWorkingFiles returns a lazy workspace's files as a walk would find them:
// its base with its local layer's changes applied. Changed files are read
// through the mount; nothing else is touched.
func LazyWorkingFiles(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, ws wsmeta.Config, base wsmeta.BaseSnapshot) (map[string]worktree.WorkingFile, error) {
	edits, files, err := worktree.SnapshotEditsAgainstBase(ctx, deps.worktreeHost(app), conn, cfg, ws, base, false)
	if err != nil {
		return nil, err
	}
	current := worktree.WorkingFilesFromSnapshot(base)
	for _, edit := range edits {
		if edit.Op == "delete" {
			delete(current, edit.Path)
			continue
		}
		current[edit.Path] = files[edit.Path]
	}
	return current, nil
}

// SyncLazyWorkspace moves a lazy workspace with no dependency tree onto the
// new base, resolving what both sides changed as plan decided: merged files
// and conflict markers go to the local layer, "theirs" takes the new base,
// and everything else keeps the local change.
func SyncLazyWorkspace(deps Deps, ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, lazy *LazyHandle, newManifest *lazyfs.Manifest, oldBaseCommitID, newBaseCommitID string, base wsmeta.BaseSnapshot, current map[string]worktree.WorkingFile, remoteFiles map[string]worktree.RemoteFile, plan worktree.SyncPlan, dropLocalLayer bool) error {
	if deps.RebaseLazyWorkspace == nil {
		return fmt.Errorf("lazy workspace rebase callback is not configured")
	}
	if dropLocalLayer {
		_, err := deps.RebaseLazyWorkspace(lazy, newManifest, func(lazyfs.Edit) mountd.Resolution {
			return mountd.Resolution{Theirs: true}
		})
		return err
	}
	merged := map[string]worktree.MergedFile{}
	for _, file := range plan.MergedFiles {
		merged[file.Path] = file
	}
	conflicts := map[string]mountd.Resolution{}
	for _, conflict := range plan.Conflicts {
		data, mode, ok, err := worktree.ConflictContent(ctx, repo, cache, oldBaseCommitID, newBaseCommitID, base, current, remoteFiles, conflict)
		if err != nil {
			return err
		}
		if ok {
			conflicts[conflict.Path] = mountd.Resolution{Content: data, Mode: mode, Conflict: true}
		} else {
			conflicts[conflict.Path] = mountd.Resolution{Keep: true, Conflict: true}
		}
	}
	updated := map[string]bool{}
	for _, p := range plan.UpdatedPaths {
		updated[p] = true
	}
	_, err := deps.RebaseLazyWorkspace(lazy, newManifest, func(edit lazyfs.Edit) mountd.Resolution {
		if file, ok := merged[edit.Path]; ok {
			return mountd.Resolution{Content: file.Data, Mode: worktree.NormalizedSnapshotMode(file.Mode)}
		}
		if res, ok := conflicts[edit.Path]; ok {
			return res
		}
		if updated[edit.Path] {
			return mountd.Resolution{Theirs: true}
		}
		return mountd.Resolution{Keep: true}
	})
	if err != nil {
		return err
	}
	if lazy != nil && deps.CallMountDaemon != nil {
		if invalidatePaths := collectLazyInvalidationPaths(plan); len(invalidatePaths) > 0 {
			if _, invErr := deps.CallMountDaemon(lazy.ID, mountd.ControlRequest{
				Op:    "invalidate",
				Paths: invalidatePaths,
			}); invErr != nil && !errors.Is(invErr, mountd.ErrUnreachable) {
				return invErr
			}
		}
	}
	return nil
}

func collectLazyInvalidationPaths(plan worktree.SyncPlan) []string {
	seen := make(map[string]struct{}, len(plan.UpdatedPaths)+len(plan.RemoteUpserts)+len(plan.RemoteDeletes)+len(plan.MergedPaths)+len(plan.Conflicts))
	add := func(p string) {
		if p == "" || p == "/" {
			return
		}
		seen[p] = struct{}{}
		for dir := path.Dir(p); dir != "" && dir != "." && dir != "/"; dir = path.Dir(dir) {
			seen[dir] = struct{}{}
		}
	}
	for _, p := range plan.UpdatedPaths {
		add(p)
	}
	for _, f := range plan.RemoteUpserts {
		add(f.Path)
	}
	for _, p := range plan.RemoteDeletes {
		add(p)
	}
	for _, p := range plan.MergedPaths {
		add(p)
	}
	for _, c := range plan.Conflicts {
		add(c.Path)
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
