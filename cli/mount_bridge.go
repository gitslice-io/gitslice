package cli

import (
	"context"
	"net"

	mountcmd "gitslice.io/gitslice/cli/internal/cmd/mount"
	workspacecmd "gitslice.io/gitslice/cli/internal/cmd/workspace"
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
				Slice:    co.Slice,
				CommitID: co.CommitID,
				Entries:  co.Entries,
			}, nil
		},
		ReceiveCheckoutHeaderAt: func(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string) (*mountcmd.CheckoutListing, error) {
			co, err := receiveCheckoutHeaderAt(ctx, conn, ref, commitID)
			if err != nil {
				return nil, err
			}
			return &mountcmd.CheckoutListing{
				Slice:    co.Slice,
				CommitID: co.CommitID,
				Entries:  co.Entries,
			}, nil
		},
		ResolveInitChangesetTarget: func(ctx context.Context, cfg UserConfig, conn *grpc.ClientConn, sliceArg, changesetArg string) (*mountcmd.InitChangesetTarget, *corev1.SliceRef, error) {
			target, ref, err := workspacecmd.ResolveInitChangesetTarget(r.asApp(), r.workspaceDeps(), ctx, cfg, conn, sliceArg, changesetArg)
			if err != nil {
				return nil, nil, err
			}
			if target == nil {
				return nil, ref, nil
			}
			return &mountcmd.InitChangesetTarget{
				Changeset:    target.Changeset,
				Stack:        target.Stack,
				BaseCommitID: target.BaseCommitID,
			}, ref, nil
		},
		ResolveStackAncestorEdits: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, baseCommitID string, stack *corev1.ChangesetStack, targetChangesetID string) ([]*corev1.FileEdit, error) {
			return r.resolveStackAncestorEdits(ctx, conn, cfg, baseCommitID, stack, targetChangesetID)
		},
		DiscoverAgentMetadata: func(mountPath, gsDir string, includedPaths []string) mountcmd.AgentMetadata {
			var meta mountcmd.AgentMetadata
			meta.AgentGuides = workspacecmd.DiscoverWorkspaceAgentGuidesAt(mountPath, includedPaths)
			for _, g := range workspacecmd.ListLocalAncestorAgentGuides(gsDir) {
				meta.AncestorAgentGuides = append(meta.AncestorAgentGuides, mountcmd.AncestorAgentGuide{
					LocalPath:  g.LocalPath,
					SourcePath: g.SourcePath,
				})
			}
			meta.AgentConfigs = workspacecmd.DiscoverWorkspaceAgentConfigsAt(mountPath, includedPaths)
			return meta
		},
		ComputeReportedEdits: func(ctx context.Context, lw *mountcmd.LazyWorkspace, ws WorkspaceConfig, snap *mountcmd.LazyEditsSnapshot) (map[string]bool, error) {
			reported, err := reportedEditsFromSnapshot(ctx, lw, ws, snap)
			if err != nil {
				return nil, err
			}
			pathsMap := make(map[string]bool, len(reported.Edits))
			for _, edit := range reported.Edits {
				pathsMap[edit.Path] = true
			}
			return pathsMap, nil
		},
	}
}

func reportedEditsFromSnapshot(ctx context.Context, lw *lazyWorkspace, ws WorkspaceConfig, snap *lazyEditsSnapshot) (*workspaceEdits, error) {
	if snap.Reported != nil {
		if existing, ok := snap.Reported.(*workspaceEdits); ok && existing != nil {
			return existing, nil
		}
	}
	source := overlayEditSource{
		FS:           cachedLayerView{Inner: lw.LayerView(), Snap: snap},
		WS:           ws,
		MountRoot:    lw.Root,
		UseLayerBase: true,
	}
	found, err := source.Edits(ctx, BaseSnapshot{CommitID: lw.BaseCommit()}, 0)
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
		FS:            cachedLayerView{Inner: lw.LayerView(), Snap: snap},
		WS:            ws,
		MountRoot:     lw.Root,
		UseLayerBase:  true,
		AncestorEdits: ancestorEdits,
	}
	return source.Edits(ctx, BaseSnapshot{CommitID: lw.BaseCommit()}, 0)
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
func (r Runner) runInitLazyWithChangeset(ctx context.Context, opts commandOptions, sliceArg, dirArg string, readOnly *bool, prefetch, redirects []string, backend *string, changeset string) error {
	return mountcmd.RunInitLazyWithChangeset(r.asApp(), r.mountDeps(), ctx, opts, sliceArg, dirArg, readOnly, prefetch, redirects, backend, changeset)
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
		Slice:    checkout.Slice,
		CommitID: checkout.CommitID,
		Entries:  checkout.Entries,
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

func (r Runner) lazyRemote() (UserConfig, *grpc.ClientConn, error) {
	cfg, err := r.readUserConfig()
	if err != nil {
		return cfg, nil, err
	}
	conn, err := r.dialServerLazy(context.Background(), cfg.ServerAddr)
	return cfg, conn, err
}
