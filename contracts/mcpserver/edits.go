package mcpserver

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/protobuf/proto"
)

// PatchReplacement describes one ordered search-and-replace hunk in an op: "patch" edit.
type PatchReplacement struct {
	OldText    string `json:"old_text"`
	NewText    string `json:"new_text"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

// EditSpec describes one file edit in create_changeset, update_changeset, or validate_changeset.
type EditSpec struct {
	Op           string             `json:"op"`
	Path         string             `json:"path"`
	From         string             `json:"from"`
	Content      *string            `json:"content"`
	Replacements []PatchReplacement `json:"replacements,omitempty"`
}

type editBuildOptions struct {
	commitID       string
	rootTreeID     string
	priorEdits     []*corev1.FileEdit
	upload         bool
	collectContent bool
}

type builtEdits struct {
	fileEdits    []*corev1.FileEdit
	writtenBytes map[string][]byte
	deletedPaths map[string]bool
	touchedPaths []string
}

type overlayEntry struct {
	present  bool
	hasData  bool
	data     []byte
	basePath string
}

// FileEdits validates, applies, and uploads file edits for the given slice.
func (b *Backend) FileEdits(ctx context.Context, s Slice, edits []EditSpec) ([]*corev1.FileEdit, error) {
	built, err := b.buildFileEdits(ctx, s, editBuildOptions{upload: true}, edits)
	if err != nil {
		return nil, err
	}
	return built.fileEdits, nil
}

func (b *Backend) buildFileEdits(ctx context.Context, s Slice, opts editBuildOptions, edits []EditSpec) (*builtEdits, error) {
	out := make([]*corev1.FileEdit, 0, len(edits))
	dataByHash := map[string][]byte{}
	overlay := map[string]overlayEntry{}
	var deletedPrefixes []string
	touchedSet := map[string]struct{}{}
	writtenBytes := map[string][]byte{}
	deletedPaths := map[string]bool{}

	resolvedCommit := opts.commitID
	fetchBase := func(targetPath string) ([]byte, bool, error) {
		if opts.rootTreeID == "" && len(opts.priorEdits) > 0 {
			if data, known, found := readFromPriorEdits(b.deps.ReadCached, opts.priorEdits, targetPath); known {
				return data, found, nil
			}
		}
		if opts.rootTreeID == "" && resolvedCommit == "" {
			headCommit, err := b.head(ctx, s.Ref)
			if err != nil {
				return nil, false, err
			}
			resolvedCommit = headCommit
		}
		return b.fetchSingle(ctx, s.Ref, resolvedCommit, opts.rootTreeID, targetPath)
	}

	readCurrent := func(targetPath string) ([]byte, bool, error) {
		if entry, ok := overlay[targetPath]; ok {
			if !entry.present {
				return nil, false, nil
			}
			if entry.hasData {
				return entry.data, true, nil
			}
			data, found, err := fetchBase(entry.basePath)
			if err != nil {
				return nil, false, err
			}
			if !found {
				return nil, false, nil
			}
			entry.hasData = true
			entry.data = data
			overlay[targetPath] = entry
			return data, true, nil
		}
		for _, prefix := range deletedPrefixes {
			if paths.Contains(prefix, targetPath) {
				return nil, false, nil
			}
		}
		return fetchBase(targetPath)
	}

	markDeleted := func(targetPath string) {
		overlay[targetPath] = overlayEntry{present: false}
		deletedPrefixes = append(deletedPrefixes, targetPath)
		deletedPaths[targetPath] = true
		delete(writtenBytes, targetPath)
		for k := range overlay {
			if k != targetPath && paths.Contains(targetPath, k) {
				overlay[k] = overlayEntry{present: false}
				deletedPaths[k] = true
				delete(writtenBytes, k)
			}
		}
	}

	recordUpsert := func(p string, data []byte) {
		hash := objectid.RawContentHash(data)
		if _, seen := dataByHash[hash]; !seen {
			dataByHash[hash] = data
		}
		overlay[p] = overlayEntry{present: true, hasData: true, data: data}
		delete(deletedPaths, p)
		if opts.collectContent {
			writtenBytes[p] = data
		}
		if len(out) > 0 && out[len(out)-1].GetOp() == "upsert" && out[len(out)-1].GetPath() == p {
			out[len(out)-1].ContentHash = hash
			out[len(out)-1].BlobId = ""
			return
		}
		out = append(out, &corev1.FileEdit{Op: "upsert", Path: p, ContentHash: hash, Mode: 0o100644})
	}

	for i, edit := range edits {
		p, err := s.RepoPath(edit.Path)
		if err != nil {
			return nil, err
		}
		touchedSet[p] = struct{}{}
		switch edit.Op {
		case "write":
			if edit.Content == nil {
				return nil, newUserError("content_required", fmt.Sprintf("edit %d writes %s without content", i+1, p), "Pass the whole new file as content.")
			}
			recordUpsert(p, []byte(*edit.Content))
		case "patch":
			if len(edit.Replacements) == 0 {
				return nil, newUserError("replacements_required", fmt.Sprintf("edit %d patches %s without replacements", i+1, p), "Pass one or more {old_text, new_text} entries in replacements.")
			}
			for j, rep := range edit.Replacements {
				if rep.OldText == "" {
					return nil, newUserError("invalid_replacement",
						fmt.Sprintf("edit %d (%s) replacement %d has empty old_text", i+1, p, j+1),
						"Provide a non-empty old_text substring to match.")
				}
			}
			data, found, err := readCurrent(p)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, newUserError("file_not_found", fmt.Sprintf("edit %d cannot patch %s: file not found", i+1, p), `Check the path or use op: "write" to create a new file.`)
			}
			if isBinary(data) {
				return nil, newUserError("binary_file", fmt.Sprintf("edit %d cannot patch binary file %s", i+1, p), `op: "patch" only supports UTF-8 text files.`)
			}
			patched, err := applyPatchReplacements(p, i, string(data), edit.Replacements)
			if err != nil {
				return nil, err
			}
			recordUpsert(p, []byte(patched))
		case "delete":
			markDeleted(p)
			out = append(out, &corev1.FileEdit{Op: "delete", Path: p})
		case "mkdir":
			delete(deletedPaths, p)
			out = append(out, &corev1.FileEdit{Op: "mkdir", Path: p})
		case "move", "copy":
			from, err := s.RepoPath(edit.From)
			if err != nil || strings.TrimSpace(edit.From) == "" {
				return nil, newUserError("from_required", fmt.Sprintf("edit %d (%s) needs from, the source path", i+1, edit.Op), "")
			}
			touchedSet[from] = struct{}{}
			if entry, ok := overlay[from]; ok {
				overlay[p] = entry
				if opts.collectContent && entry.present && entry.hasData {
					writtenBytes[p] = entry.data
				}
			} else {
				deleted := false
				for _, prefix := range deletedPrefixes {
					if paths.Contains(prefix, from) {
						deleted = true
						break
					}
				}
				if deleted {
					overlay[p] = overlayEntry{present: false}
				} else {
					overlay[p] = overlayEntry{present: true, basePath: from}
				}
			}
			delete(deletedPaths, p)
			op := "copy"
			if edit.Op == "move" {
				op = "rename"
				markDeleted(from)
			}
			out = append(out, &corev1.FileEdit{Op: op, OldPath: from, Path: p})
		default:
			return nil, newUserError("invalid_op", fmt.Sprintf("edit %d has op %q", i+1, edit.Op), "Use write, patch, delete, move, copy or mkdir.")
		}
	}

	neededByHash := map[string][]byte{}
	for _, e := range out {
		hash := e.GetContentHash()
		if hash == "" {
			continue
		}
		if data, ok := dataByHash[hash]; ok {
			if _, added := neededByHash[hash]; !added {
				neededByHash[hash] = data
				if opts.upload && b.deps.WriteCached != nil {
					_ = b.deps.WriteCached(data)
				}
			}
		}
	}
	if opts.upload && len(neededByHash) > 0 {
		if err := b.deps.UploadEdits(b.ctx(ctx), s.Ref, out, neededByHash); err != nil {
			return nil, err
		}
	}

	touchedPaths := make([]string, 0, len(touchedSet))
	for p := range touchedSet {
		touchedPaths = append(touchedPaths, p)
	}
	sort.Strings(touchedPaths)

	return &builtEdits{
		fileEdits:    out,
		writtenBytes: writtenBytes,
		deletedPaths: deletedPaths,
		touchedPaths: touchedPaths,
	}, nil
}

func applyPatchReplacements(filePath string, editIndex int, original string, replacements []PatchReplacement) (string, error) {
	current := original
	for j, rep := range replacements {
		if rep.OldText == "" {
			return "", newUserError("invalid_replacement",
				fmt.Sprintf("edit %d (%s) replacement %d has empty old_text", editIndex+1, filePath, j+1),
				"Provide a non-empty old_text substring to match.")
		}
		count := strings.Count(current, rep.OldText)
		if count == 0 {
			return "", newUserError("patch_not_found",
				fmt.Sprintf("edit %d (%s) replacement %d: old_text not found", editIndex+1, filePath, j+1),
				"Read the current file first and pass an exact substring from it in old_text.")
		}
		if count > 1 && !rep.ReplaceAll {
			return "", newUserError("patch_ambiguous",
				fmt.Sprintf("edit %d (%s) replacement %d: old_text matched %d times (set replace_all: true or include more surrounding context)", editIndex+1, filePath, j+1, count),
				"Include more surrounding lines in old_text so it matches uniquely, or set replace_all: true.")
		}
		if rep.ReplaceAll {
			current = strings.ReplaceAll(current, rep.OldText, rep.NewText)
		} else {
			current = strings.Replace(current, rep.OldText, rep.NewText, 1)
		}
	}
	return current, nil
}

// readFromPriorEdits is a fallback used only when a patchset has no server-side
// ResultTreeId (for example in unit tests with synthetic patchsets).
func readFromPriorEdits(readCached func(hash string) ([]byte, bool, error), prior []*corev1.FileEdit, targetPath string) ([]byte, bool, bool) {
	for i := len(prior) - 1; i >= 0; i-- {
		e := prior[i]
		if e == nil {
			continue
		}
		switch e.GetOp() {
		case "delete":
			if paths.Contains(e.GetPath(), targetPath) {
				return nil, true, false
			}
		case "rename":
			if paths.Contains(e.GetOldPath(), targetPath) {
				return nil, true, false
			}
		case "upsert", "add", "update":
			if e.GetPath() == targetPath {
				if readCached != nil && e.GetContentHash() != "" {
					if data, ok, err := readCached(e.GetContentHash()); err == nil && ok {
						return data, true, true
					}
				}
				return nil, false, false
			}
		}
	}
	return nil, false, false
}

// mergeOverlayEdits composes incoming edits on top of a prior patchset's edits,
// preserving all untouched edits from prior and compacting superseded single-file
// upserts when no intervening rename/copy depends on them.
func mergeOverlayEdits(prior []*corev1.FileEdit, priorBases []*corev1.PathBase, incoming []*corev1.FileEdit) []*corev1.FileEdit {
	baseKnownAbsent := map[string]bool{}
	for _, pb := range priorBases {
		if pb != nil && pb.GetPath() != "" && !pb.GetExists() {
			baseKnownAbsent[pb.GetPath()] = true
		}
	}

	dropPrior := make([]bool, len(prior))
	cancelIncoming := make([]bool, len(incoming))

	for i, pe := range prior {
		if pe == nil || !isUpsertOp(pe.GetOp()) || pe.GetPath() == "" {
			continue
		}
		p := pe.GetPath()
		dependedLaterInPrior := false
		for j := i + 1; j < len(prior); j++ {
			if editTouchesPathOrAncestor(prior[j], p) {
				dependedLaterInPrior = true
				break
			}
		}
		if dependedLaterInPrior {
			continue
		}
		for k, ne := range incoming {
			if ne == nil {
				continue
			}
			// If incoming reads p (copy/rename from p or an ancestor of p), keep prior[i].
			if (ne.GetOp() == "copy" || ne.GetOp() == "rename") && ne.GetOldPath() != "" &&
				(paths.Contains(ne.GetOldPath(), p) || paths.Contains(p, ne.GetOldPath())) {
				break
			}
			if ne.GetPath() == p {
				if isUpsertOp(ne.GetOp()) {
					dropPrior[i] = true
					break
				}
				if ne.GetOp() == "delete" {
					dropPrior[i] = true
					touchedAfterDelete := false
					for m := k + 1; m < len(incoming); m++ {
						if editTouchesPathOrAncestor(incoming[m], p) {
							touchedAfterDelete = true
							break
						}
					}
					if baseKnownAbsent[p] && !touchedAfterDelete {
						cancelIncoming[k] = true
					}
					break
				}
			}
			if editTouchesPathOrAncestor(ne, p) {
				break
			}
		}
	}

	out := make([]*corev1.FileEdit, 0, len(prior)+len(incoming))
	for i, pe := range prior {
		if pe == nil || dropPrior[i] {
			continue
		}
		out = append(out, cloneFileEdit(pe))
	}
	for k, ne := range incoming {
		if ne == nil || cancelIncoming[k] {
			continue
		}
		out = append(out, cloneFileEdit(ne))
	}
	return out
}

func isUpsertOp(op string) bool {
	return op == "upsert" || op == "add" || op == "update"
}

func cloneFileEdit(e *corev1.FileEdit) *corev1.FileEdit {
	if e == nil {
		return nil
	}
	return proto.Clone(e).(*corev1.FileEdit)
}

func editTouchesPathOrAncestor(e *corev1.FileEdit, target string) bool {
	if e == nil {
		return false
	}
	if e.GetPath() != "" && (paths.Contains(e.GetPath(), target) || paths.Contains(target, e.GetPath())) {
		return true
	}
	if e.GetOldPath() != "" && (paths.Contains(e.GetOldPath(), target) || paths.Contains(target, e.GetOldPath())) {
		return true
	}
	return false
}
