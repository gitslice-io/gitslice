package history

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/core/diffutil"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// WorkspaceDiffOutput is the JSON payload for `gs diff` on a workspace.
type WorkspaceDiffOutput struct {
	Workspace        string                 `json:"workspace"`
	BaseCommitID     string                 `json:"base_commit_id"`
	ChangedPathCount int                    `json:"changed_path_count"`
	ChangedPaths     []string               `json:"changed_paths"`
	Diff             string                 `json:"diff,omitempty"`
	OverlapWarnings  []OverlapWarningOutput `json:"overlap_warnings,omitempty"`
}

// PrintOverlapWarnings writes deduplicated advisory overlap warnings to w in
// compact summary form by default.
func PrintOverlapWarnings(w io.Writer, warnings []OverlapWarningOutput) {
	PrintOverlapWarningsVerbose(w, warnings, false)
}

// PrintOverlapWarningsVerbose writes deduplicated advisory overlap warnings to
// w, showing a single compact summary line by default and the full
// per-changeset list when verbose is true.
func PrintOverlapWarningsVerbose(w io.Writer, warnings []OverlapWarningOutput, verbose bool) {
	items := make([]clibase.OverlapWarningItem, len(warnings))
	for i, item := range warnings {
		items[i] = clibase.OverlapWarningItem{
			Kind:         item.Kind,
			ID:           item.ID,
			Owner:        item.Owner,
			Message:      item.Message,
			MatchedPaths: item.MatchedPaths,
			Summary:      item.Summary,
		}
	}
	clibase.PrintOverlapWarnings(w, items, verbose)
}

func isHexCommitPrefix(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func looksLikeDiffRef(arg string) bool {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return false
	}
	if LooksLikeChangesetID(arg) {
		return true
	}
	if rest, ok := strings.CutPrefix(arg, "sha256:"); ok {
		return isHexCommitPrefix(rest)
	}
	return isHexCommitPrefix(arg)
}

// SplitDiffArgs splits `gs diff` positional arguments into commit/changeset refs and path filters.
func SplitDiffArgs(args []string, dashIdx int) (refArgs []string, pathArgs []string, err error) {
	if dashIdx >= 0 {
		refArgs = args[:dashIdx]
		pathArgs = args[dashIdx:]
		if len(refArgs) > 2 {
			return nil, nil, clibase.UserError("invalid_args", "too many commit or changeset arguments before --", "Usage: gs diff [commit-or-changeset] [commit-id-or-prefix] [-- path...]")
		}
		return refArgs, pathArgs, nil
	}
	for i, arg := range args {
		if i < 2 && looksLikeDiffRef(arg) && len(pathArgs) == 0 {
			refArgs = append(refArgs, arg)
			continue
		}
		pathArgs = append(pathArgs, arg)
	}
	return refArgs, pathArgs, nil
}

// FilterDiffPaths keeps paths matching any user-supplied path/glob filter.
func FilterDiffPaths(ws workspace.Config, hasWS bool, allPaths []string, pathArgs []string) []string {
	if len(pathArgs) == 0 || len(allPaths) == 0 {
		return allPaths
	}
	out := make([]string, 0, len(allPaths))
	for _, p := range allPaths {
		if hasWS {
			if worktree.MatchesAnyWorkspaceGlob(ws, p, pathArgs) {
				out = append(out, p)
			}
			continue
		}
		if worktree.MatchesAnyWorkspaceGlob(workspace.Config{}, p, pathArgs) {
			out = append(out, p)
		}
	}
	return out
}

