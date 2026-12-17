package changeset

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// ApplyOutput is the structured JSON output for `gs cs apply`.
type ApplyOutput struct {
	ChangesetID   string   `json:"changeset_id"`
	PatchsetID    string   `json:"patchset_id,omitempty"`
	AppliedPaths  []string `json:"applied_paths"`
	DeletedPaths  []string `json:"deleted_paths,omitempty"`
	ExcludedPaths []string `json:"excluded_paths,omitempty"`
	MergedPaths   []string `json:"merged_paths,omitempty"`
	ConflictPaths []string `json:"conflict_paths,omitempty"`
	ThreeWay      bool     `json:"three_way,omitempty"`
}

func newCSApplyCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var exclude []string
	threeWay := false
	patchset := ""
	cmd := &cobra.Command{
		Use:   "apply <changeset>",
		Short: "Apply a changeset's patchset onto the current workspace",
		Long: "Fetch a changeset's patchset from the server and apply its file edits onto the\n" +
			"current workspace, automatically mapping depot paths to the workspace's slice\n" +
			"root while rejecting path traversal and out-of-slice paths.\n\n" +
			"By default, apply refuses to overwrite files whose local content diverges from\n" +
			"the patchset base (leaving the workspace untouched). Pass --3way to perform a\n" +
			"3-way line merge and write conflict markers on overlapping edits. Pass\n" +
			"--exclude <glob> (repeatable) to skip matching paths.",
		Args: clibase.ExactArgs(1, "gs cs apply <changeset> [--patchset n|id] [--exclude glob]... [--3way]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunChangesetApply(app, deps, cmd.Context(), *opts, args[0], patchset, exclude, threeWay)
		},
	}
	cmd.Flags().StringArrayVar(&exclude, "exclude", nil, "exclude matching path or glob from being applied (repeatable)")
	cmd.Flags().BoolVar(&threeWay, "3way", false, "attempt a 3-way merge when local files diverge from the patchset base")
	cmd.Flags().StringVar(&patchset, "patchset", "", "patchset number, handle, or id to apply (defaults to current patchset)")
	clibase.WithSchemaOutput[ApplyOutput](cmd)
	return cmd
}

type applyActionKind int

const (
	applyActionWrite applyActionKind = iota + 1
	applyActionDelete
	applyActionMkdir
)

type applyAction struct {
	kind applyActionKind
	rel  string
	data []byte
	mode uint32
}

type localFileState struct {
	exists bool
	data   []byte
	hash   string
	mode   uint32
}

type baseFileState struct {
	known  bool
	exists bool
	data   []byte
	hash   string
	mode   uint32
}

