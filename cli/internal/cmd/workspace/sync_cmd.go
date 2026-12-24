package workspace

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// SyncOutput is the structured JSON output for `gs sync` and `gs workspace sync`.
type SyncOutput struct {
	Workspace            string            `json:"workspace"`
	PreviousBaseCommitID string            `json:"previous_base_commit_id"`
	NewBaseCommitID      string            `json:"new_base_commit_id"`
	Status               string            `json:"status"`
	UpdatedPathCount     int               `json:"updated_path_count"`
	UpdatedPaths         []string          `json:"updated_paths"`
	LocalPathCount       int               `json:"local_path_count"`
	LocalPaths           []string          `json:"local_paths"`
	MergedPathCount      int               `json:"merged_path_count"`
	MergedPaths          []string          `json:"merged_paths"`
	ConflictCount        int               `json:"conflict_count"`
	ConflictPaths        []string          `json:"conflict_paths"`
	Conflicts            []wsmeta.Conflict `json:"conflicts,omitempty"`
	MergeStrategy        string            `json:"merge_strategy"`
	ChangesetID          string            `json:"changeset_id,omitempty"`
	PatchsetID           string            `json:"patchset_id,omitempty"`
	PatchsetNumber       int64             `json:"patchset_number,omitempty"`
	RestackedChangesets  []string          `json:"updated_changesets,omitempty"`
	LandedChangesetID    string            `json:"landed_changeset_id,omitempty"`
	LandedStackID        string            `json:"landed_stack_id,omitempty"`
	// BackupDir holds copies of the uncommitted edits a sync merged into,
	// taken before it changed them (a checkout with no changeset).
	BackupDir           string                        `json:"backup_dir,omitempty"`
	RegeneratedPaths    []string                      `json:"regenerated_paths,omitempty"`
	RecheckPaths        []string                      `json:"recheck_paths,omitempty"`
	RecheckChecks       []string                      `json:"recheck_checks,omitempty"`
	OverlapWarnings     []OverlapWarningOutput        `json:"overlap_warnings,omitempty"`
	AncestorAgentGuides []worktree.AncestorAgentGuide `json:"ancestor_agent_guides,omitempty"`
}

// SyncOptions configures `gs sync`.
type SyncOptions struct {
	MergeStrategy string
	NoRegenerate  bool
}

// RunSync syncs the workspace using rawMergeStrategy.
func RunSync(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, rawMergeStrategy string) error {
	return RunSyncWithOptions(app, deps, ctx, opts, SyncOptions{MergeStrategy: rawMergeStrategy})
}

// RunSyncWithOptions syncs the workspace (lazy or eager) to the latest remote base.
func RunSyncWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, syncOpts SyncOptions) error {
	mergeStrategy, err := NormalizeSyncMergeStrategy(syncOpts.MergeStrategy)
	if err != nil {
		return err
	}
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return err
	}
	lazy, err := deps.currentLazyWorkspace()
	if err != nil {
		return err
	}
	if lazy != nil {
		return runLazyWorkspaceSync(app, deps, ctx, opts, cfg, mergeStrategy, syncOpts.NoRegenerate, lazy)
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return err
	}
	state, err := readWorkspaceState(app)
	if err != nil {
		return err
	}
	base, err := readBaseSnapshot(app)
	if err != nil {
		return err
	}
	oldBaseCommitID := clibase.FirstNonEmpty(state.BaseCommitID, base.CommitID, ws.BaseCommitID)
	if oldBaseCommitID == "" {
		return clibase.UserError("invalid_workspace_state", "workspace has no base commit", "Run gs init <slice|account/slice> again.")
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	repo := corev1.NewRepositoryServiceClient(conn)
	ref, err := repo.GetRef(callCtx, &corev1.GetRefRequest{
		RefName: model.DefaultTargetRef,
		Slice:   &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
	})
	if err != nil {
		return err
	}
	newBaseCommitID := ref.CommitId

	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return err
	}
	driver, err := NewSyncDriver(app, deps, root)
	if err != nil {
		return err
	}
	return runWorkspaceSyncWithDriver(app, deps, ctx, callCtx, opts, conn, cfg, repo, ws, state, base, oldBaseCommitID, newBaseCommitID, mergeStrategy, syncOpts.NoRegenerate, root, driver)
}

