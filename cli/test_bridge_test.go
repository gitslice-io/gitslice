package cli

import (
	"context"
	"io"
	"time"

	"gitslice.io/gitslice/cli/internal/cmd/changeset"
	stackcmd "gitslice.io/gitslice/cli/internal/cmd/stack"
	workspacecmd "gitslice.io/gitslice/cli/internal/cmd/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// Test-only compatibility aliases and Runner shims forwarding root integration
// tests onto the extracted internal/cmd/{changeset,stack,workspace} packages.

const (
	reviewMinNewDirFiles              = changeset.ReviewMinNewDirFiles
	captureCaptured                   = changeset.CaptureCaptured
	defaultWorkspaceSyncMergeStrategy = workspacecmd.DefaultSyncMergeStrategy
	workspaceSyncMergeLine            = workspacecmd.SyncMergeLine
	workspaceSyncMergeManual          = workspacecmd.SyncMergeManual
	workspaceSyncMergeOurs            = workspacecmd.SyncMergeOurs
	workspaceSyncMergeTheirs          = workspacecmd.SyncMergeTheirs
)

type (
	changesetWaitConfig   = changeset.WaitConfig
	captureDiagnostics    = changeset.CaptureDiagnostics
	captureResult         = changeset.CaptureResult
	createSubmitOptions   = changeset.CreateSubmitOptions
	emptyChangesetOptions = changeset.EmptyChangesetOptions
	reviewOptions         = changeset.ReviewOptions
	stackOutput           = stackcmd.StackOutput
	statusOutput          = workspacecmd.StatusOutput
	workspaceInfoOutput   = workspacecmd.InfoOutput
	workspaceSyncOutput   = workspacecmd.SyncOutput
)

// Changeset helpers.

func setSubmitRetryIntervalForTest(d time.Duration) func() {
	return changeset.SetSubmitRetryIntervalForTest(d)
}

func reflectionHintForChangeset(cs *corev1.Changeset) (bool, string) {
	return changeset.ReflectionHintForChangeset(cs)
}

func landedByServerMerge(cs *corev1.Changeset, expectedPatchsetID string) bool {
	return changeset.LandedByServerMerge(cs, expectedPatchsetID)
}

func newCheckProgressWatch(out io.Writer) *changeset.CheckProgressWatch {
	return changeset.NewCheckProgressWatch(out)
}

func printChangesetDetails(w io.Writer, cs *corev1.Changeset, color bool) {
	changeset.PrintChangesetDetails(w, cs, color)
}

func changedPathsFromEdits(edits []*corev1.FileEdit) []string {
	return changeset.ChangedPathsFromEdits(edits)
}

func newDirAdditions(edits []*corev1.FileEdit, base BaseSnapshot, includedPaths []string) []changeset.NewDirAddition {
	return changeset.NewDirAdditions(edits, base, includedPaths)
}

func repeatsSlicePath(p string, includedPaths []string) bool {
	return changeset.RepeatsSlicePath(p, includedPaths)
}

func (r Runner) resolveChangesetWaitConfig() changesetWaitConfig {
	return changeset.ResolveWaitConfig(r.changesetWait)
}

func (r Runner) requiredCommandMessage(opts commandOptions, value, prompt, message, hint string) (string, error) {
	return changeset.RequiredCommandMessage(r.asApp(), opts, value, prompt, message, hint)
}

func (r Runner) writeCaptureDiagnostics(stats captureDiagnostics) {
	changeset.WriteCaptureDiagnostics(r.asApp(), stats)
}

func (r Runner) waitForChangesetPublished(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, changesetID, changesetLabel string, timeout time.Duration, progress bool) (string, string, error) {
	return changeset.WaitForChangesetPublished(r.asApp(), r.changesetDeps(), ctx, conn, cfg, changesetID, changesetLabel, timeout, progress)
}

func (r Runner) runChangesetStatus(ctx context.Context, opts commandOptions, requestedID string, watch bool, watchTimeout time.Duration) error {
	return changeset.RunChangesetStatus(r.asApp(), r.changesetDeps(), ctx, opts, requestedID, watch, watchTimeout)
}

func (r Runner) runChangesetSubmit(ctx context.Context, opts commandOptions, requestedID string, watch bool, watchTimeout time.Duration) error {
	return changeset.RunChangesetSubmit(r.asApp(), r.changesetDeps(), ctx, opts, requestedID, watch, watchTimeout)
}

func (r Runner) runChangesetCreate(ctx context.Context, opts commandOptions, title string, empty emptyChangesetOptions, review reviewOptions) error {
	return changeset.RunChangesetCreate(r.asApp(), r.changesetDeps(), ctx, opts, title, empty, review)
}

func (r Runner) runChangesetUpdate(ctx context.Context, opts commandOptions) error {
	return changeset.RunChangesetUpdate(r.asApp(), r.changesetDeps(), ctx, opts)
}

func (r Runner) runChangesetAbandon(ctx context.Context, opts commandOptions, requestedID, reason string) error {
	return changeset.RunChangesetAbandon(r.asApp(), r.changesetDeps(), ctx, opts, requestedID, reason)
}

func (r Runner) runStackCreate(ctx context.Context, opts commandOptions, title, description, parentSelector string, root, sibling, all bool, submit createSubmitOptions, empty emptyChangesetOptions, review reviewOptions) error {
	return changeset.RunStackCreate(r.asApp(), r.changesetDeps(), ctx, opts, title, description, parentSelector, root, sibling, all, submit, empty, review)
}

func (r Runner) runStackModify(ctx context.Context, opts commandOptions, message string, noRestack, all bool) error {
	return changeset.RunStackModify(r.asApp(), r.changesetDeps(), ctx, opts, message, noRestack, all)
}

func (r Runner) runStackSubmit(ctx context.Context, opts commandOptions, requestedID string, stackFlag bool, subtree string, watch bool, watchTimeout time.Duration) error {
	return changeset.RunStackSubmit(r.asApp(), r.changesetDeps(), ctx, opts, requestedID, stackFlag, subtree, watch, watchTimeout)
}

func (r Runner) submitWhenChecksReport(ctx context.Context, opts commandOptions, conn *grpc.ClientConn, cfg UserConfig, state WorkspaceState, timeout time.Duration) (*corev1.SubmitStackResponse, error) {
	return changeset.SubmitWhenChecksReport(r.asApp(), r.changesetDeps(), ctx, opts, conn, cfg, state, timeout)
}

func (r Runner) captureChangeset(ctx context.Context, opts commandOptions, title string, noChecks bool) (captureResult, error) {
	return changeset.CaptureChangeset(r.asApp(), r.changesetDeps(), ctx, opts, title, noChecks)
}

func (r Runner) reviewEdits(opts commandOptions, ws WorkspaceConfig, base BaseSnapshot, review reviewOptions) editReview {
	return changeset.ReviewEdits(r.asApp(), opts, ws, base, review)
}

func (r Runner) reviewLazyEdits(opts commandOptions, ws WorkspaceConfig, view layerView, ancestorEdits []*corev1.FileEdit, review reviewOptions) func(workspaceEdits) error {
	return changeset.ReviewLazyEdits(r.asApp(), r.changesetDeps(), opts, ws, view, ancestorEdits, review)
}

func (r Runner) askToAddFiles() error {
	return changeset.AskToAddFiles(r.asApp())
}

func (r Runner) landLazyWorkspace(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, lazy *lazyWorkspace, landed *corev1.Patchset, commitID string, state WorkspaceState) error {
	return changeset.LandLazyWorkspace(r.asApp(), r.changesetDeps(), ctx, conn, cfg, ws, changesetLazyAdapter{r: r, lw: lazy}, landed, commitID, state)
}

// Stack helpers.

func printStackWithActive(w io.Writer, stack *corev1.ChangesetStack, activeID string) {
	stackcmd.PrintStackWithActive(w, stack, activeID)
}

func printWorkspaceStack(w io.Writer, stack *corev1.ChangesetStack, activeID string) {
	stackcmd.PrintWorkspaceStack(w, stack, activeID)
}

func (r Runner) runStackUp(ctx context.Context, opts commandOptions, entry string) error {
	return stackcmd.RunUp(r.asApp(), r.stackDeps(), ctx, opts, entry)
}

func (r Runner) runStackDown(ctx context.Context, opts commandOptions, steps int) error {
	return stackcmd.RunDown(r.asApp(), r.stackDeps(), ctx, opts, steps)
}

func (r Runner) runStackTop(ctx context.Context, opts commandOptions) error {
	return stackcmd.RunTop(r.asApp(), r.stackDeps(), ctx, opts)
}

func (r Runner) runStackBottom(ctx context.Context, opts commandOptions) error {
	return stackcmd.RunBottom(r.asApp(), r.stackDeps(), ctx, opts)
}

func (r Runner) runStackSwitch(ctx context.Context, opts commandOptions, entry string) error {
	return stackcmd.RunSwitch(r.asApp(), r.stackDeps(), ctx, opts, entry)
}

func (r Runner) runStackMove(ctx context.Context, opts commandOptions, entry, onto string, order int64) error {
	return stackcmd.RunMove(r.asApp(), r.stackDeps(), ctx, opts, entry, onto, order)
}

func (r Runner) runStackDetach(ctx context.Context, opts commandOptions, entry, title string) error {
	return stackcmd.RunDetach(r.asApp(), r.stackDeps(), ctx, opts, entry, title)
}

func (r Runner) runStackRestack(ctx context.Context, opts commandOptions, entry string, children, all bool) error {
	return stackcmd.RunRestack(r.asApp(), r.stackDeps(), ctx, opts, entry, children, all)
}

// Workspace helpers.

func changeHeadline(changes []pathChange) string {
	converted := make([]workspacecmd.PathChange, len(changes))
	for i, c := range changes {
		converted[i] = workspacecmd.PathChange{
			Path:    c.Path,
			Kind:    c.Kind,
			OldPath: c.OldPath,
			Added:   c.Added,
			Removed: c.Removed,
			Counted: c.Counted,
			Binary:  c.Binary,
		}
	}
	return workspacecmd.ChangeHeadline(converted)
}

func syncConflictsError(count int) error {
	return workspacecmd.SyncConflictsError(count)
}

func stackLanded(ctx context.Context, client corev1.ChangesetServiceClient, stack *corev1.ChangesetStack, currentChangesetID string) (bool, error) {
	return workspacecmd.StackLanded(ctx, client, stack, currentChangesetID)
}

func selectSyncPreSnapshotPatchset(cs *corev1.Changeset, oldBaseCommitID, currentPatchsetID string) *corev1.Patchset {
	return workspacecmd.SelectSyncPreSnapshotPatchset(cs, oldBaseCommitID, currentPatchsetID)
}

func buildWorkspaceSyncPlan(oldBaseCommitID, newBaseCommitID string, base BaseSnapshot, current map[string]workingFile, remote map[string]remoteWorkspaceFile) workspaceSyncPlan {
	return workspacecmd.BuildSyncPlan(oldBaseCommitID, newBaseCommitID, base, current, remote)
}

func (r Runner) runStatus(ctx context.Context, opts commandOptions, localOnly, relative bool) error {
	return workspacecmd.RunStatus(r.asApp(), r.workspaceDeps(), ctx, opts, localOnly, relative)
}

func (r Runner) runWorkspaceInit(ctx context.Context, opts commandOptions, sliceRef, conversationID string) error {
	return workspacecmd.RunInit(r.asApp(), r.workspaceDeps(), ctx, opts, sliceRef, conversationID)
}

func (r Runner) requireEmptyWorkspaceInitDir() error {
	return workspacecmd.RequireEmptyInitDir(r.asApp())
}

func (r Runner) runWorkspaceSync(ctx context.Context, opts commandOptions, mergeStrategy string) error {
	return workspacecmd.RunSync(r.asApp(), r.workspaceDeps(), ctx, opts, mergeStrategy)
}

func (r Runner) writeWorkspaceSyncOutput(opts commandOptions, oldBaseCommitID, newBaseCommitID string, output workspaceSyncOutput) error {
	return workspacecmd.WriteSyncOutput(r.asApp(), opts, oldBaseCommitID, newBaseCommitID, output)
}

func (r Runner) applyWorkspaceSyncMergeStrategy(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, oldBaseCommitID, newBaseCommitID, strategy string, base BaseSnapshot, current map[string]workingFile, remote map[string]remoteWorkspaceFile, plan *workspaceSyncPlan) error {
	return workspacecmd.ApplySyncMergeStrategy(ctx, repo, cache, oldBaseCommitID, newBaseCommitID, strategy, base, current, remote, plan)
}

func (r Runner) applyWorkspaceSyncMergeStrategyWithOptions(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, oldBaseCommitID, newBaseCommitID, strategy string, noRegenerate bool, base BaseSnapshot, current map[string]workingFile, remote map[string]remoteWorkspaceFile, plan *workspaceSyncPlan) error {
	return workspacecmd.ApplySyncMergeStrategyWithOptions(ctx, repo, cache, oldBaseCommitID, newBaseCommitID, strategy, noRegenerate, base, current, remote, plan)
}

func (r Runner) dropIgnoredLazyEdits(rec mountRecord, edits []lazyfs.Edit, read func(rel string) []byte) []lazyfs.Edit {
	return workspacecmd.DropIgnoredLazyEdits(r.workspaceDeps(), rec, edits, read)
}

func (r Runner) lazyWorkspaceEdits(ctx context.Context, rec mountRecord, mounted bool) ([]lazyfs.Edit, error) {
	return workspacecmd.LazyWorkspaceEdits(r.asApp(), r.workspaceDeps(), ctx, rec, mounted)
}

func (r Runner) writeCachedDependencyTree(stack *corev1.ChangesetStack) {
	workspacecmd.WriteCachedDependencyTree(r.asApp(), stack)
}

func (r Runner) readCachedDependencyTree(stackID string) *corev1.ChangesetStack {
	return workspacecmd.ReadCachedDependencyTree(r.asApp(), stackID)
}
