package cli

import (
	"context"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/cmd/changeset"
	hookscmd "gitslice.io/gitslice/cli/internal/cmd/hooks"
	stackcmd "gitslice.io/gitslice/cli/internal/cmd/stack"
	workspacecmd "gitslice.io/gitslice/cli/internal/cmd/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

var readStackBaseSnapshot = func(r Runner) (BaseSnapshot, error) {
	return r.readBaseSnapshot()
}

func (r Runner) stackDeps() stackcmd.Deps {
	return stackcmd.Deps{
		WorktreeHost:                r.worktreeHost,
		AuthContext:                 authContext,
		ObjectCache:                 r.objectCache,
		LoadLocalState:              r.loadLocalState,
		WorkspaceRoot:               r.workspaceRoot,
		ReadWorkspaceState:          r.readWorkspaceState,
		WriteWorkspaceState:         r.writeWorkspaceState,
		WriteWorkspaceConfig:        r.writeWorkspaceConfig,
		ReadBaseSnapshot:            r.readBaseSnapshot,
		ReadStackBaseSnapshot:       func() (BaseSnapshot, error) { return readStackBaseSnapshot(r) },
		WriteBaseSnapshot:           r.writeBaseSnapshot,
		ReadWorkspaceConflictState:  r.readWorkspaceConflictState,
		WriteWorkspaceConflictState: r.writeWorkspaceConflictState,
		ClearWorkspaceConflictState: r.clearWorkspaceConflictState,
		CommitWorkspaceBase: func(ws WorkspaceConfig, state WorkspaceState, snapshot BaseSnapshot, conflicts *WorkspaceConflictState) error {
			return (&WorkspaceMetadataStore{r: r}).CommitBase(ws, state, snapshot, conflicts)
		},
		CurrentLazyWorkspace: func() (*stackcmd.LazyHandle, error) {
			lw, err := r.currentLazyWorkspace()
			if err != nil || lw == nil {
				return nil, err
			}
			return &stackcmd.LazyHandle{BaseCommit: lw.BaseCommit(), Raw: lw}, nil
		},
		FetchEditsSnapshotAllowOffline: func(h *stackcmd.LazyHandle) (*stackcmd.LazyEditsSnapshot, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			snap, err := lw.FetchEditsSnapshotAllowOffline()
			if err != nil {
				return nil, err
			}
			return &stackcmd.LazyEditsSnapshot{LiveMount: snap.LiveMount, Raw: snap}, nil
		},
		FetchEditsSnapshot: func(h *stackcmd.LazyHandle) (*stackcmd.LazyEditsSnapshot, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			snap, err := lw.FetchEditsSnapshot()
			if err != nil {
				return nil, err
			}
			return &stackcmd.LazyEditsSnapshot{LiveMount: snap.LiveMount, Raw: snap}, nil
		},
		ReportedEditsAgainstAncestors: func(ctx context.Context, h *stackcmd.LazyHandle, ws WorkspaceConfig, snap *stackcmd.LazyEditsSnapshot, ancestorEdits []*corev1.FileEdit) (worktree.Edits, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			rawSnap, _ := snap.Raw.(*lazyEditsSnapshot)
			return reportedEditsAgainstAncestorsFromSnapshot(ctx, lw, ws, rawSnap, ancestorEdits)
		},
		LazyFileEditsDiff: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, h *stackcmd.LazyHandle, newManifest *lazyfs.Manifest, edits []*corev1.FileEdit) (map[string]*lazyfs.BaseEntry, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			return r.lazyFileEditsDiff(ctx, conn, cfg, ws, lw, newManifest, edits)
		},
		SwitchLazyWorkspaceWithDiff: func(ctx context.Context, h *stackcmd.LazyHandle, ws WorkspaceConfig, newManifest *lazyfs.Manifest, diff map[string]*lazyfs.BaseEntry, opts stackcmd.LazySwitchOptions) error {
			lw, _ := h.Raw.(*lazyWorkspace)
			var rawSnap *lazyEditsSnapshot
			if opts.EditsSnap != nil {
				rawSnap, _ = opts.EditsSnap.Raw.(*lazyEditsSnapshot)
			}
			return r.switchLazyWorkspaceWithDiff(ctx, lw, ws, newManifest, diff, lazySwitchOptions{EditsSnap: rawSnap})
		},
		SwitchLazyWorkspace: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, h *stackcmd.LazyHandle, newManifest *lazyfs.Manifest, snapshot BaseSnapshot) error {
			lw, _ := h.Raw.(*lazyWorkspace)
			return r.switchLazyWorkspace(ctx, conn, cfg, ws, lw, newManifest, snapshot)
		},
		CurrentPatchsetChecks: func(ctx context.Context, conn *grpc.ClientConn, changesetID, patchsetID string) []stackcmd.CheckOutput {
			checks := changeset.CurrentPatchsetChecks(ctx, conn, changesetID, patchsetID)
			out := make([]stackcmd.CheckOutput, len(checks))
			for i, c := range checks {
				out[i] = stackcmd.CheckOutput{
					Name:   c.Name,
					Status: c.Status,
					RunID:  c.RunID,
					Daemon: c.Daemon,
				}
			}
			return out
		},
	}
}

