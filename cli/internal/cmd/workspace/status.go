package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

// StatusOutput is the structured JSON output for `gs status`.
type StatusOutput struct {
	Workspace          string       `json:"workspace"`
	Root               string       `json:"root,omitempty"`
	FilesUnder         string       `json:"files_under,omitempty"`
	ChangedPathCount   int          `json:"changed_path_count"`
	ChangedPaths       []string     `json:"changed_paths"`
	Changes            []PathChange `json:"changes"`
	LinesAdded         int          `json:"lines_added"`
	LinesRemoved       int          `json:"lines_removed"`
	UncountedPathCount int          `json:"uncounted_path_count,omitempty"`
	ConflictCount      int          `json:"conflict_count,omitempty"`
	ConflictPaths      []string     `json:"conflict_paths,omitempty"`
	CurrentChangesetID string       `json:"changeset_id,omitempty"`
	CurrentPatchsetID  string       `json:"patchset_id,omitempty"`
	StackID            string       `json:"dependency_id,omitempty"`
	Stack              *StackOutput `json:"dependency_tree,omitempty"`
	// Offline is set when the server could not be reached: the edits are
	// still this workspace's own, and a dependency tree is the last one seen.
	Offline bool `json:"offline,omitempty"`
	// LocalOnly is set when the server was reachable but refused to answer
	// for this caller (no write access, signed out) or --local was given:
	// the edits come from this machine alone.
	LocalOnly       string                 `json:"local_only,omitempty"`
	OverlapWarnings []OverlapWarningOutput `json:"overlap_warnings,omitempty"`
}

// StatusServerTimeout bounds each server call gs status makes, so an
// unreachable server makes it answer from local state instead of hanging.
var StatusServerTimeout = 5 * time.Second

// IsRefusedError reports whether the server answered but refused the caller:
// status can still list the workspace's own edits.
func IsRefusedError(err error) bool {
	switch grpcstatus.Code(err) {
	case codes.PermissionDenied, codes.Unauthenticated:
		return true
	}
	return false
}

// IsOfflineError reports whether err means the server could not be reached.
func IsOfflineError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch grpcstatus.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded:
		return true
	}
	return false
}

// LocalEdits are a workspace's local edits against its base: the base the
// active changeset builds on, which includes the changesets below it.
type LocalEdits struct {
	// Refused: the server answered but refused this caller (see IsRefusedError).
	Refused bool
	Stack   *corev1.ChangesetStack
	Base    wsmeta.BaseSnapshot
	Edits   []*corev1.FileEdit
	Current map[string]worktree.WorkingFile
	Offline bool
}

// LoadWorkspaceEdits finds the workspace's edits. It needs the server only for
// the dependency tree; offline it uses the tree it last saw, kept in
// .gs/dependency-tree.json, and fails only when it has none and the active
// changeset builds on others.
func LoadWorkspaceEdits(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, ws wsmeta.Config, state wsmeta.State) (LocalEdits, error) {
	return LoadWorkspaceEditsMode(app, deps, ctx, conn, cfg, ws, state, false)
}

