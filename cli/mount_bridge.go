package cli

import (
	"context"
	"fmt"
	"net"

	mountcmd "gitslice.io/gitslice/cli/internal/cmd/mount"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type (
	lazyWorkspace             = mountcmd.LazyWorkspace
	lazyEditsSnapshot         = mountcmd.LazyEditsSnapshot
	cachedLayerView           = mountcmd.CachedLayerView
	daemonLayerView           = mountcmd.DaemonLayerView
	mountRecord               = mountd.Record
	mountControlRequest       = mountd.ControlRequest
	mountControlReply         = mountd.ControlReply
	mountResolution           = mountd.Resolution
	mountRunOptions           = mountcmd.RunOptions
	lazySwitchOptions         = mountcmd.SwitchOptions
	mountListEntry            = mountcmd.ListEntry
	mountTopOutput            = mountcmd.TopOutput
	mountChangesOutput        = mountcmd.ChangesOutput
	mountRedirectListOutput   = mountcmd.RedirectListOutput
	mountRedirectChangeOutput = mountcmd.RedirectChangeOutput
	mountRestartOutput        = mountcmd.RestartOutput
	userConfigCache           = mountcmd.UserConfigCache
	lazyMarker                = mountcmd.LazyMarker
)

func (r Runner) mountDeps() mountcmd.Deps {
	return mountcmd.Deps{
		Home:                r.Home,
		Env:                 r.Env,
		Insecure:            r.Insecure,
		InsecureFromContext: insecureFromContext,
		ObjectCache:         r.objectCache,
		PruneObjectCache:    r.maybePruneObjectCache,
		DialLazy:            dialLazyReadOnly,
		AuthContext:         authContext,
		ReceiveCheckoutListingAt: func(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache) (*mountcmd.CheckoutListing, error) {
			co, err := receiveCheckoutListingAt(ctx, conn, ref, commitID, cache)
			if err != nil {
				return nil, err
			}
			return &mountcmd.CheckoutListing{
				Slice:    co.slice,
				CommitID: co.commitID,
				Entries:  co.entries,
			}, nil
		},
		ReceiveCheckoutHeaderAt: func(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string) (*mountcmd.CheckoutListing, error) {
			co, err := receiveCheckoutHeaderAt(ctx, conn, ref, commitID)
			if err != nil {
				return nil, err
			}
			return &mountcmd.CheckoutListing{
				Slice:    co.slice,
				CommitID: co.commitID,
				Entries:  co.entries,
			}, nil
		},
		ResolveInitChangesetTarget: func(ctx context.Context, cfg UserConfig, conn *grpc.ClientConn, sliceArg, changesetArg string) (*mountcmd.InitChangesetTarget, *corev1.SliceRef, error) {
			target, ref, err := r.resolveInitChangesetTarget(ctx, cfg, conn, sliceArg, changesetArg)
			if err != nil {
				return nil, nil, err
			}
			if target == nil {
				return nil, ref, nil
			}
			return &mountcmd.InitChangesetTarget{
				Changeset:    target.cs,
				Stack:        target.stack,
				BaseCommitID: target.baseCommitID,
			}, ref, nil
		},
		ResolveStackAncestorEdits: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, baseCommitID string, stack *corev1.ChangesetStack, targetChangesetID string) ([]*corev1.FileEdit, error) {
			return r.resolveStackAncestorEdits(ctx, conn, cfg, baseCommitID, stack, targetChangesetID)
		},
		DiscoverAgentMetadata: func(mountPath, gsDir string, includedPaths []string) mountcmd.AgentMetadata {
			var meta mountcmd.AgentMetadata
			meta.AgentGuides = discoverWorkspaceAgentGuidesAt(mountPath, includedPaths)
			for _, g := range listLocalAncestorAgentGuides(gsDir) {
				meta.AncestorAgentGuides = append(meta.AncestorAgentGuides, mountcmd.AncestorAgentGuide{
					LocalPath:  g.LocalPath,
					SourcePath: g.SourcePath,
				})
			}
			meta.AgentConfigs = discoverWorkspaceAgentConfigsAt(mountPath, includedPaths)
			return meta
		},
		ComputeReportedEdits: func(ctx context.Context, lw *mountcmd.LazyWorkspace, ws WorkspaceConfig, snap *mountcmd.LazyEditsSnapshot) (map[string]bool, any, error) {
			reported, err := reportedEditsFromSnapshot(ctx, lw, ws, snap)
			if err != nil {
				return nil, nil, err
			}
			pathsMap := make(map[string]bool, len(reported.edits))
			for _, edit := range reported.edits {
				pathsMap[edit.Path] = true
			}
			return pathsMap, reported, nil
		},
		TakeSwitchCheckpoint: func(ctx context.Context, lw *mountcmd.LazyWorkspace, ws WorkspaceConfig, message string, existing any, existingLoaded bool, reportedPayload any) error {
			var existingRecords []checkpointRecord
			if existing != nil {
				existingRecords, _ = existing.([]checkpointRecord)
			}
			var reported *workspaceEdits
			if reportedPayload != nil {
				reported, _ = reportedPayload.(*workspaceEdits)
			}
			_, _, _, err := r.takeCheckpointWithState(ctx, lw, ws, message, true, existingRecords, existingLoaded, reported)
			return err
		},
		AutoCheckpoint: func(ctx context.Context, lw *mountcmd.LazyWorkspace, reason string, snap *mountcmd.LazyEditsSnapshot) {
			var precomputed *workspaceEdits
			if snap != nil {
				if ws, err := r.readWorkspaceConfig(); err == nil {
					if reported, err := reportedEditsFromSnapshot(ctx, lw, ws, snap); err == nil {
						precomputed = reported
					}
				}
			}
			r.autoCheckpointWithEdits(ctx, lw, reason, precomputed)
		},
		RunCheckpoint:     r.runCheckpoint,
		RunCheckpointList: r.runCheckpointList,
		RunRewind:         r.runRewind,
		RunFork:           r.runFork,
		RunCacheStatus:    r.runCacheStatus,
		RunCachePrune:     r.runCachePrune,
	}
}