// RunChangesetApply fetches requestedID's target patchset from the server and
// applies its edits onto the current workspace.
func RunChangesetApply(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	requestedID string,
	patchsetSelector string,
	rawExclude []string,
	threeWay bool,
) error {
	excludePatterns, err := ValidateExcludePatterns(rawExclude)
	if err != nil {
		return err
	}
	root, err := deps.workspaceRoot(app)
	if err != nil {
		return err
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return err
	}
	cache, err := deps.objectCache()
	if err != nil {
		return err
	}
	wsBase, _ := deps.readBaseSnapshot(app)

	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.GetChangeset(target.ChangesetID)
		if err != nil {
			return err
		}
		ps, err := selectPatchsetForApply(cs, patchsetSelector)
		if err != nil {
			return err
		}
		label := clibase.FirstNonEmpty(DisplayChangesetID(cs), model.ShortChangesetID(cs.GetId()), cs.GetId())
		out := ApplyOutput{
			ChangesetID:  cs.GetId(),
			PatchsetID:   ps.GetId(),
			AppliedPaths: []string{},
			ThreeWay:     threeWay,
		}
		edits := ps.GetFileEdits()
		if len(edits) == 0 {
			return writeApplyOutput(app, opts, label, out)
		}

		// Pre-flight pass 1: strictly validate ALL paths before reading blobs or
		// touching disk. Path traversal and reserved .gs segments are ALWAYS
		// rejected even if --exclude would match them.
		type validatedEdit struct {
			edit       *corev1.FileEdit
			op         string
			depotPath  string
			relPath    string
			oldDepot   string
			oldRelPath string
		}
		planned := make([]validatedEdit, 0, len(edits))
		excludedSet := map[string]struct{}{}
		for _, edit := range edits {
			if edit == nil {
				continue
			}
			op := normalizeApplyOp(edit.GetOp())
			depotPath, err := validateApplyDepotPath(edit.GetPath())
			if err != nil {
				return err
			}
			var oldDepot string
			if op == "rename" || op == "copy" || strings.TrimSpace(edit.GetOldPath()) != "" {
				if strings.TrimSpace(edit.GetOldPath()) != "" {
					oldDepot, err = validateApplyDepotPath(edit.GetOldPath())
					if err != nil {
						return err
					}
				}
			}

			if len(excludePatterns) > 0 {
				if worktree.MatchesAnyWorkspaceGlob(ws, depotPath, excludePatterns) ||
					(oldDepot != "" && worktree.MatchesAnyWorkspaceGlob(ws, oldDepot, excludePatterns)) {
					excludedSet[depotPath] = struct{}{}
					if oldDepot != "" {
						excludedSet[oldDepot] = struct{}{}
					}
					continue
				}
			}

			relPath, err := mapApplyDepotPathToWorkspace(ws, depotPath)
			if err != nil {
				return err
			}
			var oldRel string
			if oldDepot != "" {
				oldRel, err = mapApplyDepotPathToWorkspace(ws, oldDepot)
				if err != nil {
					return err
				}
			}
			planned = append(planned, validatedEdit{
				edit:       edit,
				op:         op,
				depotPath:  depotPath,
				relPath:    relPath,
				oldDepot:   oldDepot,
				oldRelPath: oldRel,
			})
		}

		// Pre-flight pass 2: resolve blobs, check local workspace state, perform
		// 3-way merges in memory, and detect any strict conflicts BEFORE writing
		// any file to disk.
		pathBases := make(map[string]*corev1.PathBase, len(ps.GetPathBases()))
		for _, pb := range ps.GetPathBases() {
			if pb == nil || strings.TrimSpace(pb.GetPath()) == "" {
				continue
			}
			if cleaned, cerr := validateApplyDepotPath(pb.GetPath()); cerr == nil {
				pathBases[cleaned] = pb
			}
		}

		fetcher := applyBlobFetcher{
			ctx:         s.Ctx(),
			blob:        corev1.NewBlobServiceClient(s.Conn()),
			repo:        s.Repository(),
			cache:       cache,
			sourceSlice: cs.GetAuthoringSlice(),
			wsSlice:     &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
			commitID:    cs.GetCommitId(),
			baseCommit:  clibase.FirstNonEmpty(ps.GetBaseCommitId(), cs.GetBaseCommitId()),
			pathBases:   pathBases,
			wsBase:      wsBase,
		}

		var actions []applyAction
		var strictConflicts []string
		appliedSet := map[string]struct{}{}
		deletedSet := map[string]struct{}{}
		mergedSet := map[string]struct{}{}
		conflictSet := map[string]struct{}{}

		// Track in-plan state per relative path in case a patchset edits the same
		// path twice (e.g. delete then add, or rename then update).
		virtualLocal := map[string]localFileState{}
		getLocal := func(rel string) (localFileState, error) {
			if st, ok := virtualLocal[rel]; ok {
				return st, nil
			}
			st, err := readLocalConfinedState(root, rel)
			if err != nil {
				return localFileState{}, err
			}
			virtualLocal[rel] = st
			return st, nil
		}

		planUpsert := func(depotPath, relPath string, theirBytes []byte, theirMode uint32) error {
			theirMode = worktree.NormalizedSnapshotMode(theirMode)
			theirHash := objectid.RawContentHash(theirBytes)

			local, err := getLocal(relPath)
			if err != nil {
				return err
			}

			// Already identical on disk.
			if local.exists && local.hash == theirHash && worktree.SameWorkspaceMode(theirMode, local.mode) {
				return nil
			}

			baseState, err := fetcher.readBase(depotPath)
			if err != nil {
				return err
			}

			localCleanVsWSBase := localMatchesBaseSnapshot(wsBase, depotPath, local)
			cleanApply := false
			switch {
			case baseState.known:
				cleanApply = local.exists == baseState.exists && (!local.exists || local.hash == baseState.hash)
			case !local.exists:
				cleanApply = true
			case localCleanVsWSBase:
				cleanApply = true
			}

			// Mode-only change with matching content applies cleanly.
			if local.exists && local.hash == theirHash {
				cleanApply = true
			}

			if cleanApply {
				actions = append(actions, applyAction{
					kind: applyActionWrite,
					rel:  relPath,
					data: theirBytes,
					mode: theirMode,
				})
				virtualLocal[relPath] = localFileState{exists: true, data: theirBytes, hash: theirHash, mode: theirMode}
				appliedSet[depotPath] = struct{}{}
				return nil
			}

			if !threeWay {
				strictConflicts = append(strictConflicts, depotPath)
				return nil
			}

			// --3way merge fallback.
			mergedMode := mergeApplyMode(baseState.mode, local.mode, theirMode)
			if local.exists &&
				!workspace.IsSymlinkMode(local.mode) &&
				!workspace.IsSymlinkMode(theirMode) &&
				worktree.IsTextConflictSide(baseState.data, baseState.exists) &&
				worktree.IsTextConflictSide(local.data, true) &&
				worktree.IsTextConflictSide(theirBytes, true) {
				if merged, ok := workspace.MergeTextLines(baseState.data, local.data, theirBytes); ok {
					actions = append(actions, applyAction{
						kind: applyActionWrite,
						rel:  relPath,
						data: merged,
						mode: mergedMode,
					})
					virtualLocal[relPath] = localFileState{
						exists: true,
						data:   merged,
						hash:   objectid.RawContentHash(merged),
						mode:   mergedMode,
					}
					appliedSet[depotPath] = struct{}{}
					mergedSet[depotPath] = struct{}{}
					return nil
				}
				conflictBytes := formatApplyConflictMarkers(label, local.data, true, baseState.data, baseState.exists, theirBytes, true)
				actions = append(actions, applyAction{
					kind: applyActionWrite,
					rel:  relPath,
					data: conflictBytes,
					mode: mergedMode,
				})
				virtualLocal[relPath] = localFileState{
					exists: true,
					data:   conflictBytes,
					hash:   objectid.RawContentHash(conflictBytes),
					mode:   mergedMode,
				}
				conflictSet[depotPath] = struct{}{}
				return nil
			}

			// Delete/modify conflict on a text file: materialize markers so the user can resolve.
			if !local.exists && baseState.exists &&
				!workspace.IsSymlinkMode(theirMode) &&
				worktree.IsTextConflictSide(baseState.data, true) &&
				worktree.IsTextConflictSide(theirBytes, true) {
				conflictBytes := formatApplyConflictMarkers(label, nil, false, baseState.data, true, theirBytes, true)
				actions = append(actions, applyAction{
					kind: applyActionWrite,
					rel:  relPath,
					data: conflictBytes,
					mode: mergedMode,
				})
				virtualLocal[relPath] = localFileState{
					exists: true,
					data:   conflictBytes,
					hash:   objectid.RawContentHash(conflictBytes),
					mode:   mergedMode,
				}
				conflictSet[depotPath] = struct{}{}
				return nil
			}

			// Binary or symlink conflict: preserve local file untouched and report conflict.
			conflictSet[depotPath] = struct{}{}
			return nil
		}

		planDelete := func(depotPath, relPath string) error {
			local, err := getLocal(relPath)
			if err != nil {
				return err
			}
			if !local.exists {
				return nil
			}
			baseState, err := fetcher.readBase(depotPath)
			if err != nil {
				return err
			}
			cleanDelete := false
			switch {
			case baseState.known:
				cleanDelete = baseState.exists && local.hash == baseState.hash
			default:
				cleanDelete = localMatchesBaseSnapshot(wsBase, depotPath, local)
			}
			if cleanDelete {
				actions = append(actions, applyAction{
					kind: applyActionDelete,
					rel:  relPath,
				})
				virtualLocal[relPath] = localFileState{exists: false}
				deletedSet[depotPath] = struct{}{}
				return nil
			}
			if !threeWay {
				strictConflicts = append(strictConflicts, depotPath)
				return nil
			}
			// Modify/delete conflict: materialize markers for text files, else keep local.
			if !workspace.IsSymlinkMode(local.mode) &&
				worktree.IsTextConflictSide(baseState.data, baseState.exists) &&
				worktree.IsTextConflictSide(local.data, true) {
				conflictBytes := formatApplyConflictMarkers(label, local.data, true, baseState.data, baseState.exists, nil, false)
				actions = append(actions, applyAction{
					kind: applyActionWrite,
					rel:  relPath,
					data: conflictBytes,
					mode: worktree.NormalizedSnapshotMode(local.mode),
				})
				virtualLocal[relPath] = localFileState{
					exists: true,
					data:   conflictBytes,
					hash:   objectid.RawContentHash(conflictBytes),
					mode:   worktree.NormalizedSnapshotMode(local.mode),
				}
			}
			conflictSet[depotPath] = struct{}{}
			return nil
		}

		for _, item := range planned {
			switch item.op {
			case "mkdir":
				actions = append(actions, applyAction{kind: applyActionMkdir, rel: item.relPath})
				appliedSet[item.depotPath] = struct{}{}
			case "delete":
				if err := planDelete(item.depotPath, item.relPath); err != nil {
					return err
				}
			case "rename":
				if item.oldDepot == "" || item.oldRelPath == "" {
					return clibase.UserError("invalid_patchset", fmt.Sprintf("rename edit for %s is missing old_path", item.depotPath), "")
				}
				var data []byte
				mode := item.edit.GetMode()
				if strings.TrimSpace(item.edit.GetContentHash()) != "" {
					var ferr error
					data, ferr = fetcher.readIncoming(item.depotPath, item.edit.GetContentHash())
					if ferr != nil {
						return ferr
					}
				} else {
					oldLocal, lerr := getLocal(item.oldRelPath)
					if lerr != nil {
						return lerr
					}
					if oldLocal.exists {
						data = oldLocal.data
						if mode == 0 {
							mode = oldLocal.mode
						}
					} else {
						oldBase, berr := fetcher.readBase(item.oldDepot)
						if berr != nil {
							return berr
						}
						if !oldBase.exists {
							return clibase.UserError("apply_source_missing", fmt.Sprintf("cannot rename missing source %s", item.oldDepot), "")
						}
						data = oldBase.data
						if mode == 0 {
							mode = oldBase.mode
						}
					}
				}
				if err := planUpsert(item.depotPath, item.relPath, data, mode); err != nil {
					return err
				}
				if item.oldRelPath != item.relPath {
					if err := planDelete(item.oldDepot, item.oldRelPath); err != nil {
						return err
					}
				}
			case "copy":
				if item.oldDepot == "" || item.oldRelPath == "" {
					return clibase.UserError("invalid_patchset", fmt.Sprintf("copy edit for %s is missing old_path", item.depotPath), "")
				}
				var data []byte
				mode := item.edit.GetMode()
				if strings.TrimSpace(item.edit.GetContentHash()) != "" {
					var ferr error
					data, ferr = fetcher.readIncoming(item.depotPath, item.edit.GetContentHash())
					if ferr != nil {
						return ferr
					}
				} else {
					oldLocal, lerr := getLocal(item.oldRelPath)
					if lerr != nil {
						return lerr
					}
					if oldLocal.exists {
						data = oldLocal.data
						if mode == 0 {
							mode = oldLocal.mode
						}
					} else {
						oldBase, berr := fetcher.readBase(item.oldDepot)
						if berr != nil {
							return berr
						}
						if !oldBase.exists {
							return clibase.UserError("apply_source_missing", fmt.Sprintf("cannot copy missing source %s", item.oldDepot), "")
						}
						data = oldBase.data
						if mode == 0 {
							mode = oldBase.mode
						}
					}
				}
				if err := planUpsert(item.depotPath, item.relPath, data, mode); err != nil {
					return err
				}
			default:
				// upsert / add / update
				if strings.TrimSpace(item.edit.GetContentHash()) == "" {
					return clibase.UserError("invalid_patchset", fmt.Sprintf("patchset edit for %s has no content hash", item.depotPath), "")
				}
				theirBytes, ferr := fetcher.readIncoming(item.depotPath, item.edit.GetContentHash())
				if ferr != nil {
					return ferr
				}
				if err := planUpsert(item.depotPath, item.relPath, theirBytes, item.edit.GetMode()); err != nil {
					return err
				}
			}
		}

		if !threeWay && len(strictConflicts) > 0 {
			strictConflicts = sortedUniqueStrings(strictConflicts)
			return clibase.UserError(
				"apply_conflict",
				fmt.Sprintf("cannot apply cleanly to %d diverged path(s): %s", len(strictConflicts), strings.Join(strictConflicts, ", ")),
				"Re-run with --3way to attempt a 3-way merge, or pass --exclude <glob> to skip conflicting paths.",
			)
		}

		// Commit pass: execute confined filesystem operations.
		for _, act := range actions {
			switch act.kind {
			case applyActionMkdir:
				if _, err := workspace.EnsureConfinedDir(root, act.rel); err != nil {
					return worktree.TranslateWorkspaceError(err)
				}
			case applyActionWrite:
				if _, _, err := workspace.WriteConfinedFile(root, act.rel, act.mode, bytes.NewReader(act.data)); err != nil {
					return worktree.TranslateWorkspaceError(err)
				}
			case applyActionDelete:
				if err := workspace.RemoveConfinedFile(root, act.rel); err != nil {
					return worktree.TranslateWorkspaceError(err)
				}
			}
		}

		out.AppliedPaths = sortedKeys(appliedSet)
		if out.AppliedPaths == nil {
			out.AppliedPaths = []string{}
		}
		out.DeletedPaths = sortedKeys(deletedSet)
		out.ExcludedPaths = sortedKeys(excludedSet)
		out.MergedPaths = sortedKeys(mergedSet)
		out.ConflictPaths = sortedKeys(conflictSet)

		if err := writeApplyOutput(app, opts, label, out); err != nil {
			return err
		}
		if len(out.ConflictPaths) > 0 {
			return clibase.UserError(
				"apply_conflicts",
				fmt.Sprintf("apply left %d path(s) with conflict markers", len(out.ConflictPaths)),
				"Resolve the conflict markers in the listed files.",
			)
		}
		return nil
	})
}