// LoadWorkspaceEditsMode is LoadWorkspaceEdits; local skips asking the server
// for the dependency tree and uses the one last seen.
func LoadWorkspaceEditsMode(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg wsmeta.UserConfig, ws wsmeta.Config, state wsmeta.State, local bool) (LocalEdits, error) {
	var out LocalEdits
	if state.ActiveStackID != "" && local {
		out.Stack = ReadCachedDependencyTree(app, state.ActiveStackID)
	} else if state.ActiveStackID != "" {
		callCtx, cancel := context.WithTimeout(deps.authContext(ctx, cfg), StatusServerTimeout)
		stack, err := corev1.NewChangesetStackServiceClient(conn).GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
		cancel()
		switch {
		case err == nil:
			out.Stack = stack
		case IsOfflineError(err):
			out.Offline = true
			out.Stack = ReadCachedDependencyTree(app, state.ActiveStackID)
		case IsRefusedError(err):
			out.Refused = true
			out.Stack = ReadCachedDependencyTree(app, state.ActiveStackID)
		default:
			return out, err
		}
	}
	activeBaseID := ""
	var activeEntry *corev1.ChangesetStackEntry
	if out.Stack != nil && state.CurrentChangesetID != "" {
		if entry := StackEntryByChangesetSelector(out.Stack, state.CurrentChangesetID); entry != nil {
			activeEntry = entry
			activeBaseID = entry.ParentChangesetId
		}
	}
	if out.Stack == nil && out.Offline && state.CurrentChangesetID != "" {
		return out, clibase.UserError("offline", "the server is unreachable, and the dependency tree of this workspace's changesets is not on this machine yet",
			"Run gs status once while online; after that it works offline.")
	}
	host := deps.worktreeHost(app)
	resolvePromotedLandedEdits := func(baseCtx context.Context, baseCommitID string) ([]*corev1.FileEdit, error) {
		if activeBaseID != "" || activeEntry == nil || out.Stack == nil {
			return nil, nil
		}
		cs := activeEntry.Changeset
		if (cs == nil || len(cs.Patchsets) == 0) && conn != nil && !out.Offline && !out.Refused && !local {
			fetched, err := corev1.NewChangesetServiceClient(conn).GetChangeset(deps.authContext(baseCtx, cfg), &corev1.GetChangesetRequest{ChangesetId: activeEntry.ChangesetId})
			if err != nil {
				return nil, err
			}
			activeEntry.Changeset = fetched
			cs = fetched
		}
		if cs == nil {
			return nil, nil
		}
		edits, _, err := worktree.ResolveLandedParentEdits(baseCtx, host, conn, cfg, baseCommitID, out.Stack, cs)
		return edits, err
	}
	if view, source, isLazy, err := worktree.LazyLayerEditSourceFor(host, ws, nil); err != nil {
		return out, err
	} else if isLazy {
		viewBaseCommit := ""
		if rv, ok := view.(interface{ Record() mountd.Record }); ok {
			viewBaseCommit = rv.Record().BaseCommit
		}
		baseCommitID := clibase.FirstNonEmpty(state.BaseCommitID, viewBaseCommit, ws.BaseCommitID)
		baseCtx, cancel := context.WithTimeout(ctx, StatusServerTimeout)
		ancestorEdits, err := worktree.ResolveStackAncestorEdits(baseCtx, host, conn, cfg, baseCommitID, out.Stack, activeBaseID)
		if err == nil && len(ancestorEdits) == 0 {
			ancestorEdits, err = resolvePromotedLandedEdits(baseCtx, baseCommitID)
		}
		cancel()
		if err != nil {
			if IsOfflineError(err) {
				return out, clibase.UserError("offline", "the server is unreachable, and the edits of the changesets this one builds on are not on this machine yet",
					"Run gs status once while online; after that it works offline.")
			}
			return out, err
		}
		if out.Stack != nil && !out.Offline && !out.Refused && !local {
			// ResolveStackAncestorEdits filled in the changesets it read, so
			// the kept tree serves offline runs on its own.
			WriteCachedDependencyTree(app, out.Stack)
		}
		source.AncestorEdits = ancestorEdits
		found, err := source.Edits(ctx, wsmeta.BaseSnapshot{}, transfer.DefaultCaptureHashConcurrency())
		if err != nil {
			return out, err
		}
		files := found.BaseFiles
		if files == nil {
			files = map[string]wsmeta.BaseSnapshotFile{}
		}
		out.Base = wsmeta.BaseSnapshot{
			CommitID: clibase.FirstNonEmpty(found.BaseCommit, baseCommitID),
			Files:    files,
		}
		out.Edits = found.Edits
		out.Current = found.Files
		return out, nil
	}
	baseCtx, cancel := context.WithTimeout(ctx, StatusServerTimeout)
	base, err := worktree.StackBaseSnapshotThroughChangeset(baseCtx, host, conn, cfg, ws, out.Stack, activeBaseID)
	if err == nil && activeBaseID == "" {
		if landedEdits, landErr := resolvePromotedLandedEdits(baseCtx, base.CommitID); landErr != nil {
			err = landErr
		} else if len(landedEdits) > 0 {
			clonedFiles := make(map[string]wsmeta.BaseSnapshotFile, len(base.Files))
			for k, v := range base.Files {
				clonedFiles[k] = v
			}
			base.Files = clonedFiles
			err = worktree.ApplyFileEditsToSnapshot(ws, &base, landedEdits)
		}
	}
	cancel()
	if err != nil {
		if IsOfflineError(err) {
			return out, clibase.UserError("offline", "the server is unreachable, and the edits of the changesets this one builds on are not on this machine yet",
				"Run gs status once while online; after that it works offline.")
		}
		return out, err
	}
	out.Base = base
	if out.Stack != nil && !out.Offline && !out.Refused && !local {
		// StackBaseSnapshotThroughChangeset filled in the changesets it read,
		// so the kept tree serves offline runs on its own.
		WriteCachedDependencyTree(app, out.Stack)
	}
	out.Edits, out.Current, err = worktree.SnapshotEditsAgainstBase(ctx, host, conn, cfg, ws, base, false)
	return out, err
}