func reportedEditsFromSnapshot(ctx context.Context, lw *lazyWorkspace, ws WorkspaceConfig, snap *lazyEditsSnapshot) (*workspaceEdits, error) {
	if snap.Reported != nil {
		if existing, ok := snap.Reported.(*workspaceEdits); ok && existing != nil {
			return existing, nil
		}
	}
	source := overlayEditSource{
		fs:           cachedLayerView{Inner: lw.LayerView(), Snap: snap},
		ws:           ws,
		mountRoot:    lw.Root,
		useLayerBase: true,
	}
	found, err := source.edits(ctx, BaseSnapshot{CommitID: lw.BaseCommit()}, 0)
	if err != nil {
		return nil, err
	}
	snap.Reported = &found
	return &found, nil
}

func reportedEditsAgainstAncestorsFromSnapshot(ctx context.Context, lw *lazyWorkspace, ws WorkspaceConfig, snap *lazyEditsSnapshot, ancestorEdits []*corev1.FileEdit) (workspaceEdits, error) {
	if len(ancestorEdits) == 0 {
		reported, err := reportedEditsFromSnapshot(ctx, lw, ws, snap)
		if err != nil {
			return workspaceEdits{}, err
		}
		return *reported, nil
	}
	source := overlayEditSource{
		fs:            cachedLayerView{Inner: lw.LayerView(), Snap: snap},
		ws:            ws,
		mountRoot:     lw.Root,
		useLayerBase:  true,
		ancestorEdits: ancestorEdits,
	}
	return source.edits(ctx, BaseSnapshot{CommitID: lw.BaseCommit()}, 0)
}