func selectPatchsetForApply(cs *corev1.Changeset, selector string) (*corev1.Patchset, error) {
	if cs == nil {
		return nil, clibase.UserError("not_found", "changeset not found", "")
	}
	selector = strings.TrimSpace(selector)
	if selector == "" {
		ps := CurrentPatchset(cs)
		if ps == nil {
			return nil, clibase.UserError("empty_changeset", "changeset has no patchsets to apply", "")
		}
		return ps, nil
	}
	trimmedNum := strings.TrimPrefix(strings.ToLower(selector), "v")
	wantNum, numErr := strconv.ParseInt(trimmedNum, 10, 64)
	for _, ps := range cs.GetPatchsets() {
		if ps == nil {
			continue
		}
		if ps.GetId() == selector || (ps.GetHandle() != "" && strings.EqualFold(ps.GetHandle(), selector)) {
			return ps, nil
		}
		if numErr == nil && wantNum > 0 && ps.GetNumber() == wantNum {
			return ps, nil
		}
	}
	return nil, clibase.UserError("patchset_not_found", fmt.Sprintf("patchset %q not found on changeset %s", selector, cs.GetId()), "Run 'gs cs versions <changeset>' to list available patchsets.")
}

func normalizeApplyOp(op string) string {
	switch strings.ToLower(strings.TrimSpace(op)) {
	case "", "add", "update", "upsert":
		return "upsert"
	case "delete", "remove":
		return "delete"
	case "mkdir":
		return "mkdir"
	case "rename", "move":
		return "rename"
	case "copy":
		return "copy"
	default:
		return strings.ToLower(strings.TrimSpace(op))
	}
}