func dependencyTreeCachePath(app clibase.App) (string, error) {
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return "", err
	}
	return filepath.Join(root, ".gs", "dependency-tree.json"), nil
}

// ReadCachedDependencyTree reads the cached dependency tree for stackID from
// .gs/dependency-tree.json, or returns nil if unavailable or mismatched.
func ReadCachedDependencyTree(app clibase.App, stackID string) *corev1.ChangesetStack {
	p, err := dependencyTreeCachePath(app)
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var stack corev1.ChangesetStack
	if protojson.Unmarshal(data, &stack) != nil || stack.GetId() != stackID {
		return nil
	}
	return &stack
}

// WriteCachedDependencyTree keeps the tree for offline runs; failing to keep
// it is not an error.
func WriteCachedDependencyTree(app clibase.App, stack *corev1.ChangesetStack) {
	p, err := dependencyTreeCachePath(app)
	if err != nil {
		return
	}
	data, err := protojson.Marshal(stack)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(p), 0o755) != nil {
		return
	}
	_ = wsmeta.WriteAtomicFile(p, data, 0o644)
}

// RunStatus executes `gs status`.
func RunStatus(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, local, relative bool) error {
	cfg, ws, state, err := loadLocalState(app)
	if err != nil {
		return err
	}
	// Lazily: offline, the calls below fail fast instead of the dial waiting.
	conn, err := deps.dialServerLazy(app, ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	found, err := LoadWorkspaceEditsMode(app, deps, ctx, conn, cfg, ws, state, local)
	if err != nil {
		return err
	}
	stack, edits := found.Stack, found.Edits
	changedPaths := ChangedPathsFromEdits(edits)
	if stack == nil && !found.Offline && !found.Refused && !local && len(edits) > 0 {
		callCtx, cancel := context.WithTimeout(deps.authContext(ctx, cfg), StatusServerTimeout)
		validation, err := corev1.NewWorkspaceServiceClient(conn).ValidateWorkspaceDiff(callCtx, &corev1.ValidateWorkspaceDiffRequest{
			Workspace:    worktree.WorkspaceRef(ws),
			BaseCommitId: state.BaseCommitID,
			FileEdits:    edits,
		})
		cancel()
		switch {
		case err == nil:
			changedPaths = validation.AffectedPaths
		case IsOfflineError(err):
			found.Offline = true
		case IsRefusedError(err):
			found.Refused = true
		default:
			return err
		}
	}
	cache, _ := deps.objectCache(app)
	changes := SummarizeChanges(edits, found.Base, found.Current, cache)
	added, removed, uncounted := ChangeTotals(changes)
	if uncounted > 0 && !local && !found.Offline && !found.Refused && cache != nil && conn != nil {
		if hydratedCount := hydrateMissingStatusBaseBlobs(
			deps.authContext(ctx, cfg),
			conn,
			cache,
			&corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
			found.Base,
			changes,
		); hydratedCount > 0 {
			changes = SummarizeChanges(edits, found.Base, found.Current, cache)
			added, removed, uncounted = ChangeTotals(changes)
		}
	}
	conflictState, hasConflicts, err := deps.readWorkspaceConflictState(app)
	if err != nil {
		return err
	}
	conflictPaths := []string{}
	if hasConflicts && conflictState.ChangesetID == state.CurrentChangesetID {
		conflictPaths = worktree.ConflictStatePaths(conflictState)
	}
	wsRoot, _ := workspaceRootFrom(app.Cwd())
	filesUnder := FilesLocationForLayout(ws.IncludedPaths, ws.Layout)
	output := StatusOutput{
		Workspace:          ws.Account + "/" + ws.Slice,
		Root:               wsRoot,
		FilesUnder:         filesUnder,
		ChangedPathCount:   len(changedPaths),
		ChangedPaths:       changedPaths,
		Changes:            changes,
		LinesAdded:         added,
		LinesRemoved:       removed,
		UncountedPathCount: uncounted,
		ConflictCount:      len(conflictPaths),
		ConflictPaths:      conflictPaths,
		CurrentChangesetID: state.CurrentChangesetID,
		CurrentPatchsetID:  state.CurrentPatchsetID,
		Offline:            found.Offline,
	}
	switch {
	case local:
		output.LocalOnly = "local"
	case found.Refused:
		output.LocalOnly = "refused"
	}
	if stack != nil {
		stackOut := StackOutputFromProto(stack)
		output.StackID = stack.Id
		output.Stack = &stackOut
	}
	if !local && !found.Offline && !found.Refused && len(changedPaths) > 0 {
		output.OverlapWarnings = deps.collectPathOverlapWarnings(
			ctx,
			conn,
			cfg,
			&corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
			changedPaths,
			ExcludeChangesetIDsFromStack(state.CurrentChangesetID, stack),
		)
	}
	if opts.JSONOutput() {
		if output.ChangedPaths == nil {
			output.ChangedPaths = []string{}
		}
		if output.Changes == nil {
			output.Changes = []PathChange{}
		}
		return app.WriteJSONOutput(opts, output)
	}
	if opts.Quiet {
		if output.ChangedPathCount == 0 && output.ConflictCount == 0 {
			return nil
		}
		return clibase.UserError("workspace_dirty", "workspace has local changes", "Run gs status without --quiet to list changed paths.")
	}
	stdout := app.Stdout()
	fmt.Fprintf(stdout, "workspace: %s\n", output.Workspace)
	if output.FilesUnder != "" {
		fmt.Fprintf(stdout, "files under: %s\n", output.FilesUnder)
	}
	if found.Offline {
		note := "showing this workspace's own edits"
		if stack != nil {
			note += ", and the dependency tree as last seen"
		}
		fmt.Fprintf(stdout, "offline: %s is unreachable; %s\n", cfg.ServerAddr, note)
	} else if output.LocalOnly != "" {
		reason := "--local"
		if output.LocalOnly == "refused" {
			reason = "the server would not check them for you (no write access to this slice, or not signed in)"
		}
		fmt.Fprintf(stdout, "local: showing this workspace's own edits; %s\n", reason)
	}
	if stack != nil {
		PrintWorkspaceStack(stdout, stack, state.CurrentChangesetID)
	}
	if len(changes) == 0 && output.ConflictCount == 0 {
		fmt.Fprintln(stdout, "status: clean")
		return nil
	}
	headline := ChangeHeadline(changes)
	if uncounted > 0 {
		headline += fmt.Sprintf(" (%d uncached)", uncounted)
	}
	fmt.Fprintf(stdout, "status: %s\n", headline)
	if output.ConflictCount > 0 {
		fmt.Fprintf(stdout, "conflicts: %d unresolved path(s)\n", output.ConflictCount)
		for _, p := range output.ConflictPaths {
			fmt.Fprintf(stdout, "  %s\n", p)
		}
	}
	if relative {
		changes = relativeChanges(app, ws, changes)
	}
	PrintChangeSummary(stdout, changes, "  ", app.ColorEnabled(opts))
	PrintOverlapWarningsVerbose(stdout, output.OverlapWarnings, opts.Verbose)
	return nil
}

const (
	statusBaseHydrateMaxBlobs = 64
	statusBaseHydrateMaxBytes = 16 << 20
)

// hydrateMissingStatusBaseBlobs best-effort fetches uncached base blobs for
// uncounted modified/deleted/renamed paths so online `gs status` prints
// accurate per-file +N -M line counts even after a local cache prune.
func hydrateMissingStatusBaseBlobs(
	ctx context.Context,
	conn *grpc.ClientConn,
	cache *clientcache.ObjectCache,
	sliceRef *corev1.SliceRef,
	base wsmeta.BaseSnapshot,
	changes []PathChange,
) int {
	if conn == nil || cache == nil || len(changes) == 0 {
		return 0
	}
	seen := map[string]struct{}{}
	var hashes []string
	var expectedBytes int64
	for _, c := range changes {
		if c.Counted || c.Binary {
			continue
		}
		basePath := c.Path
		if c.Kind == "renamed" && c.OldPath != "" {
			basePath = c.OldPath
		}
		bf, ok := base.Files[basePath]
		if !ok || bf.ContentHash == "" || cache.Exists(bf.ContentHash) {
			continue
		}
		if bf.Size > 0 && expectedBytes+bf.Size > statusBaseHydrateMaxBytes {
			continue
		}
		if _, dup := seen[bf.ContentHash]; dup {
			continue
		}
		seen[bf.ContentHash] = struct{}{}
		hashes = append(hashes, bf.ContentHash)
		if bf.Size > 0 {
			expectedBytes += bf.Size
		}
		if len(hashes) >= statusBaseHydrateMaxBlobs {
			break
		}
	}
	if len(hashes) == 0 {
		return 0
	}
	callCtx, cancel := context.WithTimeout(ctx, StatusServerTimeout)
	defer cancel()
	blobClient := corev1.NewBlobServiceClient(conn)
	res, err := blobClient.ReadBlobs(callCtx, &corev1.ReadBlobsRequest{
		Slice:         sliceRef,
		ContentHashes: hashes,
	})
	hydrated := 0
	if err == nil {
		for _, entry := range res.GetBlobs() {
			if entry.GetContentHash() == "" || entry.GetData() == nil {
				continue
			}
			if _, putErr := transfer.PutVerifiedCachedBytes(cache, entry.GetContentHash(), entry.GetContentHash(), entry.GetData()); putErr == nil {
				hydrated++
			}
		}
		return hydrated
	}
	if grpcstatus.Code(err) != codes.Unimplemented {
		return 0
	}
	for _, h := range hashes {
		data, serr := transfer.ReadBlobStreamBytes(callCtx, blobClient, sliceRef, h, 0, 0)
		if serr != nil {
			continue
		}
		if _, putErr := transfer.PutVerifiedCachedBytes(cache, h, h, data); putErr == nil {
			hydrated++
		}
	}
	return hydrated
}

// relativeChanges shows each path relative to the working directory (gs
// status --relative), as a shell there would name it.
func relativeChanges(app clibase.App, ws wsmeta.Config, changes []PathChange) []PathChange {
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return changes
	}
	cwd := app.Cwd()
	rel := func(p string) string {
		if p == "" {
			return p
		}
		wsRel, rerr := worktree.RelPath(ws, p)
		if rerr != nil {
			wsRel = strings.TrimPrefix(p, "/")
		}
		out, err := filepath.Rel(cwd, filepath.Join(root, filepath.FromSlash(wsRel)))
		if err != nil {
			return p
		}
		return filepath.ToSlash(out)
	}
	out := make([]PathChange, len(changes))
	for i, c := range changes {
		c.Path, c.OldPath = rel(c.Path), rel(c.OldPath)
		out[i] = c
	}
	return out
}
