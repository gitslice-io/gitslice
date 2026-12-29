package cli

import (
	"context"
	"io"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/cmd/changeset"
	"gitslice.io/gitslice/cli/internal/cmd/history"
	stackcmd "gitslice.io/gitslice/cli/internal/cmd/stack"
	"gitslice.io/gitslice/cli/internal/cmd/workflow"
	workspacecmd "gitslice.io/gitslice/cli/internal/cmd/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type changesetLazyAdapter struct {
	r  Runner
	lw *lazyWorkspace
}

func (a changesetLazyAdapter) WorkspaceID() string { return a.lw.ID }
func (a changesetLazyAdapter) BaseCommit() string  { return a.lw.BaseCommit() }
func (a changesetLazyAdapter) BaseManifest() (*lazyfs.Manifest, error) {
	return a.lw.BaseManifest()
}
func (a changesetLazyAdapter) ListingAt(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, commitID string) (*lazyfs.Manifest, error) {
	return a.r.lazyListingAt(ctx, conn, cfg, a.lw, commitID)
}
func (a changesetLazyAdapter) Rebase(newManifest *lazyfs.Manifest, resolve func(edit lazyfs.Edit) mountd.Resolution) (mountd.ControlReply, error) {
	return a.r.rebaseLazyWorkspace(a.lw, newManifest, resolve)
}
func (a changesetLazyAdapter) ManifestPath(commitID string) string {
	return a.r.mountManifestPath(a.lw.ID, commitID)
}
func (a changesetLazyAdapter) ApplyCrossWorkspaceEdits(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, combinedEdits []*corev1.FileEdit) error {
	editsSnap, err := a.lw.FetchEditsSnapshotAllowOffline()
	if err != nil || !editsSnap.LiveMount {
		return err
	}
	diff, err := a.r.lazyFileEditsDiff(ctx, conn, cfg, ws, a.lw, nil, combinedEdits)
	if err != nil {
		return err
	}
	return a.r.switchLazyWorkspaceWithDiff(ctx, a.lw, ws, nil, diff, lazySwitchOptions{EditsSnap: editsSnap})
}

func (r Runner) workspaceRequiredChecksForChangeset(ctx context.Context, cs *corev1.Changeset) map[string]bool {
	out := map[string]bool{}
	ps := changeset.CurrentPatchset(cs)
	if ps == nil || len(ps.GetChangedPaths()) == 0 {
		return out
	}
	root, err := r.workspaceRoot()
	if err != nil {
		return out
	}
	ws, err := r.readWorkspaceConfig()
	if err != nil {
		return out
	}
	included := append([]string(nil), ws.IncludedPaths...)
	if len(included) == 0 {
		included = []string{"/"}
	}
	runnable, _ := workflow.ResolveLocalBashChecks(ctx, workflow.WorkspaceDiskTreeReader{Root: root, IncludedPaths: included}, ps.GetChangedPaths())
	accountPrefix := strings.TrimSpace(ws.Account)
	for _, spec := range runnable {
		if !spec.Exec.Required {
			continue
		}
		for _, key := range spec.CheckKeys {
			name := strings.TrimSpace(key)
			if name == "" {
				continue
			}
			out[name] = true
			if accountPrefix != "" && strings.HasPrefix(name, accountPrefix+"/") {
				out[strings.TrimPrefix(name, accountPrefix+"/")] = true
			}
		}
	}
	return out
}

