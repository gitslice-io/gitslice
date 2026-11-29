package cli

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"gitslice.io/gitslice/internal/cli/clibase"
	"gitslice.io/gitslice/internal/diffutil"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type diffAgainstOutput struct {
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

func (r Runner) runDiffAgainst(ctx context.Context, opts commandOptions, sourceArg, againstSelector string, nameOnly, stat bool, diffCtx diffContextOption) error {
	againstSelector = strings.TrimSpace(againstSelector)
	if againstSelector == "" {
		return userError("invalid_args", "--against requires a changeset id or handle", "Usage: gs diff [changeset] --against <other-changeset>")
	}
	cfg, err := r.readUserConfig()
	if err != nil {
		return err
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := authContext(ctx, cfg)
	csClient := corev1.NewChangesetServiceClient(conn)
	repoClient := corev1.NewRepositoryServiceClient(conn)
	blobClient := corev1.NewBlobServiceClient(conn)
	cache, _ := r.objectCache()

	otherCS, err := csClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: againstSelector})
	if err != nil {
		return err
	}
	otherPS := currentPatchset(otherCS)
	if otherPS == nil {
		return userError("no_patchset", "target changeset "+againstSelector+" has no current patchset", "")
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
			return userError("no_patchset", "source changeset "+sourceArg+" has no current patchset", "")
		}
		sourceLabel = firstNonEmpty(displayChangesetID(ourCS), ourCS.GetId())
		ourPaths = uniqueSortedStrings(ourPS.GetChangedPaths())
		readOurFile = func(p string) (diffutil.File, error) {
			return readPatchsetFileForDiff(callCtx, repoClient, blobClient, ourCS.GetAuthoringSlice(), ourPS, p)
		}
	} else {
		_, ws, state, werr := r.loadLocalState()
		if werr != nil {
			return werr
		}
		found, lerr := r.loadWorkspaceEdits(ctx, conn, cfg, ws, state)
		if lerr != nil {
			return lerr
		}
		sourceLabel = ws.Account + ":" + ws.Slice
		ourPaths = changedPathsFromEdits(found.edits)
		// If workspace has no unstaged edits on disk, fall back to the active changeset's paths.
		if len(ourPaths) == 0 && state.CurrentChangesetID != "" {
			if activeCS, aerr := csClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID}); aerr == nil {
				if activePS := currentPatchset(activeCS); activePS != nil {
					sourceLabel = firstNonEmpty(displayChangesetID(activeCS), activeCS.GetId())
					ourPaths = uniqueSortedStrings(activePS.GetChangedPaths())
					readOurFile = func(p string) (diffutil.File, error) {
						return readPatchsetFileForDiff(callCtx, repoClient, blobClient, activeCS.GetAuthoringSlice(), activePS, p)
					}
				}
			}
		}
		if readOurFile == nil {
			current := found.current
			baseCommit := firstNonEmpty(state.BaseCommitID, found.base.CommitID, ws.BaseCommitID)
			sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
			readOurFile = func(p string) (diffutil.File, error) {
				if wf, ok := current[p]; ok {
					data, rerr := readWorkingFile(wf, cache)
					if rerr != nil {
						return diffutil.File{}, rerr
					}
					return diffutil.File{Path: p, Exists: true, Data: data}, nil
				}
				return r.workspaceBaseDiffFile(callCtx, repoClient, blobClient, sliceRef, cache, found.base, baseCommit, p)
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
	againstHandle := firstNonEmpty(displayChangesetID(otherCS), otherCS.GetId())

	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, diffAgainstOutput{
			Source:               sourceLabel,
			AgainstChangesetID:   otherCS.GetId(),
			AgainstHandle:        againstHandle,
			AgainstTitle:         otherCS.GetTitle(),
			OverlappingPathCount: len(overlapping),
			OverlappingPaths:     nonNilDiffStrings(overlapping),
			OurOnlyPaths:         ourOnly,
			AgainstOnlyPaths:     againstOnly,
			Diff:                 diffText,
		})
	}
	if opts.Quiet {
		return nil
	}
	color := r.colorEnabled(opts)
	if nameOnly {
		printPathListColor(r.Stdout, overlapping, color)
		return nil
	}
	fmt.Fprintf(r.Stdout, "comparing %s against %s (%q): %d overlapping path(s) (%d ours-only, %d theirs-only)\n",
		sourceLabel, againstHandle, otherCS.GetTitle(), len(overlapping), len(ourOnly), len(againstOnly))
	if len(overlapping) == 0 {
		return nil
	}
	if stat {
		printUnifiedDiffStatColor(r.Stdout, overlapping, diffText, color)
		return nil
	}
	if diffText == "" {
		fmt.Fprintln(r.Stdout, "overlapping path(s) have identical file contents")
		return nil
	}
	_, err = io.WriteString(r.Stdout, clibase.ColorUnifiedDiff(compactUnifiedDiff(diffText, diffCtx.Lines()), color))
	return err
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
					data, err := readBlobStreamBytes(ctx, blob, sliceRef, hash, 0, 0)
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

func nonNilDiffStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

var _ *grpc.ClientConn