// FilterUnifiedDiffByPaths retains only file sections whose path is in keep.
func FilterUnifiedDiffByPaths(diffText string, keep map[string]bool) string {
	if len(keep) == 0 || strings.TrimSpace(diffText) == "" {
		return ""
	}
	lines := strings.SplitAfter(diffText, "\n")
	var b strings.Builder
	include := false
	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			include = false
			// Format: "diff --git a/<path> b/<path>\n"
			fields := strings.Fields(line)
			if len(fields) >= 4 {
				pA := strings.TrimPrefix(fields[2], "a")
				pB := strings.TrimPrefix(fields[3], "b")
				if keep[pA] || keep[pB] || keep["/"+strings.TrimPrefix(pA, "/")] || keep["/"+strings.TrimPrefix(pB, "/")] {
					include = true
				}
			}
		} else if !include && strings.HasPrefix(line, "--- ") {
			// Handle unified diffs without a "diff --git" header (e.g. diffutil.UnifiedFileDiff).
			p := strings.TrimSpace(strings.TrimPrefix(line, "--- "))
			p = strings.TrimPrefix(p, "a")
			if keep[p] || keep["/"+strings.TrimPrefix(p, "/")] {
				include = true
			}
		}
		if include {
			b.WriteString(line)
		}
	}
	return b.String()
}

// RunDiff dispatches `gs diff` across commit ranges, changesets, and local workspaces.
func RunDiff(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, commitArgs, pathArgs []string, from, to string, nameOnly, stat bool, diffCtx clibase.DiffContext) error {
	hasPatchsetRange := strings.TrimSpace(from) != "" || strings.TrimSpace(to) != ""
	if len(commitArgs) == 2 {
		if hasPatchsetRange {
			return clibase.UserError("invalid_args", "commit ids cannot be combined with --from or --to", "Use gs diff <commit> <commit> or gs diff [changeset] --from <patchset> --to <patchset>.")
		}
		return runCommitDiff(app, deps, ctx, opts, commitArgs, pathArgs, nameOnly, stat, diffCtx)
	}
	if len(commitArgs) == 1 {
		arg := commitArgs[0]
		if LooksLikeChangesetID(arg) || hasPatchsetRange {
			return deps.diffChangeset(ctx, opts, arg, "", from, to, pathArgs, nameOnly, stat, diffCtx)
		}
		err := runCommitDiff(app, deps, ctx, opts, commitArgs, pathArgs, nameOnly, stat, diffCtx)
		if err != nil && CommitNotFound(err) && deps.DiffChangeset != nil {
			if csErr := deps.DiffChangeset(ctx, opts, arg, "", from, to, pathArgs, nameOnly, stat, diffCtx); csErr == nil {
				return nil
			}
		}
		return err
	}
	if hasPatchsetRange {
		return deps.diffChangeset(ctx, opts, "", "", from, to, pathArgs, nameOnly, stat, diffCtx)
	}
	return RunWorkspaceDiff(app, deps, ctx, opts, pathArgs, nameOnly, stat, diffCtx)
}

func runCommitDiff(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, commitArgs, pathArgs []string, nameOnly, stat bool, diffCtx clibase.DiffContext) error {
	return app.WithSession(ctx, func(s clibase.Session) error {
		oldInput := ""
		newInput := commitArgs[0]
		if len(commitArgs) == 2 {
			oldInput = commitArgs[0]
			newInput = commitArgs[1]
		}
		var ws workspace.Config
		hasWS := false
		if _, loadedWS, _, wsErr := deps.loadLocalState(app); wsErr == nil {
			ws = loadedWS
			hasWS = true
		}
		oldCommit, newCommit, changed, diffText, err := commitDiffFiltered(s, deps, oldInput, newInput, ws, hasWS, pathArgs)
		if err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"from_commit_id": oldCommitID(oldCommit),
				"to_commit_id":   newCommit.Id,
				"changed_paths":  changed,
				"diff":           diffText,
			})
		}
		if opts.Quiet {
			return nil
		}
		color := app.ColorEnabled(opts)
		if nameOnly {
			PrintPathListColor(app.Stdout(), changed, color)
			return nil
		}
		if stat {
			PrintUnifiedDiffStatColor(app.Stdout(), changed, diffText, color)
			return nil
		}
		return WriteDiffOutput(app.Stdout(), diffText, diffCtx, color)
	})
}