func (r Runner) mountsRoot() string      { return mountcmd.MountsRoot(r.asApp(), r.mountDeps()) }
func (r Runner) mountRuntimeDir() string { return mountcmd.RuntimeDir(r.asApp(), r.mountDeps()) }
func (r Runner) mountStateDir(id string) string {
	return mountcmd.StateDir(r.asApp(), r.mountDeps(), id)
}
func (r Runner) mountGsDir(id string) string { return mountcmd.GsDir(r.asApp(), r.mountDeps(), id) }
func (r Runner) mountControlPath(id string) string {
	return mountcmd.ControlPath(r.asApp(), r.mountDeps(), id)
}
func (r Runner) mountSupervisorSocket() string {
	return mountcmd.SupervisorSocket(r.asApp(), r.mountDeps())
}
func (r Runner) readMountRecord(id string) (mountd.Record, error) {
	return mountcmd.ReadRecord(r.asApp(), r.mountDeps(), id)
}
func (r Runner) writeMountRecord(rec mountd.Record) error {
	return mountcmd.WriteRecord(r.asApp(), r.mountDeps(), rec)
}
func (r Runner) mountRecords() ([]mountd.Record, error) {
	return mountcmd.Records(r.asApp(), r.mountDeps())
}
func (r Runner) findMountRecord(selector string) (mountd.Record, error) {
	return mountcmd.FindRecord(r.asApp(), r.mountDeps(), selector)
}
func (r Runner) mountManifestPath(id, commitID string) string {
	return mountcmd.ManifestPath(r.asApp(), r.mountDeps(), id, commitID)
}
func (r Runner) loadMountManifest(rec mountd.Record) (*lazyfs.Manifest, error) {
	return mountcmd.LoadManifest(r.asApp(), r.mountDeps(), rec)
}
func (r Runner) callMountDaemon(id string, req mountd.ControlRequest) (mountd.ControlReply, error) {
	return mountcmd.CallDaemon(r.asApp(), r.mountDeps(), id, req)
}
func (r Runner) listenMountControl(id string) (net.Listener, func()) {
	return mountcmd.ListenControl(r.asApp(), r.mountDeps(), id)
}
func (r Runner) mountEnv(ctx context.Context) mountd.Env {
	return mountcmd.MountEnv(r.asApp(), r.mountDeps(), ctx)
}
func (r Runner) currentLazyWorkspace() (*lazyWorkspace, error) {
	return mountcmd.CurrentLazyWorkspace(r.asApp(), r.mountDeps())
}
func (r Runner) lazyWorkspaceAt(dir string) (mountd.Record, bool) {
	return mountcmd.LazyWorkspaceAt(r.asApp(), r.mountDeps(), dir)
}
func (r Runner) unmountLazyWorkspace(rec mountd.Record) error {
	return mountcmd.UnmountLazyWorkspace(r.asApp(), r.mountDeps(), rec)
}
func (r Runner) refuseInLazyWorkspace(what, instead string) error {
	return mountcmd.RefuseInLazyWorkspace(r.cwd(), what, instead)
}
func (r Runner) writeLazyWorkspaceState(rec mountd.Record, manifest *lazyfs.Manifest) error {
	return mountcmd.WriteLazyWorkspaceState(r.mountsRoot(), rec, manifest)
}
func (r Runner) newDaemonLayerView(rec mountd.Record, mountRoot string, manifest *lazyfs.Manifest) *daemonLayerView {
	return mountcmd.NewDaemonLayerView(r.asApp(), r.mountDeps(), rec, mountRoot, manifest)
}
func (r Runner) lazyListingAt(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, lw *lazyWorkspace, commitID string) (*lazyfs.Manifest, error) {
	return mountcmd.LazyListingAt(r.asApp(), r.mountDeps(), ctx, conn, cfg, lw, commitID)
}
func (r Runner) rebaseLazyWorkspace(lw *lazyWorkspace, newManifest *lazyfs.Manifest, resolve func(edit lazyfs.Edit) mountd.Resolution) (mountd.ControlReply, error) {
	return mountcmd.RebaseLazyWorkspace(r.asApp(), r.mountDeps(), lw, newManifest, resolve)
}
func (r Runner) switchLazyWorkspaceWithDiff(ctx context.Context, lw *lazyWorkspace, ws WorkspaceConfig, newManifest *lazyfs.Manifest, diff map[string]*lazyfs.BaseEntry, opts lazySwitchOptions) error {
	return mountcmd.SwitchLazyWorkspaceWithDiff(r.asApp(), r.mountDeps(), ctx, lw, ws, newManifest, diff, opts)
}
func (r Runner) switchLazyWorkspace(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, lw *lazyWorkspace, newManifest *lazyfs.Manifest, snapshot BaseSnapshot) error {
	return mountcmd.SwitchLazyWorkspace(r.asApp(), r.mountDeps(), ctx, conn, cfg, ws, lw, newManifest, snapshot)
}
func (r Runner) lazyFileEditsDiff(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, lw *lazyWorkspace, newManifest *lazyfs.Manifest, edits []*corev1.FileEdit) (map[string]*lazyfs.BaseEntry, error) {
	return mountcmd.LazyFileEditsDiff(r.mountDeps(), ctx, conn, cfg, ws, lw, newManifest, edits)
}
func (r Runner) lazyCheckpointEditsDiff(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, lw *lazyWorkspace, newManifest *lazyfs.Manifest, edits []checkpointEdit) (map[string]*lazyfs.BaseEntry, error) {
	converted := make([]mountcmd.CheckpointEdit, len(edits))
	for i, e := range edits {
		converted[i] = mountcmd.CheckpointEdit{Op: e.Op, Path: e.Path, ContentHash: e.ContentHash, Mode: e.Mode}
	}
	return mountcmd.LazyCheckpointEditsDiff(r.mountDeps(), ctx, conn, cfg, ws, lw, newManifest, converted)
}
func (r Runner) lazyCrossBaseCheckpointDiff(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, oldManifest, newManifest *lazyfs.Manifest, edits []checkpointEdit) (map[string]*lazyfs.BaseEntry, error) {
	converted := make([]mountcmd.CheckpointEdit, len(edits))
	for i, e := range edits {
		converted[i] = mountcmd.CheckpointEdit{Op: e.Op, Path: e.Path, ContentHash: e.ContentHash, Mode: e.Mode}
	}
	return mountcmd.LazyCrossBaseCheckpointDiff(r.mountDeps(), ctx, conn, cfg, ws, oldManifest, newManifest, converted)
}
func (r Runner) runInitLazyWithChangeset(ctx context.Context, opts commandOptions, sliceArg, dirArg string, readOnly *bool, prefetch, redirects []string, backend *string, lazyTree *bool, changeset string) error {
	return mountcmd.RunInitLazyWithChangeset(r.asApp(), r.mountDeps(), ctx, opts, sliceArg, dirArg, readOnly, prefetch, redirects, backend, lazyTree, changeset)
}
func (r Runner) runMount(ctx context.Context, opts commandOptions, sliceArg, dirArg, workspaceID string, foreground, debug bool, readOnly *bool, prefetch []string, agentConversationID string) error {
	return mountcmd.RunMount(r.asApp(), r.mountDeps(), ctx, opts, sliceArg, dirArg, workspaceID, foreground, debug, readOnly, prefetch, agentConversationID)
}
func (r Runner) runMountWithOptions(ctx context.Context, opts commandOptions, cfg mountRunOptions) error {
	return mountcmd.RunMountWithOptions(r.asApp(), r.mountDeps(), ctx, opts, cfg)
}
func (r Runner) runMountRestore(ctx context.Context, opts commandOptions, args []string, all bool) error {
	return mountcmd.RunRestore(r.asApp(), r.mountDeps(), ctx, opts, args, all)
}
func (r Runner) createMountRecord(serverAddr, dir, conversationID string, checkout *receivedCheckout) (mountd.Record, bool, error) {
	return mountcmd.CreateMountRecord(r.asApp(), r.mountDeps(), serverAddr, dir, conversationID, &mountcmd.CheckoutListing{
		Slice:    checkout.slice,
		CommitID: checkout.commitID,
		Entries:  checkout.entries,
	})
}
func (r Runner) attachViaSupervisor(rec mountd.Record) error {
	return mountcmd.AttachViaSupervisor(r.asApp(), r.mountDeps(), rec)
}
func (r Runner) newUserConfigCache() *userConfigCache {
	return mountcmd.NewUserConfigCache(r.asApp())
}

