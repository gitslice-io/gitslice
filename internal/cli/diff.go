package cli

import (
	"context"
	"fmt"
	"gitslice.io/gitslice/internal/cli/clibase"
	"io"
	"sort"
	"strings"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/core/diffutil"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type workspaceDiffOutput struct {
	Workspace        string   `json:"workspace"`
	BaseCommitID     string   `json:"base_commit_id"`
	ChangedPathCount int      `json:"changed_path_count"`
	ChangedPaths     []string `json:"changed_paths"`
	Diff             string   `json:"diff,omitempty"`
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
	if looksLikeChangesetID(arg) {
		return true
	}
	if rest, ok := strings.CutPrefix(arg, "sha256:"); ok {
		return isHexCommitPrefix(rest)
	}
	return isHexCommitPrefix(arg)
}

func splitDiffArgs(args []string, dashIdx int) (refArgs []string, pathArgs []string, err error) {
	if dashIdx >= 0 {
		refArgs = args[:dashIdx]
		pathArgs = args[dashIdx:]
		if len(refArgs) > 2 {
			return nil, nil, userError("invalid_args", "too many commit or changeset arguments before --", "Usage: gs diff [commit-or-changeset] [commit-id-or-prefix] [-- path...]")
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

func filterDiffPaths(ws WorkspaceConfig, hasWS bool, allPaths []string, pathArgs []string) []string {
	if len(pathArgs) == 0 || len(allPaths) == 0 {
		return allPaths
	}
	out := make([]string, 0, len(allPaths))
	for _, p := range allPaths {
		if hasWS {
			if matchesAnyWorkspaceGlob(ws, p, pathArgs) {
				out = append(out, p)
			}
			continue
		}
		if matchesAnyWorkspaceGlob(WorkspaceConfig{}, p, pathArgs) {
			out = append(out, p)
		}
	}
	return out
}

func filterUnifiedDiffByPaths(diffText string, keep map[string]bool) string {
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

func (r Runner) runDiff(ctx context.Context, opts commandOptions, commitArgs, pathArgs []string, from, to string, nameOnly, stat bool, diffCtx diffContextOption) error {
	hasPatchsetRange := strings.TrimSpace(from) != "" || strings.TrimSpace(to) != ""
	if len(commitArgs) == 2 {
		if hasPatchsetRange {
			return userError("invalid_args", "commit ids cannot be combined with --from or --to", "Use gs diff <commit> <commit> or gs diff [changeset] --from <patchset> --to <patchset>.")
		}
		return r.runCommitDiff(ctx, opts, commitArgs, pathArgs, nameOnly, stat, diffCtx)
	}
	if len(commitArgs) == 1 {
		arg := commitArgs[0]
		if looksLikeChangesetID(arg) || hasPatchsetRange {
			return r.runChangesetDiff(ctx, opts, arg, "", from, to, pathArgs, nameOnly, stat, diffCtx)
		}
		err := r.runCommitDiff(ctx, opts, commitArgs, pathArgs, nameOnly, stat, diffCtx)
		if err != nil && commitNotFound(err) {
			if csErr := r.runChangesetDiff(ctx, opts, arg, "", from, to, pathArgs, nameOnly, stat, diffCtx); csErr == nil {
				return nil
			}
		}
		return err
	}
	if hasPatchsetRange {
		return r.runChangesetDiff(ctx, opts, "", "", from, to, pathArgs, nameOnly, stat, diffCtx)
	}
	return r.runWorkspaceDiff(ctx, opts, pathArgs, nameOnly, stat, diffCtx)
}

func (r Runner) runCommitDiff(ctx context.Context, opts commandOptions, commitArgs, pathArgs []string, nameOnly, stat bool, diffCtx diffContextOption) error {
	return r.withSession(ctx, func(s *Session) error {
		oldInput := ""
		newInput := commitArgs[0]
		if len(commitArgs) == 2 {
			oldInput = commitArgs[0]
			newInput = commitArgs[1]
		}
		var ws WorkspaceConfig
		hasWS := false
		if _, loadedWS, _, wsErr := r.loadLocalState(); wsErr == nil {
			ws = loadedWS
			hasWS = true
		}
		oldCommit, newCommit, changed, diffText, err := r.commitDiffFiltered(ctx, s.Config(), s.Conn(), oldInput, newInput, ws, hasWS, pathArgs)
		if err != nil {
			return err
		}
		if opts.JSONOutput() {
			return r.writeJSONOutput(opts, map[string]any{
				"from_commit_id": oldCommitID(oldCommit),
				"to_commit_id":   newCommit.Id,
				"changed_paths":  changed,
				"diff":           diffText,
			})
		}
		if opts.Quiet {
			return nil
		}
		color := r.colorEnabled(opts)
		if nameOnly {
			printPathListColor(r.Stdout, changed, color)
			return nil
		}
		if stat {
			printUnifiedDiffStatColor(r.Stdout, changed, diffText, color)
			return nil
		}
		_, err = io.WriteString(r.Stdout, clibase.ColorUnifiedDiff(compactUnifiedDiff(diffText, diffCtx.Lines()), color))
		return err
	})
}

func (r Runner) runWorkspaceDiff(ctx context.Context, opts commandOptions, pathArgs []string, nameOnly, stat bool, diffCtx diffContextOption) error {
	cfg, ws, state, err := r.loadLocalState()
	if err != nil {
		return err
	}
	// Lazily: --stat and --name-only work from local state, offline too.
	conn, err := r.dialServerLazy(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	found, err := r.loadWorkspaceEdits(ctx, conn, cfg, ws, state)
	if err != nil {
		return err
	}
	base := found.base
	baseCommitID := state.BaseCommitID
	if baseCommitID == "" {
		baseCommitID = base.CommitID
	}
	if baseCommitID == "" {
		baseCommitID = ws.BaseCommitID
	}
	if baseCommitID == "" {
		return userError("invalid_workspace_state", "workspace has no base commit", "Run gs init <slice|account:slice> again.")
	}
	edits, current := found.edits, found.current
	if len(pathArgs) > 0 {
		filtered := make([]*corev1.FileEdit, 0, len(edits))
		for _, e := range edits {
			if e != nil && (matchesAnyWorkspaceGlob(ws, e.Path, pathArgs) || (e.OldPath != "" && matchesAnyWorkspaceGlob(ws, e.OldPath, pathArgs))) {
				filtered = append(filtered, e)
			}
		}
		edits = filtered
	}
	changed := changedPathsFromEdits(edits)
	if opts.JSONOutput() {
		diffText, err := r.workspaceDiffText(ctx, conn, cfg, ws, base, baseCommitID, current, changed)
		if err != nil {
			return err
		}
		return r.writeJSONOutput(opts, workspaceDiffOutput{
			Workspace:        ws.Account + ":" + ws.Slice,
			BaseCommitID:     baseCommitID,
			ChangedPathCount: len(changed),
			ChangedPaths:     changed,
			Diff:             diffText,
		})
	}
	if opts.Quiet {
		return nil
	}
	if nameOnly {
		printPathListColor(r.Stdout, changed, r.colorEnabled(opts))
		return nil
	}
	if stat {
		cache, _ := r.objectCache()
		changes := summarizeChanges(edits, base, current, cache)
		fmt.Fprintln(r.Stdout, changeHeadline(changes))
		printChangeSummary(r.Stdout, changes, "  ", r.colorEnabled(opts))
		return nil
	}
	diffText, err := r.workspaceDiffText(ctx, conn, cfg, ws, base, baseCommitID, current, changed)
	if err != nil {
		return err
	}
	_, err = io.WriteString(r.Stdout, clibase.ColorUnifiedDiff(compactUnifiedDiff(diffText, diffCtx.Lines()), r.colorEnabled(opts)))
	return err
}

func (r Runner) workspaceDiffText(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, base BaseSnapshot, baseCommitID string, current map[string]workingFile, changed []string) (string, error) {
	if len(changed) == 0 {
		return "", nil
	}
	if conn == nil {
		var err error
		conn, err = r.dialServer(ctx, cfg.ServerAddr)
		if err != nil {
			return "", err
		}
		defer conn.Close()
	}
	repo := corev1.NewRepositoryServiceClient(conn)
	blob := corev1.NewBlobServiceClient(conn)
	cache, err := r.objectCache()
	if err != nil {
		return "", err
	}
	callCtx := authContext(ctx, cfg)
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	var prefetch []remoteReadTarget
	for _, p := range changed {
		if file, ok := base.Files[p]; ok && file.ContentHash != "" {
			if _, cachedOK, _ := readVerifiedCachedBytes(cache, file.ContentHash); !cachedOK {
				prefetch = append(prefetch, remoteReadTarget{
					Path:        p,
					ContentHash: file.ContentHash,
					Size:        file.Size,
				})
			}
		}
	}
	if len(prefetch) > 0 {
		if _, err := prefetchRemoteFilesToCache(callCtx, repo, blob, sliceRef, cache, baseCommitID, prefetch); err != nil {
			return "", err
		}
	}
	var b strings.Builder
	for _, p := range changed {
		oldFile, err := r.workspaceBaseDiffFile(callCtx, repo, blob, sliceRef, cache, base, baseCommitID, p)
		if err != nil {
			return "", err
		}
		newFile := diffutil.File{Path: p}
		if file, ok := current[p]; ok {
			data, err := readWorkingFile(file, cache)
			if err != nil {
				return "", err
			}
			newFile = diffutil.File{Path: p, Exists: true, Data: data}
		}
		b.WriteString(diffutil.UnifiedFileDiff(oldFile, newFile))
	}
	return b.String(), nil
}

func (r Runner) commitDiffText(ctx context.Context, cfg UserConfig, conn *grpc.ClientConn, oldInput, newInput string) (string, error) {
	_, _, _, diffText, err := r.commitDiff(ctx, cfg, conn, oldInput, newInput)
	return diffText, err
}

func (r Runner) commitDiff(ctx context.Context, cfg UserConfig, conn *grpc.ClientConn, oldInput, newInput string) (*corev1.Commit, *corev1.Commit, []string, string, error) {
	return r.commitDiffFiltered(ctx, cfg, conn, oldInput, newInput, WorkspaceConfig{}, false, nil)
}

func (r Runner) commitDiffFiltered(ctx context.Context, cfg UserConfig, conn *grpc.ClientConn, oldInput, newInput string, ws WorkspaceConfig, hasWS bool, pathArgs []string) (*corev1.Commit, *corev1.Commit, []string, string, error) {
	repo := corev1.NewRepositoryServiceClient(conn)
	newCommit, err := r.resolveCommit(ctx, cfg, conn, newInput, nil)
	if err != nil {
		return nil, nil, nil, "", err
	}
	var oldCommit *corev1.Commit
	explicitOld := strings.TrimSpace(oldInput) != ""
	if explicitOld {
		oldCommit, err = r.resolveCommit(ctx, cfg, conn, oldInput, nil)
		if err != nil {
			return nil, nil, nil, "", err
		}
	} else if len(newCommit.ParentIds) > 0 {
		oldCommit, err = parentCommitForDiff(authContext(ctx, cfg), repo, newCommit.ParentIds[0])
		if err != nil {
			return nil, nil, nil, "", err
		}
	}
	changed := commitChangedPaths(newCommit)
	if explicitOld {
		changed = commitDiffChangedPaths(oldCommit, newCommit)
	}
	if len(pathArgs) > 0 {
		changed = filterDiffPaths(ws, hasWS, changed, pathArgs)
	}
	callCtx := authContext(ctx, cfg)
	blob := corev1.NewBlobServiceClient(conn)
	cache, _ := r.objectCache()
	oldFiles, err := batchReadCommitDiffFiles(callCtx, repo, blob, cache, oldCommit, changed)
	if err != nil {
		return nil, nil, nil, "", err
	}
	newFiles, err := batchReadCommitDiffFiles(callCtx, repo, blob, cache, newCommit, changed)
	if err != nil {
		return nil, nil, nil, "", err
	}
	var b strings.Builder
	for _, p := range changed {
		b.WriteString(diffutil.UnifiedFileDiff(oldFiles[p], newFiles[p]))
	}
	return oldCommit, newCommit, changed, b.String(), nil
}

func (r Runner) commitDiffFile(ctx context.Context, repo corev1.RepositoryServiceClient, commit *corev1.Commit, p string) (diffutil.File, error) {
	if commit == nil || commit.Id == "" {
		return diffutil.File{Path: p}, nil
	}
	read, err := repo.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: commit.Id, Path: p})
	if grpcstatus.Code(err) == codes.NotFound {
		return diffutil.File{Path: p}, nil
	}
	if err != nil {
		return diffutil.File{}, err
	}
	return diffutil.File{Path: p, Exists: true, Data: read.Data}, nil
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

func (r Runner) workspaceBaseDiffFile(ctx context.Context, repo corev1.RepositoryServiceClient, blob corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, base BaseSnapshot, baseCommitID, p string) (diffutil.File, error) {
	var expectedHash string
	if file, ok := base.Files[p]; ok && file.ContentHash != "" {
		expectedHash = file.ContentHash
		if cache != nil && cache.Exists(file.ContentHash) {
			data, ok, err := readVerifiedCachedBytes(cache, file.ContentHash)
			if err != nil {
				return diffutil.File{}, err
			}
			if ok {
				return diffutil.File{Path: p, Exists: true, Data: data}, nil
			}
		}
		if blob != nil && sliceRef != nil {
			data, err := readBlobStreamBytes(ctx, blob, sliceRef, file.ContentHash, 0, 0)
			if err == nil {
				if _, verifyErr := putVerifiedCachedBytes(cache, p, file.ContentHash, data); verifyErr != nil {
					return diffutil.File{}, verifyErr
				}
				return diffutil.File{Path: p, Exists: true, Data: data}, nil
			}
			if grpcstatus.Code(err) != codes.NotFound && grpcstatus.Code(err) != codes.Unimplemented {
				return diffutil.File{}, err
			}
		}
	}
	data, ok, err := fetchSingleRemoteTarget(ctx, repo, blob, sliceRef, cache, baseCommitID, remoteReadTarget{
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

// parentCommitForDiff fetches the commit a diff starts from. History is shared
// by every account, so the previous commit is often another account's, which
// the server hides (NotFound or PermissionDenied). The diff only needs its id
// to read this commit's changed paths as they were, and reading those paths is
// authorized on its own, so a hidden parent becomes a commit with just its id.
func parentCommitForDiff(ctx context.Context, repo corev1.RepositoryServiceClient, parentID string) (*corev1.Commit, error) {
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