// validateApplyDepotPath strictly validates a raw depot path from a server
// patchset BEFORE path.Clean or --exclude filtering so traversal segments
// ("..", "."), backslashes, NUL bytes, Windows drive letters, and reserved
// ".gs" segments are always rejected.
func validateApplyDepotPath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", clibase.UserError("invalid_path", fmt.Sprintf("refusing invalid patchset path %q", raw), "")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed != raw || trimmed == "" {
		return "", clibase.UserError("invalid_path", fmt.Sprintf("refusing invalid patchset path %q", raw), "")
	}
	if strings.Contains(trimmed, "\\") {
		return "", clibase.UserError("invalid_path", fmt.Sprintf("refusing path with backslash %q", raw), "")
	}
	// Accept canonical "/account/..." or depot "//account/..." prefixes, then
	// reject any remaining empty, ".", "..", or ".gs" segments strictly.
	body := trimmed
	if strings.HasPrefix(body, "//") {
		body = strings.TrimPrefix(body, "//")
	} else {
		body = strings.TrimPrefix(body, "/")
	}
	if body == "" {
		return "", clibase.UserError("invalid_path", fmt.Sprintf("refusing empty patchset path %q", raw), "")
	}
	if len(body) >= 2 && body[1] == ':' {
		return "", clibase.UserError("invalid_path", fmt.Sprintf("refusing path with volume prefix %q", raw), "")
	}
	segs := strings.Split(body, "/")
	for _, seg := range segs {
		switch seg {
		case "", ".", "..":
			return "", clibase.UserError("invalid_path", fmt.Sprintf("refusing path traversal or malformed path %q", raw), "")
		case ".gs":
			return "", clibase.UserError("reserved_path", fmt.Sprintf("refusing reserved .gs path %q", raw), "")
		}
	}
	return "/" + strings.Join(segs, "/"), nil
}