// BuildSyncChangesetEdits computes the post-sync changeset FileEdits against
// remoteSnapshot from the sync plan in memory (caching merged/conflict outputs
// and uploading required blobs) so UpdateChangeset can run before mutating the
// working tree or mountd base.
func BuildSyncChangesetEdits(
	callCtx context.Context,
	repo corev1.RepositoryServiceClient,
	blobClient corev1.BlobServiceClient,
	sliceRef *corev1.SliceRef,
	cache *clientcache.ObjectCache,
	conflictRoot string,
	oldBaseCommitID, newBaseCommitID string,
	base wsmeta.BaseSnapshot,
	current map[string]worktree.WorkingFile,
	remoteFiles map[string]worktree.RemoteFile,
	remoteSnapshot wsmeta.BaseSnapshot,
	plan worktree.SyncPlan,
) ([]*corev1.FileEdit, error) {
	mergedByPath := make(map[string]worktree.MergedFile, len(plan.MergedFiles))
	for _, f := range plan.MergedFiles {
		mergedByPath[f.Path] = f
	}
	conflictByPath := make(map[string]wsmeta.Conflict, len(plan.Conflicts))
	for _, c := range plan.Conflicts {
		conflictByPath[c.Path] = c
	}
	pathSet := make(map[string]struct{}, len(plan.LocalPaths)+len(plan.MergedFiles)+len(plan.Conflicts))
	for _, p := range plan.LocalPaths {
		pathSet[p] = struct{}{}
	}
	for p := range mergedByPath {
		pathSet[p] = struct{}{}
	}
	for p := range conflictByPath {
		pathSet[p] = struct{}{}
	}
	paths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var edits []*corev1.FileEdit
	uploadFiles := map[string]worktree.WorkingFile{}
	for _, p := range paths {
		var (
			wf     worktree.WorkingFile
			exists bool
		)
		if merged, ok := mergedByPath[p]; ok {
			obj, err := cache.PutBytes(merged.Data)
			if err != nil {
				return nil, err
			}
			mode := worktree.NormalizedSnapshotMode(merged.Mode)
			if wsmeta.IsSymlinkMode(mode) {
				mode = 0o100644
			}
			wf = worktree.WorkingFile{
				BaseSnapshotFile: wsmeta.BaseSnapshotFile{
					Path:        p,
					ContentHash: obj.ContentHash,
					Mode:        mode,
					Size:        obj.Size,
				},
			}
			exists = true
		} else if conflict, ok := conflictByPath[p]; ok {
			data, mode, okText, err := worktree.ConflictContentInRoot(callCtx, repo, cache, conflictRoot, oldBaseCommitID, newBaseCommitID, base, current, remoteFiles, conflict)
			if err != nil {
				return nil, err
			}
			if okText {
				if wsmeta.IsSymlinkMode(mode) {
					mode = 0o100644
				}
				obj, err := cache.PutBytes(data)
				if err != nil {
					return nil, err
				}
				wf = worktree.WorkingFile{
					BaseSnapshotFile: wsmeta.BaseSnapshotFile{
						Path:        p,
						ContentHash: obj.ContentHash,
						Mode:        worktree.NormalizedSnapshotMode(mode),
						Size:        obj.Size,
					},
				}
				exists = true
			} else {
				wf, exists = current[p]
			}
		} else {
			wf, exists = current[p]
		}

		remoteFile, remoteOK := remoteSnapshot.Files[p]
		if worktree.SameSnapshotFile(remoteFile, remoteOK, wf.BaseSnapshotFile, exists) {
			continue
		}
		if !exists {
			edits = append(edits, &corev1.FileEdit{Op: "delete", Path: p})
			continue
		}
		mode := worktree.NormalizedSnapshotMode(wf.Mode)
		edits = append(edits, &corev1.FileEdit{
			Op:          "upsert",
			Path:        p,
			ContentHash: wf.ContentHash,
			Mode:        mode,
		})
		uploadFiles[p] = wf
	}
	worktree.SortFileEdits(edits)
	if len(edits) > 0 {
		if _, err := transfer.AttachBlobIDsFromFilesWithStats(callCtx, blobClient, sliceRef, cache, edits, workingFileRefs(uploadFiles), transfer.DefaultUploadConcurrency()); err != nil {
			return nil, err
		}
	}
	return edits, nil
}

func workingFileRefs(files map[string]worktree.WorkingFile) map[string]transfer.WorkingFileRef {
	if len(files) == 0 {
		return nil
	}
	out := make(map[string]transfer.WorkingFileRef, len(files))
	for k, v := range files {
		out[k] = transfer.WorkingFileRef{AbsPath: v.AbsPath, Mode: v.Mode}
	}
	return out
}