// RunWorkspaceDiff renders uncommitted local edits in the current workspace.
func RunWorkspaceDiff(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, pathArgs []string, nameOnly, stat bool, diffCtx clibase.DiffContext) error {
	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	// Lazily: --stat and --name-only work from local state, offline too.
	conn, err := deps.dialServerLazy(app, ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	if conn != nil {
		defer conn.Close()
	}
	found, err := deps.loadWorkspaceEdits(ctx, conn, cfg, ws, state)
	if err != nil {
		return err
	}
	base := found.Base
	baseCommitID := state.BaseCommitID
	if baseCommitID == "" {
		baseCommitID = base.CommitID
	}
	if baseCommitID == "" {
		baseCommitID = ws.BaseCommitID
	}
	if baseCommitID == "" {
		return clibase.UserError("invalid_workspace_state", "workspace has no base commit", "Run gs init <slice|account/slice> again.")
	}
	edits, current := found.Edits, found.Current
	if len(pathArgs) > 0 {
		filtered := make([]*corev1.FileEdit, 0, len(edits))
		for _, e := range edits {
			if e != nil && (worktree.MatchesAnyWorkspaceGlob(ws, e.Path, pathArgs) || (e.OldPath != "" && worktree.MatchesAnyWorkspaceGlob(ws, e.OldPath, pathArgs))) {
				filtered = append(filtered, e)
			}
		}
		edits = filtered
	}
	changed := ChangedPathsFromEdits(edits)
	var overlapWarnings []OverlapWarningOutput
	if len(changed) > 0 && deps.CollectPathOverlapWarnings != nil && ws.Account != "" && ws.Slice != "" {
		var excludeIDs []string
		if id := strings.TrimSpace(state.CurrentChangesetID); id != "" {
			excludeIDs = []string{id}
		}
		overlapWarnings = deps.CollectPathOverlapWarnings(
			ctx,
			conn,
			cfg,
			&corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
			changed,
			excludeIDs,
		)
	}
	if opts.JSONOutput() {
		diffText, err := workspaceDiffText(app, deps, ctx, conn, cfg, ws, base, baseCommitID, current, changed)
		if err != nil {
			return err
		}
		return app.WriteJSONOutput(opts, WorkspaceDiffOutput{
			Workspace:        ws.Account + "/" + ws.Slice,
			BaseCommitID:     baseCommitID,
			ChangedPathCount: len(changed),
			ChangedPaths:     changed,
			Diff:             diffText,
			OverlapWarnings:  overlapWarnings,
		})
	}
	if opts.Quiet {
		return nil
	}
	if nameOnly {
		PrintPathListColor(app.Stdout(), changed, app.ColorEnabled(opts))
		PrintOverlapWarningsVerbose(app.Stderr(), overlapWarnings, opts.Verbose)
		return nil
	}
	if stat {
		cache, _ := deps.objectCache()
		changes := SummarizeChanges(edits, base, current, cache, deps.ReadWorkingFile)
		fmt.Fprintln(app.Stdout(), ChangeHeadline(changes))
		PrintChangeSummary(app.Stdout(), changes, "  ", app.ColorEnabled(opts))
		PrintOverlapWarningsVerbose(app.Stderr(), overlapWarnings, opts.Verbose)
		return nil
	}
	diffText, err := workspaceDiffText(app, deps, ctx, conn, cfg, ws, base, baseCommitID, current, changed)
	if err != nil {
		return err
	}
	if err := WriteDiffOutput(app.Stdout(), diffText, diffCtx, app.ColorEnabled(opts)); err != nil {
		return err
	}
	PrintOverlapWarningsVerbose(app.Stderr(), overlapWarnings, opts.Verbose)
	return nil
}

func workspaceDiffText(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, base workspace.BaseSnapshot, baseCommitID string, current map[string]WorkingFile, changed []string) (string, error) {
	if len(changed) == 0 {
		return "", nil
	}
	if conn == nil {
		var err error
		conn, err = app.DialServer(ctx, cfg.ServerAddr)
		if err != nil {
			return "", err
		}
		defer conn.Close()
	}
	repo := corev1.NewRepositoryServiceClient(conn)
	blob := corev1.NewBlobServiceClient(conn)
	cache, err := deps.objectCache()
	if err != nil {
		return "", err
	}
	callCtx := deps.authContext(ctx, cfg)
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	var prefetch []transfer.RemoteReadTarget
	for _, p := range changed {
		if file, ok := base.Files[p]; ok && file.ContentHash != "" {
			if _, cachedOK, _ := transfer.ReadVerifiedCachedBytes(cache, file.ContentHash); !cachedOK {
				prefetch = append(prefetch, transfer.RemoteReadTarget{
					Path:        p,
					ContentHash: file.ContentHash,
					Size:        file.Size,
				})
			}
		}
	}
	if len(prefetch) > 0 {
		if _, err := transfer.PrefetchRemoteFilesToCache(callCtx, repo, blob, sliceRef, cache, baseCommitID, prefetch); err != nil {
			return "", err
		}
	}
	var b strings.Builder
	for _, p := range changed {
		oldFile, err := WorkspaceBaseDiffFile(callCtx, repo, blob, sliceRef, cache, base, baseCommitID, p)
		if err != nil {
			return "", err
		}
		newFile := diffutil.File{Path: p}
		if file, ok := current[p]; ok {
			data, err := deps.readWorkingFile(file, cache)
			if err != nil {
				return "", err
			}
			newFile = diffutil.File{Path: p, Exists: true, Data: data}
		}
		b.WriteString(diffutil.UnifiedFileDiff(oldFile, newFile))
	}
	return b.String(), nil
}

func commitDiffText(s clibase.Session, deps Deps, oldInput, newInput string) (string, error) {
	_, _, _, diffText, err := commitDiff(s, deps, oldInput, newInput)
	return diffText, err
}

func commitDiff(s clibase.Session, deps Deps, oldInput, newInput string) (*corev1.Commit, *corev1.Commit, []string, string, error) {
	return commitDiffFiltered(s, deps, oldInput, newInput, workspace.Config{}, false, nil)
}

func commitDiffFiltered(s clibase.Session, deps Deps, oldInput, newInput string, ws workspace.Config, hasWS bool, pathArgs []string) (*corev1.Commit, *corev1.Commit, []string, string, error) {
	callCtx := s.Ctx()
	repo := s.Repository()
	newCommit, err := ResolveCommit(callCtx, repo, newInput, nil)
	if err != nil {
		return nil, nil, nil, "", err
	}
	var oldCommit *corev1.Commit
	explicitOld := strings.TrimSpace(oldInput) != ""
	if explicitOld {
		oldCommit, err = ResolveCommit(callCtx, repo, oldInput, nil)
		if err != nil {
			return nil, nil, nil, "", err
		}
	} else if len(newCommit.ParentIds) > 0 {
		oldCommit, err = ParentCommitForDiff(callCtx, repo, newCommit.ParentIds[0])
		if err != nil {
			return nil, nil, nil, "", err
		}
	}
	changed := commitChangedPaths(newCommit)
	if explicitOld {
		changed = commitDiffChangedPaths(oldCommit, newCommit)
	}
	if len(pathArgs) > 0 {
		changed = FilterDiffPaths(ws, hasWS, changed, pathArgs)
	}
	blob := s.Blob()
	cache, _ := deps.objectCache()
	oldFiles, err := transfer.BatchReadCommitDiffFiles(callCtx, repo, blob, cache, oldCommit, changed)
	if err != nil {
		return nil, nil, nil, "", err
	}
	newFiles, err := transfer.BatchReadCommitDiffFiles(callCtx, repo, blob, cache, newCommit, changed)
	if err != nil {
		return nil, nil, nil, "", err
	}
	var b strings.Builder
	for _, p := range changed {
		b.WriteString(diffutil.UnifiedFileDiff(oldFiles[p], newFiles[p]))
	}
	return oldCommit, newCommit, changed, b.String(), nil
}

func commitDiffChangedPaths(oldCommit, newCommit *corev1.Commit) []string {
	seen := map[string]struct{}{}
	for _, commit := range []*corev1.Commit{oldCommit, newCommit} {
		if commit == nil {
			continue
		}
		for _, p := range commit.ChangedPaths {
			if strings.TrimSpace(p) == "" {
				continue
			}
			seen[p] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func commitChangedPaths(commit *corev1.Commit) []string {
	if commit == nil {
		return nil
	}
	seen := map[string]struct{}{}
	for _, p := range commit.ChangedPaths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		seen[p] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func oldCommitID(commit *corev1.Commit) string {
	if commit == nil {
		return ""
	}
	return commit.Id
}

// WorkspaceBaseDiffFile reads path p at baseCommitID from cache, blob stream, or repository.
func WorkspaceBaseDiffFile(ctx context.Context, repo corev1.RepositoryServiceClient, blob corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, base workspace.BaseSnapshot, baseCommitID, p string) (diffutil.File, error) {
	var expectedHash string
	if file, ok := base.Files[p]; ok && file.ContentHash != "" {
		expectedHash = file.ContentHash
		if cache != nil && cache.Exists(file.ContentHash) {
			data, ok, err := transfer.ReadVerifiedCachedBytes(cache, file.ContentHash)
			if err != nil {
				return diffutil.File{}, err
			}
			if ok {
				return diffutil.File{Path: p, Exists: true, Data: data}, nil
			}
		}
		if blob != nil && sliceRef != nil {
			data, err := transfer.ReadBlobStreamBytes(ctx, blob, sliceRef, file.ContentHash, 0, 0)
			if err == nil {
				if _, verifyErr := transfer.PutVerifiedCachedBytes(cache, p, file.ContentHash, data); verifyErr != nil {
					return diffutil.File{}, verifyErr
				}
				return diffutil.File{Path: p, Exists: true, Data: data}, nil
			}
			if grpcstatus.Code(err) != codes.NotFound && grpcstatus.Code(err) != codes.Unimplemented {
				return diffutil.File{}, err
			}
		}
	}
	data, ok, err := transfer.FetchSingleRemoteTarget(ctx, repo, blob, sliceRef, cache, baseCommitID, transfer.RemoteReadTarget{
		Path:        p,
		ContentHash: expectedHash,
	})
	if err != nil {
		return diffutil.File{}, err
	}
	if !ok {
		return diffutil.File{Path: p}, nil
	}
	return diffutil.File{Path: p, Exists: true, Data: data}, nil
}

// ParentCommitForDiff fetches the commit a diff starts from. History is shared
// by every account, so the previous commit is often another account's, which
// the server hides (NotFound or PermissionDenied). The diff only needs its id
// to read this commit's changed paths as they were, and reading those paths is
// authorized on its own, so a hidden parent becomes a commit with just its id.
func ParentCommitForDiff(ctx context.Context, repo corev1.RepositoryServiceClient, parentID string) (*corev1.Commit, error) {
	commit, err := repo.GetCommit(ctx, &corev1.GetCommitRequest{CommitId: parentID})
	switch grpcstatus.Code(err) {
	case codes.OK:
		return commit, nil
	case codes.NotFound, codes.PermissionDenied:
		return &corev1.Commit{Id: parentID}, nil
	default:
		return nil, err
	}
}

// ChangedPathsFromEdits returns the sorted unique paths touched by edits.
func ChangedPathsFromEdits(edits []*corev1.FileEdit) []string {
	seen := map[string]struct{}{}
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		switch edit.Op {
		case "rename":
			if edit.OldPath != "" {
				seen[edit.OldPath] = struct{}{}
			}
			if edit.Path != "" {
				seen[edit.Path] = struct{}{}
			}
		default:
			if edit.Path != "" {
				seen[edit.Path] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