// mapApplyDepotPathToWorkspace verifies canonicalDepotPath lies strictly inside
// ws.IncludedPaths and maps it to a validated workspace-relative slash path.
func mapApplyDepotPathToWorkspace(ws workspace.Config, canonicalDepotPath string) (string, error) {
	if len(ws.IncludedPaths) == 0 {
		return "", clibase.UserError("outside_slice", "workspace has no included paths", "Run gs init <slice|account/slice>.")
	}
	if !paths.InAnyPrefix(ws.IncludedPaths, canonicalDepotPath) {
		return "", clibase.UserError(
			"outside_slice",
			fmt.Sprintf("refusing to apply out-of-slice path %s", clibase.FormatDepotPath(canonicalDepotPath)),
			"Apply inside a workspace covering this path, or pass --exclude <glob> to skip it.",
		)
	}
	rel, err := worktree.RelPath(ws, canonicalDepotPath)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(rel) == "" {
		return "", clibase.UserError("invalid_path", fmt.Sprintf("refusing to apply directly onto slice root %s", clibase.FormatDepotPath(canonicalDepotPath)), "")
	}
	if _, err := workspace.CleanConfinedRelPath(rel); err != nil {
		return "", worktree.TranslateWorkspaceError(err)
	}
	return rel, nil
}