func (r Runner) changesetDeps() changeset.Deps {
	return changeset.Deps{
		AuthContext:                 authContext,
		ObjectCache:                 r.objectCache,
		WorktreeHost:                r.worktreeHost,
		ExcludePatterns:             r.excludePatterns,
		WaitAllChecks:               r.waitAllChecks,
		ChangesetWait:               r.changesetWait,
		WorkspaceRoot:               r.workspaceRoot,
		LoadLocalState:              r.loadLocalState,
		ReadWorkspaceState:          r.readWorkspaceState,
		WriteWorkspaceState:         r.writeWorkspaceState,
		ReadBaseSnapshot:            r.readBaseSnapshot,
		WriteBaseSnapshot:           r.writeBaseSnapshot,
		CommitWorkspaceBase:         r.commitWorkspaceBase,
		ReadWorkspaceConflictState:  r.readWorkspaceConflictState,
		WriteWorkspaceConflictState: r.writeWorkspaceConflictState,
		ClearWorkspaceConflictState: r.clearWorkspaceConflictState,
		ResolveChangesetTarget: func(requestedID string) (changeset.Target, error) {
			t, err := r.resolveChangesetTarget(requestedID)
			if err != nil {
				return changeset.Target{}, err
			}
			return changeset.Target{
				Config:                t.Config,
				Workspace:             t.Workspace,
				State:                 t.State,
				HasWorkspace:          t.HasWorkspace,
				ChangesetID:           t.ChangesetID,
				UsingWorkspaceCurrent: t.UsingWorkspaceCurrent,
			}, nil
		},
		WithChangesetSession: func(ctx context.Context, requestedID string, fn func(s clibase.Session, target changeset.Target) error) error {
			return r.withChangesetSession(ctx, requestedID, func(s *Session, t ChangesetTarget) error {
				return fn(s, changeset.Target{
					Config:                t.Config,
					Workspace:             t.Workspace,
					State:                 t.State,
					HasWorkspace:          t.HasWorkspace,
					ChangesetID:           t.ChangesetID,
					UsingWorkspaceCurrent: t.UsingWorkspaceCurrent,
				})
			})
		},
		WithSliceSessionOpts: func(ctx context.Context, rawSlice string, opts changeset.SliceResolveOptions, fn func(s clibase.Session, ref *corev1.SliceRef) error) error {
			return r.withSliceSessionOpts(ctx, rawSlice, SliceResolveOptions{
				FallbackToWorkspace: opts.FallbackToWorkspace,
				MissingCode:         opts.MissingCode,
				MissingMessage:      opts.MissingMessage,
				MissingHint:         opts.MissingHint,
			}, func(s *Session, ref *corev1.SliceRef) error {
				return fn(s, ref)
			})
		},
		CurrentLazyWorkspace: func() (changeset.LazyWorkspace, error) {
			lw, err := r.currentLazyWorkspace()
			if err != nil || lw == nil {
				return nil, err
			}
			return changesetLazyAdapter{r: r, lw: lw}, nil
		},
		LoadBaseSnapshotForHooks: r.loadWorkspaceBaseSnapshotForHooks,
		RunWorkspaceHooks:        r.runWorkspaceHooks,
		CollectPathOverlapWarnings: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, sliceRef *corev1.SliceRef, targetPaths, excludeChangesetIDs []string) []changeset.OverlapWarningOutput {
			warnings := r.collectPathOverlapWarnings(ctx, conn, cfg, sliceRef, targetPaths, excludeChangesetIDs)
			out := make([]changeset.OverlapWarningOutput, len(warnings))
			for i, w := range warnings {
				out[i] = changeset.OverlapWarningOutput{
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
		CaptureLocalAttestations: func(ctx context.Context, opts clibase.Options, ws WorkspaceConfig, changedPaths []string) ([]*corev1.LocalCheckAttestation, error) {
			return workflow.CaptureLocalAttestations(r.asApp(), ctx, opts, ws, changedPaths)
		},
		ResolveLocalAttestations: func(ctx context.Context, opts clibase.Options, ws WorkspaceConfig, cacheBaseCommitID string, cacheEdits, patchsetEdits []*corev1.FileEdit, runLocalCI, noLocalCI bool) ([]*corev1.LocalCheckAttestation, error) {
			return workflow.ResolveLocalAttestations(r.asApp(), ctx, opts, ws, cacheBaseCommitID, cacheEdits, patchsetEdits, runLocalCI, noLocalCI)
		},
		ReportFailingChecks: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, opts clibase.Options, res *corev1.SubmitStackResponse) {
			workflow.ReportFailingChecks(r.asApp(), r.workflowDeps(), ctx, conn, cfg, opts, res)
		},
		ReportSingleFailingCheck: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, opts clibase.Options, changesetID, blockedReason string) {
			workflow.ReportSingleFailingCheck(r.asApp(), r.workflowDeps(), ctx, conn, cfg, opts, changesetID, blockedReason)
		},
		NewCheckDaemonWatch: func(out io.Writer) changeset.CheckDaemonWatcher {
			return workflow.NewCheckDaemonWatch(out, authContext)
		},
		StartChangesetPushWakeup: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, changesetID string) (<-chan struct{}, func()) {
			return workflow.StartChangesetPushWakeup(r.asApp(), r.workflowDeps(), ctx, conn, cfg, changesetID)
		},
		PrintCheckVerdictLogTail: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, verdict *corev1.CheckVerdict) {
			workflow.PrintCheckVerdictLogTail(r.asApp(), r.workflowDeps(), ctx, conn, cfg, verdict)
		},
		WorkspaceRequiredChecksForChangeset: r.workspaceRequiredChecksForChangeset,
		RerunFailedChecks: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, cs *corev1.Changeset) (changeset.RetryFailedResult, error) {
			callCtx := authContext(ctx, cfg)
			res, err := workflow.RerunFailedOnChangeset(
				callCtx,
				corev1.NewCheckServiceClient(conn),
				corev1.NewWorkflowServiceClient(conn),
				cs,
			)
			if err != nil {
				return changeset.RetryFailedResult{}, err
			}
			out := changeset.RetryFailedResult{
				Runs:    make([]changeset.RerunRunSummary, 0, len(res.Runs)),
				Skipped: make([]changeset.SkippedRerunSummary, 0, len(res.Skipped)),
			}
			for _, run := range res.Runs {
				status := strings.TrimSpace(run.GetPhase())
				if strings.EqualFold(status, "completed") && strings.TrimSpace(run.GetConclusion()) != "" {
					status = strings.TrimSpace(run.GetConclusion())
				}
				out.Runs = append(out.Runs, changeset.RerunRunSummary{
					WorkflowID: run.GetWorkflowId(),
					RunID:      run.GetId(),
					Status:     status,
					Attempt:    run.GetAttempt(),
				})
			}
			for _, sk := range res.Skipped {
				out.Skipped = append(out.Skipped, changeset.SkippedRerunSummary{
					Name:  sk.Name,
					RunID: sk.RunID,
					Error: sk.Error,
				})
			}
			return out, nil
		},
		FilterDiffPaths:           history.FilterDiffPaths,
		FilterUnifiedDiffByPaths:  history.FilterUnifiedDiffByPaths,
		PrintPathListColor:        history.PrintPathListColor,
		PrintUnifiedDiffStatColor: history.PrintUnifiedDiffStatColor,
		CompactUnifiedDiff:        history.CompactUnifiedDiff,
		MaterializeWorkspaceSnapshot: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, snapshot BaseSnapshot) error {
			return stackcmd.MaterializeWorkspaceSnapshot(r.asApp(), r.stackDeps(), ctx, conn, cfg, ws, snapshot)
		},
		MaterializeSnapshotDeltaAt: func(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, root string, currentBase, targetSnapshot BaseSnapshot, pathsToMaterialize map[string]bool) error {
			return stackcmd.MaterializeSnapshotDeltaAt(r.asApp(), r.stackDeps(), ctx, conn, cfg, ws, root, currentBase, targetSnapshot, pathsToMaterialize)
		},
		RunWorkspaceSync: func(ctx context.Context, opts clibase.Options, mergeStrategy string) error {
			return workspacecmd.RunSync(r.asApp(), r.workspaceDeps(), ctx, opts, mergeStrategy)
		},
		PrepareModifySync: r.prepareModifySync,
	}
}