func checkMountDir(dir string) error   { return mountcmd.CheckMountDir(dir) }
func prepareMountDir(dir string) error { return mountcmd.PrepareMountDir(dir) }
func manifestSnapshot(manifest *lazyfs.Manifest) BaseSnapshot {
	return mountcmd.ManifestSnapshot(manifest)
}
func snapshotDigest(base BaseSnapshot) string { return mountcmd.SnapshotDigest(base) }
func humanBytes(n int64) string               { return mountcmd.HumanBytes(n) }
func parseMountFlagRedirects(raw []string) ([]mountd.Redirect, error) {
	return mountcmd.ParseFlagRedirects(raw)
}
func mergeMountRedirects(rec mountd.Record, requested []mountd.Redirect) ([]mountd.Redirect, []mountd.Redirect, bool, error) {
	return mountcmd.MergeRedirects(rec, requested)
}
func baseFilesFromControlReply(reply mountd.ControlReply) map[string]BaseSnapshotFile {
	return mountcmd.BaseFilesFromControlReply(reply)
}
func isMounted(path string) bool     { return mountcmd.IsMounted(path) }
func forceUnmount(path string) error { return mountcmd.ForceUnmount(path) }
func writeManifest(path string, entries []lazyfs.BaseEntry) error {
	return mountcmd.WriteManifest(path, entries)
}
func readManifest(path, commitID string) (*lazyfs.Manifest, error) {
	return mountd.ReadManifest(path, commitID)
}
func manifestEntries(listing []*corev1.TreeEntry) []lazyfs.BaseEntry {
	return mountd.ManifestEntries(listing)
}
func manifestFileCount(m *lazyfs.Manifest) int { return mountd.ManifestFileCount(m) }
func editFingerprint(edit lazyfs.Edit) string  { return mountd.EditFingerprint(edit) }
func newMountID() (string, error)              { return mountd.NewID() }
func isValidMountID(id string) bool            { return mountd.IsValidID(id) }
func lazyWorkspaceID(root string) string       { return mountd.LazyWorkspaceID(root) }
func preloadLazyManifestEditDirs(ctx context.Context, oldManifest, newManifest *lazyfs.Manifest, edits []lazyfs.Edit, reportedEdits []*corev1.FileEdit) error {
	return mountcmd.PreloadLazyManifestEditDirs(ctx, oldManifest, newManifest, edits, reportedEdits)
}

var listingRetryBackoff = mountcmd.ListingRetryBackoff

func setMountTestHooks(isMountedFn func(string) bool, forceUnmountFn func(string) error) func() {
	prevMounted := mountcmd.IsMounted
	prevForce := mountcmd.ForceUnmount
	if isMountedFn != nil {
		mountcmd.IsMounted = isMountedFn
	}
	if forceUnmountFn != nil {
		mountcmd.ForceUnmount = forceUnmountFn
	}
	return func() {
		mountcmd.IsMounted = prevMounted
		mountcmd.ForceUnmount = prevForce
	}
}

var _ = fmt.Sprintf