func readLocalConfinedState(root, rel string) (localFileState, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return localFileState{}, err
	}
	osRel, err := workspace.CleanConfinedRelPath(rel)
	if err != nil {
		return localFileState{}, worktree.TranslateWorkspaceError(err)
	}
	osRoot, err := os.OpenRoot(absRoot)
	if err != nil {
		return localFileState{}, err
	}
	defer osRoot.Close()

	parentRel := filepath.Dir(osRel)
	if parentRel != "." {
		if err := workspace.EnsureNoAncestorSymlinksInRoot(osRoot, parentRel); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return localFileState{exists: false}, nil
			}
			return localFileState{}, worktree.TranslateWorkspaceError(err)
		}
	}
	info, err := osRoot.Lstat(osRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return localFileState{exists: false}, nil
		}
		return localFileState{}, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		absTarget := filepath.Join(absRoot, osRel)
		link, lerr := os.Readlink(absTarget)
		if lerr != nil {
			return localFileState{}, lerr
		}
		if !workspace.IsSafeRelativeSymlink(absRoot, absTarget, link) {
			return localFileState{}, clibase.UserError("unsafe_symlink", fmt.Sprintf("refusing to read unsafe symlink %q", rel), "")
		}
		data := []byte(link)
		return localFileState{
			exists: true,
			data:   data,
			hash:   objectid.RawContentHash(data),
			mode:   0o120000,
		}, nil
	}
	if info.IsDir() {
		return localFileState{}, clibase.UserError("path_is_directory", fmt.Sprintf("cannot apply file over existing directory %q", rel), "")
	}
	f, err := osRoot.Open(osRel)
	if err != nil {
		return localFileState{}, err
	}
	data, readErr := io.ReadAll(f)
	closeErr := f.Close()
	if readErr != nil {
		return localFileState{}, readErr
	}
	if closeErr != nil {
		return localFileState{}, closeErr
	}
	mode := uint32(0o100644)
	if info.Mode().Perm()&0o111 != 0 {
		mode = 0o100755
	}
	return localFileState{
		exists: true,
		data:   data,
		hash:   objectid.RawContentHash(data),
		mode:   mode,
	}, nil
}

type applyBlobFetcher struct {
	ctx         context.Context
	blob        corev1.BlobServiceClient
	repo        corev1.RepositoryServiceClient
	cache       *clientcache.ObjectCache
	sourceSlice *corev1.SliceRef
	wsSlice     *corev1.SliceRef
	commitID    string
	baseCommit  string
	pathBases   map[string]*corev1.PathBase
	wsBase      workspace.BaseSnapshot
}

