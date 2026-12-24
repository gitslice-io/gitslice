package cli

import (
	"context"
	"errors"
	"io"
	"io/fs"

	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

const ancestorGuidesDirName = worktree.AncestorGuidesDirName

type (
	workingFile               = worktree.WorkingFile
	workspaceScanStats        = worktree.ScanStats
	remoteWorkspaceFile       = worktree.RemoteFile
	mergedWorkspaceFile       = worktree.MergedFile
	workspaceSyncPlan         = worktree.SyncPlan
	syncRegenerateTarget      = worktree.SyncRegenerateTarget
	AncestorAgentGuide        = worktree.AncestorAgentGuide
	workspaceAgentSetupOutput = worktree.AgentSetupOutput
	hydrateResult             = worktree.HydrateResult
	workspaceHydrator         = worktree.Hydrator
	receivedCheckout          = worktree.ReceivedCheckout
	snapshotEditsStats        = worktree.SnapshotEditsStats
	editReview                = worktree.EditReview
	editSource                = worktree.EditSource
	workspaceEdits            = worktree.Edits
	walkEditSource            = worktree.WalkEditSource
	overlayEditSource         = worktree.OverlayEditSource
	layerView                 = worktree.LayerView
	cacheContent              = worktree.CacheContent
)

func (r Runner) worktreeHost() worktree.Host {
	return worktree.Host{
		Dir:                 r.Dir,
		Home:                r.Home,
		Stdout:              r.stdout(),
		Stderr:              r.stderr(),
		ExcludePatterns:     r.excludePatterns,
		AuthContext:         authContext,
		Cwd:                 r.cwd,
		HomeDir:             func() (string, error) { return r.homeDir(), nil },
		ObjectCache:         r.objectCache,
		ReadUserConfig:      r.readUserConfig,
		ReadWorkspaceConfig: r.readWorkspaceConfig,
		ReadWorkspaceState:  r.readWorkspaceState,
		WriteWorkspaceState: r.writeWorkspaceState,
		ReadBaseSnapshot:    r.readBaseSnapshot,
		WriteBaseSnapshot:   r.writeBaseSnapshot,
		ReadWorkspaceConflictState: func() (WorkspaceConflictState, error) {
			st, _, err := r.readWorkspaceConflictState()
			return st, err
		},
		WriteWorkspaceConflictState: r.writeWorkspaceConflictState,
		ClearWorkspaceConflictState: r.clearWorkspaceConflictState,
		WorkspaceRoot:               r.workspaceRoot,
		NewDaemonLayerView: func(rec mountd.Record, mountRoot string, manifest *lazyfs.Manifest) worktree.LayerView {
			return r.newDaemonLayerView(rec, mountRoot, manifest)
		},
		ReadMountRecord:   r.readMountRecord,
		LoadMountManifest: r.loadMountManifest,
		LazyWorkspaceID:   lazyWorkspaceID,
		MountGsDir:        r.mountGsDir,
		MountStateDir:     r.mountStateDir,
		TraceEvent: func(name string, attrs map[string]any) {
			ev := map[string]any{"event": name}
			for k, v := range attrs {
				ev[k] = v
			}
			traceEvent(ev)
		},
	}
}

func translateWorkspaceError(err error) error { return worktree.TranslateWorkspaceError(err) }
func ensureConfinedDir(root, relDir string) (string, error) {
	return worktree.EnsureConfinedDir(root, relDir)
}
func writeConfinedWorkspaceFile(root, rel string, mode uint32, r io.Reader) (string, int64, error) {
	return worktree.WriteConfinedFile(root, rel, mode, r)
}

func workspaceInputToGlobalPath(ws WorkspaceConfig, value string) (string, error) {
	return worktree.InputToGlobalPath(ws, value)
}
func workspaceRelativePathToGlobalPath(ws WorkspaceConfig, value string) (string, error) {
	return worktree.RelativePathToGlobalPath(ws, value)
}
func workspaceRelPath(ws WorkspaceConfig, globalPath string) (string, error) {
	return worktree.RelPath(ws, globalPath)
}

func (r Runner) scanWorkspaceFiles(ws WorkspaceConfig, tracked ...map[string]BaseSnapshotFile) (map[string]workingFile, error) {
	return worktree.ScanFiles(r.worktreeHost(), ws, tracked...)
}
func hashWorkspaceFiles(ctx context.Context, paths []string, concurrency int, hashFile func(string) (clientcache.Object, error)) ([]clientcache.Object, error) {
	return worktree.HashWorkspaceFiles(ctx, paths, concurrency, hashFile)
}
func shouldSkipWorkspacePath(rel string, d fs.DirEntry) bool { return worktree.ShouldSkip(rel, d) }

func (r Runner) remoteWorkspaceFiles(ctx context.Context, repo corev1.RepositoryServiceClient, ws WorkspaceConfig, commitID string) (map[string]remoteWorkspaceFile, error) {
	return worktree.RemoteWorkspaceFiles(ctx, repo, ws, commitID)
}
func remoteBaseSnapshotFiles(files map[string]remoteWorkspaceFile) map[string]BaseSnapshotFile {
	return worktree.RemoteBaseSnapshotFiles(files)
}
func (r Runner) writeWorkspaceRemoteFile(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, root string, ws WorkspaceConfig, current map[string]workingFile, commitID string, file remoteWorkspaceFile) error {
	return worktree.WriteWorkspaceRemoteFile(ctx, repo, cache, root, ws, current, commitID, file)
}
func (r Runner) writeWorkspaceMergedFile(root string, ws WorkspaceConfig, current map[string]workingFile, file mergedWorkspaceFile) error {
	return worktree.WriteWorkspaceMergedFile(root, ws, current, file)
}

func (r Runner) materializeWorkspaceConflict(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, root string, ws WorkspaceConfig, oldBaseCommitID, newBaseCommitID string, base BaseSnapshot, current map[string]workingFile, remote map[string]remoteWorkspaceFile, conflict WorkspaceConflict) error {
	return worktree.MaterializeConflict(ctx, repo, cache, root, ws, oldBaseCommitID, newBaseCommitID, base, current, remote, conflict)
}
func (r Runner) workspaceConflictContent(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, oldBaseCommitID, newBaseCommitID string, base BaseSnapshot, current map[string]workingFile, remote map[string]remoteWorkspaceFile, conflict WorkspaceConflict) ([]byte, uint32, bool, error) {
	return worktree.ConflictContent(ctx, repo, cache, oldBaseCommitID, newBaseCommitID, base, current, remote, conflict)
}
func (r Runner) remoteFileBytes(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, commitID string, file BaseSnapshotFile, exists bool) ([]byte, bool, error) {
	return worktree.RemoteFileBytes(ctx, repo, cache, commitID, file, exists)
}
func remoteFileBytes(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, commitID string, file BaseSnapshotFile, exists bool) ([]byte, bool, error) {
	return worktree.RemoteFileBytes(ctx, repo, cache, commitID, file, exists)
}
func workspaceConflictsToProto(conflicts []WorkspaceConflict) []*corev1.PatchsetConflict {
	return worktree.ConflictsToProto(conflicts)
}
func workspaceConflictsFromProto(conflicts []*corev1.PatchsetConflict) []WorkspaceConflict {
	return worktree.ConflictsFromProto(conflicts)
}
func workspaceConflictPaths(conflicts []WorkspaceConflict) []string {
	return worktree.ConflictPaths(conflicts)
}
func hasWorkspaceConflictMarkers(data []byte) bool { return worktree.HasConflictMarkers(data) }

func recordSyncRecheck(plan *workspaceSyncPlan, targetPath string, checks []string) {
	worktree.RecordSyncRecheck(plan, targetPath, checks)
}
func (r Runner) runSyncRegenerators(ctx context.Context, ws WorkspaceConfig, root string, targets []syncRegenerateTarget, plan *workspaceSyncPlan) ([]string, error) {
	return worktree.RunSyncRegenerators(ctx, ws, root, targets, plan)
}

func ancestorGuideDirs(includedPaths []string) []string {
	return worktree.AncestorGuideDirs(includedPaths)
}
func (r Runner) hydrateAncestorAgentGuides(ctx context.Context, repo corev1.RepositoryServiceClient, commitID, gsDir string, includedPaths []string) []AncestorAgentGuide {
	return worktree.HydrateAncestorAgentGuides(ctx, repo, commitID, gsDir, includedPaths)
}
func writeReadOnlyGuideFile(destPath string, data []byte) error {
	return worktree.WriteReadOnlyGuideFile(destPath, data)
}

func (r Runner) hydrateListing(ctx context.Context, conn *grpc.ClientConn, root string, ws WorkspaceConfig, checkout *receivedCheckout, cache *clientcache.ObjectCache) (hydrateResult, error) {
	return worktree.HydrateListing(ctx, conn, root, ws, checkout, cache)
}
func hydrateListing(ctx context.Context, conn *grpc.ClientConn, root string, ws WorkspaceConfig, checkout *receivedCheckout, cache *clientcache.ObjectCache) (hydrateResult, error) {
	return worktree.HydrateListing(ctx, conn, root, ws, checkout, cache)
}

func receiveCheckoutListing(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, cache *clientcache.ObjectCache) (*receivedCheckout, error) {
	return worktree.ReceiveCheckoutListing(ctx, conn, ref, cache)
}
func receiveCheckoutListingAt(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache) (*receivedCheckout, error) {
	return worktree.ReceiveCheckoutListingAt(ctx, conn, ref, commitID, cache)
}
func receiveCheckoutHeader(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef) (*receivedCheckout, error) {
	return worktree.ReceiveCheckoutHeader(ctx, conn, ref)
}
func receiveCheckoutHeaderAt(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string) (*receivedCheckout, error) {
	return worktree.ReceiveCheckoutHeaderAt(ctx, conn, ref, commitID)
}

func changedPathsFromSnapshot(base BaseSnapshot, current map[string]workingFile) []string {
	return worktree.ChangedPathsFromSnapshot(base, current)
}
func (r Runner) snapshotEdits(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, upload bool) ([]*corev1.FileEdit, map[string]workingFile, error) {
	return worktree.SnapshotEdits(ctx, r.worktreeHost(), conn, cfg, ws, upload)
}
func (r Runner) snapshotEditsAgainstBase(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, base BaseSnapshot, upload bool) ([]*corev1.FileEdit, map[string]workingFile, error) {
	return worktree.SnapshotEditsAgainstBase(ctx, r.worktreeHost(), conn, cfg, ws, base, upload)
}
func (r Runner) snapshotEditsFromSourceWithStats(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, source editSource, base BaseSnapshot, upload bool, hashConcurrency, uploadConcurrency int, review func(workspaceEdits) error) (workspaceEdits, snapshotEditsStats, error) {
	return worktree.SnapshotEditsFromSourceWithStats(ctx, r.worktreeHost(), conn, cfg, ws, source, base, upload, hashConcurrency, uploadConcurrency, review)
}
func (r Runner) stackSnapshotThroughChangesetFromBase(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, base BaseSnapshot, stack *corev1.ChangesetStack, throughChangesetID string) (BaseSnapshot, error) {
	return worktree.StackSnapshotThroughChangesetFromBase(ctx, r.worktreeHost(), conn, cfg, ws, base, stack, throughChangesetID)
}
func (r Runner) resolveStackAncestorEdits(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, baseCommitID string, stack *corev1.ChangesetStack, throughChangesetID string) ([]*corev1.FileEdit, error) {
	return worktree.ResolveStackAncestorEdits(ctx, r.worktreeHost(), conn, cfg, baseCommitID, stack, throughChangesetID)
}
func applyFileEditsToSnapshot(ws WorkspaceConfig, base *BaseSnapshot, edits []*corev1.FileEdit) error {
	return worktree.ApplyFileEditsToSnapshot(ws, base, edits)
}

func validateExcludePatterns(raw []string) ([]string, error) {
	patterns, err := worktree.ValidateExcludePatterns(raw)
	if err != nil {
		var invalid *worktree.InvalidExcludeError
		if errors.As(err, &invalid) {
			return nil, userError("invalid_exclude", invalid.Error(), "Use a path or glob such as design/draft.md or scratch/**.")
		}
		return nil, err
	}
	return patterns, nil
}
func filterExcludedWorkspaceEdits(ws WorkspaceConfig, found workspaceEdits, patterns []string) workspaceEdits {
	return worktree.FilterExcludedWorkspaceEdits(ws, found, patterns)
}
func (r Runner) editSourceFor(ws WorkspaceConfig) (editSource, error) {
	return worktree.EditSourceFor(r.worktreeHost(), ws)
}
func (r Runner) lazyLayerEditSourceFor(ws WorkspaceConfig, ancestorEdits []*corev1.FileEdit) (*daemonLayerView, overlayEditSource, bool, error) {
	view, src, ok, err := worktree.LazyLayerEditSourceFor(r.worktreeHost(), ws, ancestorEdits)
	if err != nil || !ok {
		return nil, src, ok, err
	}
	dlv, _ := view.(*daemonLayerView)
	return dlv, src, ok, nil
}
func readWorkingFile(file workingFile, cache *clientcache.ObjectCache) ([]byte, error) {
	return worktree.ReadWorkingFile(file, cache)
}