// WriteSyncOutput prints sync results as JSON or text and returns
// SyncConflictsError when conflicts remain.
func WriteSyncOutput(app clibase.App, opts clibase.Options, oldBaseCommitID, newBaseCommitID string, output SyncOutput) error {
	if opts.JSONOutput() {
		if output.UpdatedPaths == nil {
			output.UpdatedPaths = []string{}
		}
		if output.LocalPaths == nil {
			output.LocalPaths = []string{}
		}
		if output.MergedPaths == nil {
			output.MergedPaths = []string{}
		}
		if output.ConflictPaths == nil {
			output.ConflictPaths = []string{}
		}
		if err := app.WriteJSONOutput(opts, output); err != nil {
			return err
		}
		return SyncConflictsError(output.ConflictCount)
	}
	if opts.Quiet {
		if output.Status == "up_to_date" {
			return nil
		}
		return clibase.UserError("workspace_synced", "workspace sync changed local state", "Run gs status to inspect the workspace.")
	}
	stdout := app.Stdout()
	fmt.Fprintf(stdout, "synced %s from %s to %s\n", output.Workspace, clibase.ShortID(oldBaseCommitID), clibase.ShortID(newBaseCommitID))
	if output.LandedStackID != "" {
		landed := "dependency tree " + output.LandedStackID
		if output.LandedChangesetID != "" {
			landed = clibase.FirstNonEmpty(model.ShortChangesetID(output.LandedChangesetID), output.LandedChangesetID)
		}
		fmt.Fprintf(stdout, "%s landed; workspace is now on the latest commit\n", landed)
	}
	if output.UpdatedPathCount > 0 {
		fmt.Fprintf(stdout, "updated %d remote path(s)\n", output.UpdatedPathCount)
	}
	if output.LocalPathCount > 0 {
		fmt.Fprintf(stdout, "preserved %d local path(s)\n", output.LocalPathCount)
	}
	if output.MergedPathCount > 0 {
		fmt.Fprintf(stdout, "merged %d path(s) with %s strategy\n", output.MergedPathCount, output.MergeStrategy)
	}
	if len(output.RegeneratedPaths) > 0 {
		fmt.Fprintf(stdout, "regenerated %d path(s): %s\n", len(output.RegeneratedPaths), strings.Join(output.RegeneratedPaths, ", "))
	}
	if len(output.RecheckPaths) > 0 {
		fmt.Fprintf(stdout, "recheck required for %d merged hot path(s): %s\n", len(output.RecheckPaths), strings.Join(output.RecheckPaths, ", "))
		if len(output.RecheckChecks) > 0 {
			fmt.Fprintf(stdout, "recheck checks: %s\n", strings.Join(output.RecheckChecks, ", "))
		}
	}
	if output.BackupDir != "" {
		fmt.Fprintf(stdout, "your uncommitted edits were copied to %s first\n", output.BackupDir)
	}
	if output.PatchsetID != "" {
		fmt.Fprintf(stdout, "created sync v%d for %s\n", output.PatchsetNumber, clibase.FirstNonEmpty(model.ShortChangesetID(output.ChangesetID), output.ChangesetID))
	}
	if len(output.RestackedChangesets) > 0 {
		fmt.Fprintf(stdout, "updated: %s\n", strings.Join(output.RestackedChangesets, ", "))
	}
	if output.ConflictCount > 0 {
		classByPath := make(map[string]string, len(output.Conflicts))
		for _, c := range output.Conflicts {
			if c.Path != "" && c.ConflictClass != "" {
				classByPath[c.Path] = c.ConflictClass
			}
		}
		fmt.Fprintf(stdout, "conflicts: %d path(s)\n", output.ConflictCount)
		for _, p := range output.ConflictPaths {
			switch classByPath[p] {
			case "sync_manual", "restack_manual":
				fmt.Fprintf(stdout, "  %s (merge: fail — manual resolution required)\n", p)
			case "sync_regenerate", "restack_regenerate":
				fmt.Fprintf(stdout, "  %s (merge: regenerate — regeneration required)\n", p)
			default:
				fmt.Fprintf(stdout, "  %s\n", p)
			}
		}
	}
	for _, guide := range output.AncestorAgentGuides {
		fmt.Fprintf(stdout, "inherited ancestor agent guide: %s (from %s)\n", guide.LocalPath, guide.SourcePath)
	}
	PrintOverlapWarningsVerbose(stdout, output.OverlapWarnings, opts.Verbose)
	return SyncConflictsError(output.ConflictCount)
}

// SyncConflictsError makes a sync that left conflicts fail (exit code 3),
// after its result is printed, so a script or agent that checks the exit
// code does not carry on as if the workspace were ready to submit.
func SyncConflictsError(count int) error {
	if count == 0 {
		return nil
	}
	return clibase.UserError("sync_conflicts", fmt.Sprintf("sync left %d path(s) with conflict markers", count), "Resolve the conflicts, then run gs push (or gs update-dependents --continue).")
}

func activeWorkspaceChangeset(ctx context.Context, client corev1.ChangesetServiceClient, state wsmeta.State) (*corev1.Changeset, error) {
	if state.CurrentChangesetID == "" {
		return nil, nil
	}
	cs, err := client.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID})
	if err != nil {
		if grpcstatus.Code(err) == codes.NotFound {
			return nil, nil
		}
		return nil, err
	}
	if cs.Status == "" || cs.Status == "draft" {
		return cs, nil
	}
	return nil, nil
}
