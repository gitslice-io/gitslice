package history

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/diffutil"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// DiffAgainstOutput is the JSON payload for `gs diff --against`.
type DiffAgainstOutput struct {
	Source               string   `json:"source"`
	AgainstChangesetID   string   `json:"against_changeset_id"`
	AgainstHandle        string   `json:"against_handle,omitempty"`
	AgainstTitle         string   `json:"against_title,omitempty"`
	OverlappingPathCount int      `json:"overlapping_path_count"`
	OverlappingPaths     []string `json:"overlapping_paths"`
	OurOnlyPaths         []string `json:"our_only_paths,omitempty"`
	AgainstOnlyPaths     []string `json:"against_only_paths,omitempty"`
	Diff                 string   `json:"diff,omitempty"`
}

// RunDiffAgainst executes `gs diff [changeset] --against <other-changeset>`.
func RunDiffAgainst(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, sourceArg, againstSelector string, nameOnly, stat bool, diffCtx clibase.DiffContext) error {
	againstSelector = strings.TrimSpace(againstSelector)
	if againstSelector == "" {
		return clibase.UserError("invalid_args", "--against requires a changeset id or handle", "Usage: gs diff [changeset] --against <other-changeset>")
	}
	return app.WithSession(ctx, func(s clibase.Session) error {
		cfg := s.Config()
		conn := s.Conn()
		callCtx := s.Ctx()
		csClient := s.Changeset()
		repoClient := s.Repository()
		blobClient := s.Blob()
		cache, _ := deps.objectCache()

		otherCS, err := csClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: againstSelector})
		if err != nil {
			return err
		}
		otherPS := currentPatchset(otherCS)
		if otherPS == nil {
			return clibase.UserError("no_patchset", "target changeset "+againstSelector+" has no current patchset", "")
		}
		otherPaths := uniqueSortedStrings(otherPS.GetChangedPaths())

		var sourceLabel string
		var ourPaths []string
		var readOurFile func(p string) (diffutil.File, error)

		if strings.TrimSpace(sourceArg) != "" {
			ourCS, err := csClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: strings.TrimSpace(sourceArg)})
			if err != nil {
				return err
			}
			ourPS := currentPatchset(ourCS)
			if ourPS == nil {
				return clibase.UserError("no_patchset", "source changeset "+sourceArg+" has no current patchset", "")
			}
			sourceLabel = clibase.FirstNonEmpty(displayChangesetID(ourCS), ourCS.GetId())
			ourPaths = uniqueSortedStrings(ourPS.GetChangedPaths())
			readOurFile = func(p string) (diffutil.File, error) {
				return readPatchsetFileForDiff(callCtx, repoClient, blobClient, ourCS.GetAuthoringSlice(), ourPS, p)
			}
		} else {
			_, ws, state, werr := deps.loadLocalState(app)
			if werr != nil {
				return werr
			}
			found, lerr := deps.loadWorkspaceEdits(ctx, conn, cfg, ws, state)
			if lerr != nil {
				return lerr
			}
			sourceLabel = ws.Account + ":" + ws.Slice
			ourPaths = ChangedPathsFromEdits(found.Edits)
			// If workspace has no unstaged edits on disk, fall back to the active changeset's paths.
			if len(ourPaths) == 0 && state.CurrentChangesetID != "" {
				if activeCS, aerr := csClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID}); aerr == nil {
					if activePS := currentPatchset(activeCS); activePS != nil {
						sourceLabel = clibase.FirstNonEmpty(displayChangesetID(activeCS), activeCS.GetId())
						ourPaths = uniqueSortedStrings(activePS.GetChangedPaths())
						readOurFile = func(p string) (diffutil.File, error) {
							return readPatchsetFileForDiff(callCtx, repoClient, blobClient, activeCS.GetAuthoringSlice(), activePS, p)
						}
					}
				}
			}
			if readOurFile == nil {
				current := found.Current
				baseCommit := clibase.FirstNonEmpty(state.BaseCommitID, found.Base.CommitID, ws.BaseCommitID)
				sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
				readOurFile = func(p string) (diffutil.File, error) {
					if wf, ok := current[p]; ok {
						data, rerr := deps.readWorkingFile(wf, cache)
						if rerr != nil {
							return diffutil.File{}, rerr
						}
						return diffutil.File{Path: p, Exists: true, Data: data}, nil
					}
					return WorkspaceBaseDiffFile(callCtx, repoClient, blobClient, sliceRef, cache, found.Base, baseCommit, p)
				}
			}
		}

		ourSet := make(map[string]bool, len(ourPaths))
		for _, p := range ourPaths {
			ourSet[p] = true
		}
		otherSet := make(map[string]bool, len(otherPaths))
		for _, p := range otherPaths {
			otherSet[p] = true
		}
		var overlapping, ourOnly, againstOnly []string
		for _, p := range ourPaths {
			if otherSet[p] {
				overlapping = append(overlapping, p)
			} else {
				ourOnly = append(ourOnly, p)
			}
		}
		for _, p := range otherPaths {
			if !ourSet[p] {
				againstOnly = append(againstOnly, p)
			}
		}

		var diffBuf strings.Builder
		for _, p := range overlapping {
			theirFile, err := readPatchsetFileForDiff(callCtx, repoClient, blobClient, otherCS.GetAuthoringSlice(), otherPS, p)
			if err != nil {
				return err
			}
			ourFile, err := readOurFile(p)
			if err != nil {
				return err
			}
			diffBuf.WriteString(diffutil.UnifiedFileDiff(theirFile, ourFile))
		}
		diffText := diffBuf.String()
		againstHandle := clibase.FirstNonEmpty(displayChangesetID(otherCS), otherCS.GetId())

		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, DiffAgainstOutput{
				Source:               sourceLabel,
				AgainstChangesetID:   otherCS.GetId(),
				AgainstHandle:        againstHandle,
				AgainstTitle:         otherCS.GetTitle(),
				OverlappingPathCount: len(overlapping),
				OverlappingPaths:     clibase.NonNilStrings(overlapping),
				OurOnlyPaths:         ourOnly,
				AgainstOnlyPaths:     againstOnly,
				Diff:                 diffText,
			})
		}
		if opts.Quiet {
			return nil
		}
		color := app.ColorEnabled(opts)
		if nameOnly {
			PrintPathListColor(app.Stdout(), overlapping, color)
			return nil
		}
		fmt.Fprintf(app.Stdout(), "comparing %s against %s (%q): %d overlapping path(s) (%d ours-only, %d theirs-only)\n",
			sourceLabel, againstHandle, otherCS.GetTitle(), len(overlapping), len(ourOnly), len(againstOnly))
		if len(overlapping) == 0 {
			return nil
		}
		if stat {
			PrintUnifiedDiffStatColor(app.Stdout(), overlapping, diffText, color)
			return nil
		}
		if diffText == "" {
			fmt.Fprintln(app.Stdout(), "overlapping path(s) have identical file contents")
			return nil
		}
		return WriteDiffOutput(app.Stdout(), diffText, diffCtx, color)
	})
}