func (f applyBlobFetcher) readContentHash(contentHash string) ([]byte, bool, error) {
	contentHash = strings.TrimSpace(contentHash)
	if contentHash == "" {
		return nil, false, nil
	}
	if f.cache != nil && f.cache.Exists(contentHash) {
		data, err := f.cache.Read(contentHash)
		if err != nil {
			return nil, false, err
		}
		if got := objectid.RawContentHash(data); got != contentHash {
			return nil, false, fmt.Errorf("cached content hash mismatch: got %s, want %s", got, contentHash)
		}
		return data, true, nil
	}
	if f.blob == nil {
		return nil, false, nil
	}
	var slicesToTry []*corev1.SliceRef
	if f.sourceSlice != nil && strings.TrimSpace(f.sourceSlice.GetAccount()) != "" && strings.TrimSpace(f.sourceSlice.GetSlice()) != "" {
		slicesToTry = append(slicesToTry, f.sourceSlice)
	}
	if f.wsSlice != nil && strings.TrimSpace(f.wsSlice.GetAccount()) != "" && strings.TrimSpace(f.wsSlice.GetSlice()) != "" {
		same := len(slicesToTry) > 0 &&
			slicesToTry[0].GetAccount() == f.wsSlice.GetAccount() &&
			slicesToTry[0].GetSlice() == f.wsSlice.GetSlice()
		if !same {
			slicesToTry = append(slicesToTry, f.wsSlice)
		}
	}
	var lastErr error
	for _, ref := range slicesToTry {
		data, err := transfer.ReadBlobStreamBytes(f.ctx, f.blob, ref, contentHash, 0, 0)
		if err == nil {
			if got := objectid.RawContentHash(data); got != contentHash {
				return nil, false, fmt.Errorf("remote blob content hash mismatch: got %s, want %s", got, contentHash)
			}
			if f.cache != nil {
				_, _ = f.cache.PutBytes(data)
			}
			return data, true, nil
		}
		if grpcstatus.Code(err) == codes.NotFound {
			lastErr = nil
			continue
		}
		lastErr = err
	}
	return nil, false, lastErr
}

func (f applyBlobFetcher) readIncoming(depotPath, contentHash string) ([]byte, error) {
	data, ok, err := f.readContentHash(contentHash)
	if err != nil {
		return nil, err
	}
	if ok {
		return data, nil
	}
	// Fallback for submitted changesets whose blobs are readable via ReadFile.
	if f.repo != nil && strings.TrimSpace(f.commitID) != "" {
		res, rerr := f.repo.ReadFile(f.ctx, &corev1.ReadFileRequest{
			CommitId: f.commitID,
			Path:     depotPath,
		})
		if rerr == nil {
			if contentHash != "" {
				if got := objectid.RawContentHash(res.GetData()); got != contentHash {
					return nil, fmt.Errorf("remote file content hash mismatch for %s: got %s, want %s", depotPath, got, contentHash)
				}
			}
			if f.cache != nil {
				_, _ = f.cache.PutBytes(res.GetData())
			}
			return res.GetData(), nil
		}
	}
	return nil, clibase.UserError("blob_unavailable", fmt.Sprintf("could not fetch blob %s for %s", contentHash, depotPath), "Ensure you have read access to the changeset's slice and try again.")
}

func (f applyBlobFetcher) readBase(depotPath string) (baseFileState, error) {
	if pb, ok := f.pathBases[depotPath]; ok && pb != nil {
		if !pb.GetExists() {
			return baseFileState{known: true, exists: false}, nil
		}
		if hash := strings.TrimSpace(pb.GetContentHash()); hash != "" {
			if data, found, err := f.readContentHash(hash); err != nil {
				return baseFileState{}, err
			} else if found {
				return baseFileState{
					known:  true,
					exists: true,
					data:   data,
					hash:   hash,
					mode:   worktree.NormalizedSnapshotMode(pb.GetMode()),
				}, nil
			}
		}
		baseCommit := clibase.FirstNonEmpty(pb.GetBaseCommitId(), f.baseCommit)
		if f.repo != nil && baseCommit != "" {
			res, err := f.repo.ReadFile(f.ctx, &corev1.ReadFileRequest{CommitId: baseCommit, Path: depotPath})
			if grpcstatus.Code(err) == codes.NotFound {
				return baseFileState{known: true, exists: false}, nil
			}
			if err != nil {
				return baseFileState{}, err
			}
			data := res.GetData()
			if f.cache != nil {
				_, _ = f.cache.PutBytes(data)
			}
			return baseFileState{
				known:  true,
				exists: true,
				data:   data,
				hash:   objectid.RawContentHash(data),
				mode:   worktree.NormalizedSnapshotMode(pb.GetMode()),
			}, nil
		}
	}

	if f.repo != nil && strings.TrimSpace(f.baseCommit) != "" {
		res, err := f.repo.ReadFile(f.ctx, &corev1.ReadFileRequest{CommitId: f.baseCommit, Path: depotPath})
		if grpcstatus.Code(err) == codes.NotFound {
			return baseFileState{known: true, exists: false}, nil
		}
		if err == nil {
			data := res.GetData()
			if f.cache != nil {
				_, _ = f.cache.PutBytes(data)
			}
			return baseFileState{
				known:  true,
				exists: true,
				data:   data,
				hash:   objectid.RawContentHash(data),
				mode:   0o100644,
			}, nil
		}
		if grpcstatus.Code(err) != codes.Unimplemented {
			return baseFileState{}, err
		}
	}

	// Fallback to workspace base snapshot when patchset has no PathBases or BaseCommitId.
	if bf, ok := f.wsBase.Files[depotPath]; ok && bf.ContentHash != "" {
		if data, found, err := f.readContentHash(bf.ContentHash); err == nil && found {
			return baseFileState{
				known:  false,
				exists: true,
				data:   data,
				hash:   bf.ContentHash,
				mode:   worktree.NormalizedSnapshotMode(bf.Mode),
			}, nil
		}
	}
	return baseFileState{known: false, exists: false}, nil
}

