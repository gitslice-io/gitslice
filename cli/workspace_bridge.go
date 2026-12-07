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
	"gitslice.io/gitslice/contracts/agentconfig"
	"gitslice.io/gitslice/contracts/mergerules"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

const (
	ancestorGuidesDirName = worktree.AncestorGuidesDirName
	syncRegenerateTimeout = worktree.SyncRegenerateTimeout
)

type (
	workingFile               = worktree.WorkingFile
	workspaceScanStats        = worktree.ScanStats
	remoteWorkspaceFile       = worktree.RemoteFile
	mergedWorkspaceFile       = worktree.MergedFile
	workspaceSyncPlan         = worktree.SyncPlan
	syncRegenerateTarget      = worktree.SyncRegenerateTarget
	AncestorAgentGuide        = worktree.AncestorAgentGuide
	workspaceAgentSetupOutput = worktree.AgentSetupOutput
	workspaceAgentSetupParams = worktree.AgentSetupParams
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
func ensureNotReservedGsPath(p string) error  { return worktree.EnsureNotReservedGsPath(p) }
func cleanConfinedRelPath(rel string) (string, error) {
	return worktree.CleanConfinedRelPath(rel)
}
func ensureConfinedDir(root, relDir string) (string, error) {
	return worktree.EnsureConfinedDir(root, relDir)
}
func writeConfinedWorkspaceFile(root, rel string, mode uint32, r io.Reader) (string, int64, error) {
	return worktree.WriteConfinedFile(root, rel, mode, r)
}
func cloneConfinedWorkspaceFile(root, rel string, mode uint32, srcPath string) (string, int64, bool, error) {
	return worktree.CloneConfinedFile(root, rel, mode, srcPath)
}
func removeConfinedWorkspaceFile(root, rel string) error {
	return worktree.RemoveConfinedFile(root, rel)
}
func readConfinedWorkspaceFile(root, rel string) ([]byte, error) {
	return worktree.ReadConfinedFile(root, rel)
}

func workspaceRef(ws WorkspaceConfig) *corev1.WorkspaceRef { return worktree.WorkspaceRef(ws) }
func canonicalIncludedRoot(value string) (string, error) {
	return worktree.CanonicalIncludedRoot(value)
}
func workspaceInputToGlobalPath(ws WorkspaceConfig, value string) (string, error) {
	return worktree.InputToGlobalPath(ws, value)
}
func relativePathToGlobalPath(ws WorkspaceConfig, value string) (string, error) {
	return worktree.RelativePathToGlobalPath(ws, value)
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
func (r Runner) scanWorkspaceFilesWithStats(ctx context.Context, ws WorkspaceConfig, concurrency int, tracked ...map[string]BaseSnapshotFile) (map[string]workingFile, workspaceScanStats, error) {
	return worktree.ScanFilesWithStats(ctx, r.worktreeHost(), ws, concurrency, tracked...)
}
func hashWorkspaceFiles(ctx context.Context, paths []string, concurrency int, hashFile func(string) (clientcache.Object, error)) ([]clientcache.Object, error) {
	return worktree.HashWorkspaceFiles(ctx, paths, concurrency, hashFile)
}
func workspaceWalkWorkers(hint int) int                      { return worktree.WalkWorkers(hint) }
func shouldSkipWorkspacePath(rel string, d fs.DirEntry) bool { return worktree.ShouldSkip(rel, d) }

func (r Runner) remoteWorkspaceFiles(ctx context.Context, repo corev1.RepositoryServiceClient, ws WorkspaceConfig, commitID string) (map[string]remoteWorkspaceFile, error) {
	return worktree.RemoteWorkspaceFiles(ctx, repo, ws, commitID)
}
func remoteBaseSnapshotFiles(files map[string]remoteWorkspaceFile) map[string]BaseSnapshotFile {
	return worktree.RemoteBaseSnapshotFiles(files)
}
func resolveConfinedWorkspaceRel(root string, ws WorkspaceConfig, current map[string]workingFile, globalPath string) (string, error) {
	return worktree.ResolveConfinedWorkspaceRel(root, ws, current, globalPath)
}
func removeWorkspaceFile(root string, ws WorkspaceConfig, current map[string]workingFile, globalPath string) error {
	return worktree.RemoveWorkspaceFile(root, ws, current, globalPath)
}
func (r Runner) writeWorkspaceRemoteFile(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, root string, ws WorkspaceConfig, current map[string]workingFile, commitID string, file remoteWorkspaceFile) error {
	return worktree.WriteWorkspaceRemoteFile(ctx, repo, cache, root, ws, current, commitID, file)
}
func (r Runner) writeWorkspaceMergedFile(root string, ws WorkspaceConfig, current map[string]workingFile, file mergedWorkspaceFile) error {
	return worktree.WriteWorkspaceMergedFile(root, ws, current, file)
}

func workspaceConflict(oldBaseCommitID, newBaseCommitID, p string, base BaseSnapshotFile, baseOK bool, local BaseSnapshotFile, localOK bool, remote BaseSnapshotFile, remoteOK bool) WorkspaceConflict {
	return worktree.NewConflict(oldBaseCommitID, newBaseCommitID, p, base, baseOK, local, localOK, remote, remoteOK)
}
func newWorkspaceConflict(oldBaseCommitID, newBaseCommitID, p string, base BaseSnapshotFile, baseOK bool, local BaseSnapshotFile, localOK bool, remote BaseSnapshotFile, remoteOK bool) WorkspaceConflict {
	return worktree.NewConflict(oldBaseCommitID, newBaseCommitID, p, base, baseOK, local, localOK, remote, remoteOK)
}
func conflictClass(baseOK, localOK, remoteOK bool) string {
	return worktree.ConflictClass(baseOK, localOK, remoteOK)
}
func conflictFileFingerprint(file BaseSnapshotFile, ok bool) string {
	return worktree.FileFingerprint(file, ok)
}
func (r Runner) materializeWorkspaceConflict(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, root string, ws WorkspaceConfig, oldBaseCommitID, newBaseCommitID string, base BaseSnapshot, current map[string]workingFile, remote map[string]remoteWorkspaceFile, conflict WorkspaceConflict) error {
	return worktree.MaterializeConflict(ctx, repo, cache, root, ws, oldBaseCommitID, newBaseCommitID, base, current, remote, conflict)
}
func (r Runner) workspaceConflictContent(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, oldBaseCommitID, newBaseCommitID string, base BaseSnapshot, current map[string]workingFile, remote map[string]remoteWorkspaceFile, conflict WorkspaceConflict) ([]byte, uint32, bool, error) {
	return worktree.ConflictContent(ctx, repo, cache, oldBaseCommitID, newBaseCommitID, base, current, remote, conflict)
}
func (r Runner) workspaceConflictContentInRoot(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, root, oldBaseCommitID, newBaseCommitID string, base BaseSnapshot, current map[string]workingFile, remote map[string]remoteWorkspaceFile, conflict WorkspaceConflict) ([]byte, uint32, bool, error) {
	return worktree.ConflictContentInRoot(ctx, repo, cache, root, oldBaseCommitID, newBaseCommitID, base, current, remote, conflict)
}
func (r Runner) materializeStackRestackConflicts(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, conflicts []WorkspaceConflict) error {
	return worktree.MaterializeStackRestackConflicts(ctx, r.worktreeHost(), conn, cfg, ws, conflicts)
}
func materializeStackRestackConflict(ctx context.Context, blob corev1.BlobServiceClient, cache *clientcache.ObjectCache, sliceRef *corev1.SliceRef, root string, ws WorkspaceConfig, conflict WorkspaceConflict) error {
	return worktree.MaterializeStackRestackConflict(ctx, blob, cache, sliceRef, root, ws, conflict)
}
func (r Runner) remoteFileBytes(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, commitID string, file BaseSnapshotFile, exists bool) ([]byte, bool, error) {
	return worktree.RemoteFileBytes(ctx, repo, cache, commitID, file, exists)
}
func remoteFileBytes(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, commitID string, file BaseSnapshotFile, exists bool) ([]byte, bool, error) {
	return worktree.RemoteFileBytes(ctx, repo, cache, commitID, file, exists)
}
func localWorkspaceFileBytes(file workingFile, exists bool) ([]byte, bool, error) {
	return worktree.LocalWorkspaceFileBytes(file, exists)
}
func confinedLocalWorkspaceFileBytes(root string, cache *clientcache.ObjectCache, file workingFile, exists bool) ([]byte, bool, error) {
	return worktree.ConfinedLocalWorkspaceFileBytes(root, cache, file, exists)
}
func isTextConflictSide(data []byte, exists bool) bool {
	return worktree.IsTextConflictSide(data, exists)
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
func workspaceConflictStatePaths(state WorkspaceConflictState) []string {
	return worktree.ConflictStatePaths(state)
}
func (r Runner) unresolvedWorkspaceConflictPaths(ws WorkspaceConfig, state WorkspaceConflictState) ([]string, error) {
	return worktree.UnresolvedConflictPaths(r.worktreeHost(), ws, state)
}
func hasConflictMarkers(data []byte) bool          { return worktree.HasConflictMarkers(data) }
func hasWorkspaceConflictMarkers(data []byte) bool { return worktree.HasConflictMarkers(data) }

func (r Runner) lookupSyncMergeRule(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, newBaseCommitID string, remote map[string]remoteWorkspaceFile, targetPath string) (mergerules.MatchedRule, bool, error) {
	return worktree.LookupSyncMergeRule(ctx, repo, cache, newBaseCommitID, remote, targetPath)
}
func (r Runner) applyMatchedSyncMergeRule(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, oldBaseCommitID, newBaseCommitID string, base BaseSnapshot, current map[string]workingFile, remote map[string]remoteWorkspaceFile, conflict WorkspaceConflict, matched mergerules.MatchedRule, plan *workspaceSyncPlan) (bool, error) {
	return worktree.ApplyMatchedSyncMergeRule(ctx, repo, cache, oldBaseCommitID, newBaseCommitID, base, current, remote, conflict, matched, plan)
}
func recordSyncRecheck(plan *workspaceSyncPlan, targetPath string, checks []string) {
	worktree.RecordSyncRecheck(plan, targetPath, checks)
}
func (r Runner) runSyncRegenerators(ctx context.Context, ws WorkspaceConfig, root string, targets []syncRegenerateTarget, plan *workspaceSyncPlan) ([]string, error) {
	return worktree.RunSyncRegenerators(ctx, ws, root, targets, plan)
}

func ancestorGuideDirs(includedPaths []string) []string {
	return worktree.AncestorGuideDirs(includedPaths)
}
func ancestorGuideCandidatePaths(includedPaths []string) []string {
	return worktree.AncestorGuideCandidatePaths(includedPaths)
}
func (r Runner) hydrateAncestorAgentGuides(ctx context.Context, repo corev1.RepositoryServiceClient, commitID, gsDir string, includedPaths []string) []AncestorAgentGuide {
	return worktree.HydrateAncestorAgentGuides(ctx, repo, commitID, gsDir, includedPaths)
}
func isSafeAncestorRelPath(rel string) bool { return worktree.IsSafeAncestorRelPath(rel) }
func safeJoinUnder(baseDir, relSlash string) (string, bool) {
	return worktree.SafeJoinUnder(baseDir, relSlash)
}
func writeReadOnlyGuideFile(destPath string, data []byte) error {
	return worktree.WriteReadOnlyGuideFile(destPath, data)
}

func (r Runner) runWorkspaceAgentSetup(opts commandOptions, params workspaceAgentSetupParams) error {
	out, err := worktree.RunAgentSetup(r.worktreeHost(), params)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	worktree.FormatAgentSetupText(r.stdout(), out)
	return nil
}
func flattenHarnessFlags(flags []string) []string { return worktree.FlattenHarnessFlags(flags) }
func (r Runner) resolveAgentConfigPath(explicit string) (string, string, error) {
	return worktree.ResolveAgentConfigPath(r.worktreeHost(), explicit)
}
func displayRelPath(base, abs string) string { return worktree.DisplayRelPath(base, abs) }
func discoverMaterializedAncestorGuides(wsRoot string) []string {
	return worktree.DiscoverMaterializedAncestorGuides(wsRoot)
}
func projectClaudeSettings(settingsPath string, cfg *agentconfig.File, dryRun bool) (string, []string, error) {
	return worktree.ProjectClaudeSettings(settingsPath, cfg, dryRun)
}
func projectHarnessSkills(cwd, targetDir string, skills, harnesses []string, dryRun bool) ([]worktree.SkillProjectionOutput, error) {
	return worktree.ProjectHarnessSkills(cwd, targetDir, skills, harnesses, dryRun)
}

func (r Runner) hydrateWorkspacePaths(ctx context.Context, conn *grpc.ClientConn, ws WorkspaceConfig, commitID string, requested []string, cache *clientcache.ObjectCache) (hydrateResult, error) {
	return worktree.HydrateWorkspacePaths(ctx, r.worktreeHost(), conn, ws, commitID, requested, cache)
}
func (r Runner) hydrateListing(ctx context.Context, conn *grpc.ClientConn, root string, ws WorkspaceConfig, checkout *receivedCheckout, cache *clientcache.ObjectCache) (hydrateResult, error) {
	return worktree.HydrateListing(ctx, conn, root, ws, checkout, cache)
}
func hydrateListing(ctx context.Context, conn *grpc.ClientConn, root string, ws WorkspaceConfig, checkout *receivedCheckout, cache *clientcache.ObjectCache) (hydrateResult, error) {
	return worktree.HydrateListing(ctx, conn, root, ws, checkout, cache)
}
func (r Runner) hydrateWith(ctx context.Context, conn *grpc.ClientConn, ws WorkspaceConfig, commitID string, cache *clientcache.ObjectCache, add func(*workspaceHydrator) error) (hydrateResult, error) {
	return worktree.HydrateWith(ctx, r.worktreeHost(), conn, ws, commitID, cache, add)
}
func hydrateWithRoot(ctx context.Context, conn *grpc.ClientConn, root string, ws WorkspaceConfig, commitID string, cache *clientcache.ObjectCache, fullSlice bool, add func(*workspaceHydrator) error) (hydrateResult, error) {
	return worktree.HydrateWithRoot(ctx, conn, root, ws, commitID, cache, fullSlice, add)
}

func receiveCheckoutAt(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache) (*receivedCheckout, error) {
	return worktree.ReceiveCheckoutAt(ctx, conn, ref, commitID, cache)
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
func receiveCheckoutStream(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache, includeContent bool) (*receivedCheckout, error) {
	return worktree.ReceiveCheckoutStream(ctx, conn, ref, commitID, cache, includeContent)
}

func changedPathsFromSnapshot(base BaseSnapshot, current map[string]workingFile) []string {
	return worktree.ChangedPathsFromSnapshot(base, current)
}
func workingFilesFromSnapshot(snapshot BaseSnapshot) map[string]workingFile {
	return worktree.WorkingFilesFromSnapshot(snapshot)
}
func sameSnapshotFile(a BaseSnapshotFile, aOK bool, b BaseSnapshotFile, bOK bool) bool {
	return worktree.SameSnapshotFile(a, aOK, b, bOK)
}
func normalizedSnapshotMode(mode uint32) uint32 { return worktree.NormalizedSnapshotMode(mode) }
func sameWorkspaceMode(base, local uint32) bool { return worktree.SameWorkspaceMode(base, local) }
func (r Runner) snapshotEdits(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, upload bool) ([]*corev1.FileEdit, map[string]workingFile, error) {
	return worktree.SnapshotEdits(ctx, r.worktreeHost(), conn, cfg, ws, upload)
}
func (r Runner) snapshotEditsWithStats(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, upload bool, hashConcurrency, uploadConcurrency int) ([]*corev1.FileEdit, map[string]workingFile, snapshotEditsStats, error) {
	return worktree.SnapshotEditsWithStats(ctx, r.worktreeHost(), conn, cfg, ws, upload, hashConcurrency, uploadConcurrency)
}
func (r Runner) snapshotEditsAgainstBase(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, base BaseSnapshot, upload bool) ([]*corev1.FileEdit, map[string]workingFile, error) {
	return worktree.SnapshotEditsAgainstBase(ctx, r.worktreeHost(), conn, cfg, ws, base, upload)
}
func (r Runner) snapshotEditsReviewed(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, base BaseSnapshot, review editReview) ([]*corev1.FileEdit, map[string]workingFile, error) {
	return worktree.SnapshotEditsReviewed(ctx, r.worktreeHost(), conn, cfg, ws, base, review)
}
func (r Runner) snapshotEditsAgainstBaseWithStats(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, base BaseSnapshot, upload bool, hashConcurrency, uploadConcurrency int, review editReview) ([]*corev1.FileEdit, map[string]workingFile, snapshotEditsStats, error) {
	return worktree.SnapshotEditsAgainstBaseWithStats(ctx, r.worktreeHost(), conn, cfg, ws, base, upload, hashConcurrency, uploadConcurrency, review)
}
func (r Runner) snapshotEditsFromSourceWithStats(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, source editSource, base BaseSnapshot, upload bool, hashConcurrency, uploadConcurrency int, review func(workspaceEdits) error) (workspaceEdits, snapshotEditsStats, error) {
	return worktree.SnapshotEditsFromSourceWithStats(ctx, r.worktreeHost(), conn, cfg, ws, source, base, upload, hashConcurrency, uploadConcurrency, review)
}
func (r Runner) stackBaseSnapshotThroughChangeset(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, stack *corev1.ChangesetStack, throughChangesetID string) (BaseSnapshot, error) {
	return worktree.StackBaseSnapshotThroughChangeset(ctx, r.worktreeHost(), conn, cfg, ws, stack, throughChangesetID)
}
func (r Runner) stackSnapshotThroughChangesetFromBase(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, base BaseSnapshot, stack *corev1.ChangesetStack, throughChangesetID string) (BaseSnapshot, error) {
	return worktree.StackSnapshotThroughChangesetFromBase(ctx, r.worktreeHost(), conn, cfg, ws, base, stack, throughChangesetID)
}
func (r Runner) resolveStackPathChangesets(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, baseCommitID string, stack *corev1.ChangesetStack, throughChangesetID string) ([]*corev1.Changeset, error) {
	return worktree.ResolveStackPathChangesets(ctx, r.worktreeHost(), conn, cfg, baseCommitID, stack, throughChangesetID)
}
func (r Runner) resolveStackAncestorEdits(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, baseCommitID string, stack *corev1.ChangesetStack, throughChangesetID string) ([]*corev1.FileEdit, error) {
	return worktree.ResolveStackAncestorEdits(ctx, r.worktreeHost(), conn, cfg, baseCommitID, stack, throughChangesetID)
}
func applyCurrentPatchsetToSnapshot(ws WorkspaceConfig, base *BaseSnapshot, cs *corev1.Changeset) error {
	return worktree.ApplyCurrentPatchsetToSnapshot(ws, base, cs)
}
func applyFileEditsToSnapshot(ws WorkspaceConfig, base *BaseSnapshot, edits []*corev1.FileEdit) error {
	return worktree.ApplyFileEditsToSnapshot(ws, base, edits)
}
func deleteSnapshotPath(files map[string]BaseSnapshotFile, p string) {
	worktree.DeleteSnapshotPath(files, p)
}
func renameSnapshotPath(ws WorkspaceConfig, files map[string]BaseSnapshotFile, oldPath, newPath string) error {
	return worktree.RenameSnapshotPath(ws, files, oldPath, newPath)
}
func copySnapshotPath(ws WorkspaceConfig, files map[string]BaseSnapshotFile, oldPath, newPath string) error {
	return worktree.CopySnapshotPath(ws, files, oldPath, newPath)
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
func (r Runner) withExcludePatterns(raw []string) (Runner, error) {
	patterns, err := validateExcludePatterns(raw)
	if err != nil {
		return r, err
	}
	r.excludePatterns = patterns
	return r, nil
}
func workspacePathCandidates(ws WorkspaceConfig, globalPath string) []string {
	return worktree.WorkspacePathCandidates(ws, globalPath)
}
func matchesAnyWorkspaceGlob(ws WorkspaceConfig, globalPath string, patterns []string) bool {
	return worktree.MatchesAnyWorkspaceGlob(ws, globalPath, patterns)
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