func readPatchsetFileForDiff(ctx context.Context, repo corev1.RepositoryServiceClient, blob corev1.BlobServiceClient, sliceRef *corev1.SliceRef, ps *corev1.Patchset, p string) (diffutil.File, error) {
	for i := len(ps.GetFileEdits()) - 1; i >= 0; i-- {
		edit := ps.GetFileEdits()[i]
		if edit == nil {
			continue
		}
		op := strings.ToLower(strings.TrimSpace(edit.GetOp()))
		if edit.GetPath() == p {
			switch op {
			case "delete":
				return diffutil.File{Path: p}, nil
			case "mkdir":
				return diffutil.File{Path: p}, nil
			case "copy", "rename", "move":
				if oldPath := strings.TrimSpace(edit.GetOldPath()); oldPath != "" && ps.GetBaseCommitId() != "" {
					read, err := repo.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: ps.GetBaseCommitId(), Path: oldPath})
					if grpcstatus.Code(err) == codes.NotFound {
						return diffutil.File{Path: p}, nil
					}
					if err != nil {
						return diffutil.File{}, err
					}
					return diffutil.File{Path: p, Exists: true, Data: read.GetData()}, nil
				}
			default:
				if hash := strings.TrimSpace(edit.GetContentHash()); hash != "" && blob != nil && sliceRef != nil {
					data, err := transfer.ReadBlobStreamBytes(ctx, blob, sliceRef, hash, 0, 0)
					if err == nil {
						return diffutil.File{Path: p, Exists: true, Data: data}, nil
					}
				}
			}
		}
		if (op == "rename" || op == "move") && edit.GetOldPath() == p {
			return diffutil.File{Path: p}, nil
		}
	}
	if ps.GetBaseCommitId() == "" {
		return diffutil.File{Path: p}, nil
	}
	read, err := repo.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: ps.GetBaseCommitId(), Path: p})
	if grpcstatus.Code(err) == codes.NotFound {
		return diffutil.File{Path: p}, nil
	}
	if err != nil {
		return diffutil.File{}, err
	}
	return diffutil.File{Path: p, Exists: true, Data: read.GetData()}, nil
}

func uniqueSortedStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func currentPatchset(cs *corev1.Changeset) *corev1.Patchset {
	if cs == nil || len(cs.Patchsets) == 0 {
		return nil
	}
	for _, patchset := range cs.Patchsets {
		if patchset.Id == cs.CurrentPatchsetId {
			return patchset
		}
	}
	return cs.Patchsets[len(cs.Patchsets)-1]
}

func displayChangesetID(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	return model.ShortChangesetID(cs.Id)
}