func localMatchesBaseSnapshot(wsBase workspace.BaseSnapshot, depotPath string, local localFileState) bool {
	bf, ok := wsBase.Files[depotPath]
	if !ok {
		return !local.exists
	}
	if !local.exists {
		return false
	}
	return bf.ContentHash == local.hash && worktree.SameWorkspaceMode(bf.Mode, local.mode)
}

func mergeApplyMode(baseMode, localMode, theirMode uint32) uint32 {
	baseNorm := worktree.NormalizedSnapshotMode(baseMode)
	localNorm := worktree.NormalizedSnapshotMode(localMode)
	theirNorm := worktree.NormalizedSnapshotMode(theirMode)
	if localMode == 0 {
		return theirNorm
	}
	if theirMode == 0 {
		return localNorm
	}
	if baseMode != 0 && localNorm == baseNorm {
		return theirNorm
	}
	if baseMode != 0 && theirNorm == baseNorm {
		return localNorm
	}
	return theirNorm
}

func formatApplyConflictMarkers(label string, localData []byte, localExists bool, baseData []byte, baseExists bool, theirData []byte, theirExists bool) []byte {
	sideText := func(missingNote string, data []byte, exists bool) string {
		if !exists {
			return missingNote + "\n"
		}
		text := string(data)
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		return text
	}
	var b strings.Builder
	b.WriteString("<<<<<<< local\n")
	b.WriteString(sideText("(deleted locally)", localData, localExists))
	b.WriteString("||||||| base\n")
	b.WriteString(sideText("(absent in base)", baseData, baseExists))
	b.WriteString("=======\n")
	b.WriteString(sideText(fmt.Sprintf("(deleted in changeset %s)", label), theirData, theirExists))
	b.WriteString(">>>>>>> changeset ")
	b.WriteString(label)
	b.WriteString("\n")
	return []byte(b.String())
}

func writeApplyOutput(app clibase.App, opts clibase.Options, label string, out ApplyOutput) error {
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	stdout := app.Stdout()
	if len(out.AppliedPaths) == 0 && len(out.DeletedPaths) == 0 && len(out.ConflictPaths) == 0 {
		fmt.Fprintf(stdout, "applied changeset %s (no changes)\n", label)
		if len(out.ExcludedPaths) > 0 {
			fmt.Fprintf(stdout, "excluded %d path(s)\n", len(out.ExcludedPaths))
		}
		return nil
	}
	fmt.Fprintf(stdout, "applied changeset %s\n", label)
	if len(out.AppliedPaths) > 0 {
		fmt.Fprintf(stdout, "applied %d path(s)\n", len(out.AppliedPaths))
	}
	if len(out.DeletedPaths) > 0 {
		fmt.Fprintf(stdout, "deleted %d path(s)\n", len(out.DeletedPaths))
	}
	if len(out.MergedPaths) > 0 {
		fmt.Fprintf(stdout, "merged %d path(s) (3-way)\n", len(out.MergedPaths))
	}
	if len(out.ExcludedPaths) > 0 {
		fmt.Fprintf(stdout, "excluded %d path(s)\n", len(out.ExcludedPaths))
	}
	if len(out.ConflictPaths) > 0 {
		fmt.Fprintf(stdout, "conflicts: %d path(s)\n", len(out.ConflictPaths))
		for _, p := range out.ConflictPaths {
			fmt.Fprintf(stdout, "  %s\n", p)
		}
	}
	return nil
}

func sortedKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedUniqueStrings(in []string) []string {
	set := make(map[string]struct{}, len(in))
	for _, item := range in {
		set[item] = struct{}{}
	}
	return sortedKeys(set)
}