func (r Runner) workspaceLazyHandle(lw *lazyWorkspace) *workspacecmd.LazyHandle {
	if lw == nil {
		return nil
	}
	return &workspacecmd.LazyHandle{
		ID:         lw.ID,
		Root:       lw.Root,
		Rec:        lw.Rec,
		BaseCommit: lw.BaseCommit(),
		Manifest:   lw.Manifest,
		Raw:        lw,
	}
}

func (r Runner) workspaceDeps() workspacecmd.Deps {
	return workspacecmd.Deps{
		WithDir: func(dir string) (clibase.App, workspacecmd.Deps) {
			sub := r
			sub.Dir = dir
			return sub.asApp(), sub.workspaceDeps()
		},
		WorktreeHost:         r.worktreeHost,
		AuthContext:          authContext,
		DialServerLazy:       r.dialServerLazy,
		ObjectCache:          r.objectCache,
		ResolveSliceRefInput: r.resolveSliceRefInput,
		CommitWorkspaceBase: func(ws WorkspaceConfig, state WorkspaceState, snapshot BaseSnapshot, conflicts *WorkspaceConflictState) error {
			return (&WorkspaceMetadataStore{r: r}).CommitBase(ws, state, snapshot, conflicts)
		},
		CommitWorkspaceMetadata: func(ws WorkspaceConfig, state WorkspaceState, conflicts *WorkspaceConflictState) error {
			commitID := firstNonEmpty(state.BaseCommitID, ws.BaseCommitID)
			if commitID != "" {
				ws.BaseCommitID = commitID
				state.BaseCommitID = commitID
			}
			if err := r.writeWorkspaceConfig(ws); err != nil {
				return err
			}
			if err := r.writeWorkspaceState(state); err != nil {
				return err
			}
			if conflicts != nil {
				if len(conflicts.Conflicts) > 0 {
					if err := r.writeWorkspaceConflictState(*conflicts); err != nil {
						return err
					}
				} else if err := r.clearWorkspaceConflictState(); err != nil {
					return err
				}
			}
			return nil
		},
		ReadWorkspaceConflictState: r.readWorkspaceConflictState,
		MaterializeWorkspaceSnapshot: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, snapshot BaseSnapshot) error {
			return stackcmd.MaterializeWorkspaceSnapshot(r.asApp(), r.stackDeps(), ctx, conn, cfg, ws, snapshot)
		},
		MaterializeSnapshotDeltaAt: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, root string, fromSnapshot, toSnapshot BaseSnapshot, onlyPaths map[string]bool) error {
			return stackcmd.MaterializeSnapshotDeltaAt(r.asApp(), r.stackDeps(), ctx, conn, cfg, ws, root, fromSnapshot, toSnapshot, onlyPaths)
		},
		CollectPathOverlapWarnings: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, sliceRef *corev1.SliceRef, targetPaths, excludeChangesetIDs []string) []workspacecmd.OverlapWarningOutput {
			warnings := r.collectPathOverlapWarnings(ctx, conn, cfg, sliceRef, targetPaths, excludeChangesetIDs)
			out := make([]workspacecmd.OverlapWarningOutput, len(warnings))
			for i, w := range warnings {
				out[i] = workspacecmd.OverlapWarningOutput{
					Kind:         w.Kind,
					ID:           w.ID,
					Owner:        w.Owner,
					Pattern:      w.Pattern,
					Message:      w.Message,
					ExpiresAt:    w.ExpiresAt,
					MatchedPaths: w.MatchedPaths,
					Summary:      w.Summary,
				}
			}
			return out
		},
		RunInitLazyWithChangeset: r.runInitLazyWithChangeset,
		TrustWorkspaceHooks: func(ctx context.Context, dir string) ([]string, error) {
			sub := r
			sub.Dir = dir
			return hookscmd.TrustWorkspaceBaseHooks(sub.asApp(), sub.hooksDeps(), ctx, dir)
		},
		TrustedHookPaths: func(ctx context.Context, dir string) (map[string]bool, error) {
			sub := r
			sub.Dir = dir
			return hookscmd.TrustedWorkspaceBaseHookPaths(sub.asApp(), sub.hooksDeps(), ctx, dir)
		},
		CurrentLazyWorkspace: func() (*workspacecmd.LazyHandle, error) {
			lw, err := r.currentLazyWorkspace()
			if err != nil || lw == nil {
				return nil, err
			}
			return r.workspaceLazyHandle(lw), nil
		},
		LazyWorkspaceAt:      r.lazyWorkspaceAt,
		MountRecords:         r.mountRecords,
		UnmountLazyWorkspace: r.unmountLazyWorkspace,
		IsMounted:            isMounted,
		CallMountDaemon:      r.callMountDaemon,
		MountStateDir:        r.mountStateDir,
		MountGsDir:           r.mountGsDir,
		MountManifestPath:    r.mountManifestPath,
		LoadMountManifest:    r.loadMountManifest,
		FetchEditsSnapshot: func(h *workspacecmd.LazyHandle) (*workspacecmd.LazyEditsSnapshot, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			snap, err := lw.FetchEditsSnapshot()
			if err != nil {
				return nil, err
			}
			return &workspacecmd.LazyEditsSnapshot{
				Raw:        snap.Raw,
				BaseCommit: snap.BaseCommit,
				BaseFiles:  snap.BaseFiles,
				BaseDigest: snap.BaseDigest,
				LiveMount:  snap.LiveMount,
				Reported:   snap.Reported,
				RawSnap:    snap,
			}, nil
		},
		SetLazyEditsCache: func(h *workspacecmd.LazyHandle, snap *workspacecmd.LazyEditsSnapshot) {
			lw, _ := h.Raw.(*lazyWorkspace)
			if lw == nil {
				return
			}
			if snap == nil {
				lw.EditsCache = nil
				return
			}
			if rawSnap, ok := snap.RawSnap.(*lazyEditsSnapshot); ok && rawSnap != nil {
				lw.EditsCache = rawSnap
				return
			}
			lw.EditsCache = &lazyEditsSnapshot{
				Raw:        snap.Raw,
				BaseCommit: snap.BaseCommit,
				BaseFiles:  snap.BaseFiles,
				BaseDigest: snap.BaseDigest,
				LiveMount:  snap.LiveMount,
				Reported:   snap.Reported,
			}
		},
		ReportedEditsFromSnapshot: func(ctx context.Context, h *workspacecmd.LazyHandle, ws WorkspaceConfig, snap *workspacecmd.LazyEditsSnapshot) (*worktree.Edits, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			var rawSnap *lazyEditsSnapshot
			if snap != nil {
				if existing, ok := snap.RawSnap.(*lazyEditsSnapshot); ok && existing != nil {
					rawSnap = existing
				} else {
					rawSnap = &lazyEditsSnapshot{
						Raw:        snap.Raw,
						BaseCommit: snap.BaseCommit,
						BaseFiles:  snap.BaseFiles,
						BaseDigest: snap.BaseDigest,
						LiveMount:  snap.LiveMount,
						Reported:   snap.Reported,
					}
				}
			}
			rep, err := reportedEditsFromSnapshot(ctx, lw, ws, rawSnap)
			if err == nil && snap != nil && rawSnap != nil {
				snap.Reported = rawSnap.Reported
			}
			return rep, err
		},
		LazyBaseManifest: func(h *workspacecmd.LazyHandle) (*lazyfs.Manifest, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			return lw.BaseManifest()
		},
		LazyListingAt: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, h *workspacecmd.LazyHandle, commitID string) (*lazyfs.Manifest, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			return r.lazyListingAt(ctx, conn, cfg, lw, commitID)
		},
		RebaseLazyWorkspace: func(h *workspacecmd.LazyHandle, newManifest *lazyfs.Manifest, resolve func(edit lazyfs.Edit) mountd.Resolution) (mountd.ControlReply, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			return r.rebaseLazyWorkspace(lw, newManifest, resolve)
		},
		SwitchLazyWorkspace: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, h *workspacecmd.LazyHandle, newManifest *lazyfs.Manifest, snapshot BaseSnapshot) error {
			lw, _ := h.Raw.(*lazyWorkspace)
			return r.switchLazyWorkspace(ctx, conn, cfg, ws, lw, newManifest, snapshot)
		},
		LazyFileEditsDiff: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, h *workspacecmd.LazyHandle, newManifest *lazyfs.Manifest, edits []*corev1.FileEdit) (map[string]*lazyfs.BaseEntry, error) {
			lw, _ := h.Raw.(*lazyWorkspace)
			return r.lazyFileEditsDiff(ctx, conn, cfg, ws, lw, newManifest, edits)
		},
		SwitchLazyWorkspaceWithDiff: func(ctx context.Context, h *workspacecmd.LazyHandle, ws WorkspaceConfig, newManifest *lazyfs.Manifest, diff map[string]*lazyfs.BaseEntry) error {
			lw, _ := h.Raw.(*lazyWorkspace)
			return r.switchLazyWorkspaceWithDiff(ctx, lw, ws, newManifest, diff, lazySwitchOptions{})
		},
	}
}