func (r Runner) prepareModifySync(
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg UserConfig,
	ws WorkspaceConfig,
	state WorkspaceState,
	oldBaseCommitID, newBaseCommitID string,
	excludePatterns []string,
	landedAncestorEdits []*corev1.FileEdit,
) (changeset.ModifySyncPrepared, error) {
	root, err := r.workspaceRoot()
	if err != nil {
		return changeset.ModifySyncPrepared{}, err
	}
	wDeps := r.workspaceDeps()
	lazy, err := r.currentLazyWorkspace()
	if err != nil {
		return changeset.ModifySyncPrepared{}, err
	}
	var (
		metaStore *WorkspaceMetadataStore
		base      BaseSnapshot
		driver    workspacecmd.SyncDriver
	)
	if lazy != nil {
		if oldBaseCommitID == lazy.BaseCommit() {
			oldManifest, merr := lazy.BaseManifest()
			if merr != nil {
				return changeset.ModifySyncPrepared{}, merr
			}
			base = manifestSnapshot(oldManifest)
		} else {
			base, err = r.readBaseSnapshot()
			if err != nil {
				return changeset.ModifySyncPrepared{}, err
			}
		}
		metaStore = &WorkspaceMetadataStore{r: r, Config: ws, State: state, Snapshot: base}
		driver = workspacecmd.NewLazySyncDriver(r.asApp(), wDeps, r.workspaceLazyHandle(lazy))
	} else {
		metaStore, err = r.openWorkspaceMetadataStore()
		if err != nil {
			return changeset.ModifySyncPrepared{}, err
		}
		ws, state, base = metaStore.Config, metaStore.State, metaStore.Snapshot
		driver = workspacecmd.NewEagerSyncDriver(r.asApp(), wDeps, root)
	}
	callCtx := authContext(ctx, cfg)
	repo := corev1.NewRepositoryServiceClient(conn)
	current, err := driver.WorkingFiles(ctx, conn, cfg, ws, base)
	if err != nil {
		return changeset.ModifySyncPrepared{}, err
	}
	planBase := base
	if len(landedAncestorEdits) > 0 {
		clonedFiles := make(map[string]BaseSnapshotFile, len(base.Files))
		for k, v := range base.Files {
			clonedFiles[k] = v
		}
		planBase = BaseSnapshot{CommitID: base.CommitID, Files: clonedFiles}
		if err := worktree.ApplyFileEditsToSnapshot(ws, &planBase, landedAncestorEdits); err != nil {
			return changeset.ModifySyncPrepared{}, err
		}
	}
	cache, err := r.objectCache()
	if err != nil {
		return changeset.ModifySyncPrepared{}, err
	}
	remoteFiles, err := driver.RemoteFiles(ctx, callCtx, conn, cfg, repo, ws, newBaseCommitID)
	if err != nil {
		return changeset.ModifySyncPrepared{}, err
	}
	plan := workspacecmd.BuildSyncPlan(oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles)
	blobClient := corev1.NewBlobServiceClient(conn)
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	if err := workspacecmd.PrefetchSyncPlanBlobs(callCtx, repo, blobClient, sliceRef, cache, oldBaseCommitID, newBaseCommitID, planBase, remoteFiles, plan, driver.IsLazy()); err != nil {
		return changeset.ModifySyncPrepared{}, err
	}
	if err := workspacecmd.ApplySyncMergeStrategy(callCtx, repo, cache, oldBaseCommitID, newBaseCommitID, workspacecmd.DefaultSyncMergeStrategy, planBase, current, remoteFiles, &plan); err != nil {
		return changeset.ModifySyncPrepared{}, err
	}
	remoteSnapshot := BaseSnapshot{CommitID: newBaseCommitID, Files: remoteBaseSnapshotFiles(remoteFiles)}
	conflictRoot := ""
	if !driver.IsLazy() {
		conflictRoot = root
	}
	edits, err := workspacecmd.BuildSyncChangesetEdits(callCtx, repo, blobClient, sliceRef, cache, conflictRoot, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, remoteSnapshot, plan)
	if err != nil {
		return changeset.ModifySyncPrepared{}, err
	}
	if len(excludePatterns) > 0 {
		edits = worktree.FilterExcludedWorkspaceEdits(ws, worktree.Edits{Edits: edits}, excludePatterns).Edits
	}
	return changeset.ModifySyncPrepared{
		Edits:     edits,
		Conflicts: plan.Conflicts,
		Commit: func(commitCtx context.Context, updatedWS WorkspaceConfig, updatedState WorkspaceState, patchsetID string, conflicts []WorkspaceConflict) error {
			cCallCtx := authContext(commitCtx, cfg)
			if err := driver.ApplySyncPlan(commitCtx, cCallCtx, repo, cache, updatedWS, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, plan, false, false); err != nil {
				return err
			}
			conflictUpdate := &WorkspaceConflictState{}
			if len(conflicts) > 0 {
				conflictUpdate = &WorkspaceConflictState{
					OldBaseCommitID: oldBaseCommitID,
					NewBaseCommitID: newBaseCommitID,
					ChangesetID:     updatedState.CurrentChangesetID,
					PatchsetID:      patchsetID,
					Conflicts:       conflicts,
				}
			}
			return metaStore.CommitBase(updatedWS, updatedState, remoteSnapshot, conflictUpdate)
		},
	}, nil
}
