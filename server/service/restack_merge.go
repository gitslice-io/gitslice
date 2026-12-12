package service

import (
	"context"

	"gitslice.io/gitslice/contracts/merge"
	"gitslice.io/gitslice/contracts/mergehunks"
	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/core/diffutil"
	"gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/vfs"
)

// restackMergeMaxBytes bounds the files a restack merges line by line; larger
// ones that changed on both sides are conflicts.
const restackMergeMaxBytes = vfs.DefaultMergeMaxBytes

// rebaseEdits takes a patchset's edits onto a new base (design/07_conflict_resolution.md).
// An edit's path that the new base has not changed since the patchset's own
// base keeps the edit. A text file both sides changed is merged line by line
// (with a deterministic structured fallback for Go AST and JSON/YAML mappings):
// the merge replaces the edit, and where the changes overlap it carries
// conflict markers and the path is a conflict with structured hunks. Anything
// else both sides changed (a binary or large file, a delete, a move, a file
// added on both sides) is a conflict that keeps the patchset's version. Restack
// used to replay the edits as they were, so a file changed upstream was
// silently overwritten with the patchset's copy.
func (s *ChangesetStackService) rebaseEdits(ctx context.Context, cs *corev1.Changeset, patchset *corev1.Patchset, newBaseCommitID, newBaseTreeID string) ([]*corev1.FileEdit, []*corev1.PatchsetConflict, error) {
	oldBases := map[string]*corev1.PathBase{}
	for _, base := range patchset.GetPathBases() {
		if base != nil {
			oldBases[base.GetPath()] = base
		}
	}
	newBases := map[string]*corev1.PathBase{}
	changedUpstream := func(p string) (bool, error) {
		old := oldBases[p]
		if p == "" || old == nil {
			return false, nil
		}
		current, ok := newBases[p]
		if !ok {
			var err error
			if current, err = s.validator.pathBase(ctx, newBaseCommitID, newBaseTreeID, p); err != nil {
				return false, err
			}
			newBases[p] = current
		}
		return current.GetEntryFingerprint() != old.GetEntryFingerprint(), nil
	}
	conflict := func(p, class string, edit *corev1.FileEdit, hunks []*corev1.ConflictHunk) *corev1.PatchsetConflict {
		out := &corev1.PatchsetConflict{
			Path:              p,
			ConflictClass:     class,
			OldBaseCommitId:   cs.GetBaseCommitId(),
			NewBaseCommitId:   newBaseCommitID,
			BaseFingerprint:   oldBases[p].GetEntryFingerprint(),
			RemoteFingerprint: newBases[p].GetEntryFingerprint(),
			BaseContentHash:   oldBases[p].GetContentHash(),
			RemoteContentHash: newBases[p].GetContentHash(),
			Hunks:             hunks,
		}
		if edit != nil && edit.GetOp() != "delete" {
			out.LocalContentHash = edit.GetContentHash()
		}
		return out
	}

	// Merge rules (.gitslice/merge.yaml) are read from the new base and memoized per config path.
	ruleResolver := mergerules.NewResolver(func(ctx context.Context, _, cfg string) ([]byte, bool, error) {
		base, err := s.validator.pathBase(ctx, newBaseCommitID, newBaseTreeID, cfg)
		if err != nil {
			return nil, false, err
		}
		if !base.GetExists() || base.GetEntryKind() != "file" {
			return nil, false, nil
		}
		return s.restackContent(ctx, base.GetContentHash())
	})
	account := cs.GetAuthoringSlice().GetAccount()
	rules := func(p string) (mergerules.MatchedRule, bool, error) {
		return mergerules.LookupRuleWithResolver(ctx, ruleResolver, newBaseTreeID, account, p)
	}

	edits := make([]*corev1.FileEdit, 0, len(patchset.GetFileEdits()))
	var conflicts []*corev1.PatchsetConflict
	for _, edit := range cloneFileEdits(patchset.GetFileEdits()) {
		if edit == nil {
			continue
		}
		p := edit.GetPath()
		changed, err := changedUpstream(p)
		if err != nil {
			return nil, nil, err
		}
		switch edit.GetOp() {
		case "mkdir":
			edits = append(edits, edit)
		case "rename", "copy":
			oldChanged, err := changedUpstream(edit.GetOldPath())
			if err != nil {
				return nil, nil, err
			}
			if changed || oldChanged {
				conflicts = append(conflicts, conflict(p, "restack_rename", edit, nil))
			}
			edits = append(edits, edit)
		case "delete":
			switch {
			case !changed:
				edits = append(edits, edit)
			case !newBases[p].GetExists():
				// Deleted upstream too: nothing left to delete.
			default:
				matched, hasRule, err := rules(p)
				if err != nil {
					return nil, nil, err
				}
				if hasRule && matched.Rule.Strategy == mergerules.LWW {
					// Last-writer-wins: incoming delete supersedes upstream modification.
					edits = append(edits, edit)
					continue
				}
				conflicts = append(conflicts, conflict(p, "restack_modify_delete", edit, nil))
				edits = append(edits, edit)
			}
		default:
			if !changed {
				edits = append(edits, edit)
				continue
			}
			merged, class, hunks, err := s.mergeUpstream(ctx, cs, newBaseCommitID, newBaseTreeID, edit, oldBases[p], newBases[p], rules)
			if err != nil {
				return nil, nil, err
			}
			if class != "" {
				conflicts = append(conflicts, conflict(p, class, edit, hunks))
			}
			edits = append(edits, merged)
		}
	}
	return edits, conflicts, nil
}

// mergeUpstream merges an edit of a file with the file's upstream change.
// class is empty for a clean merge, else the conflict's class; hunks carries
// structured conflict regions when class is "restack_content"; the returned
// edit is what the patchset keeps (the merge, or the patchset's own version).
func (s *ChangesetStackService) mergeUpstream(ctx context.Context, cs *corev1.Changeset, newBaseCommitID, newBaseTreeID string, edit *corev1.FileEdit, old, upstream *corev1.PathBase, rules func(string) (mergerules.MatchedRule, bool, error)) (*corev1.FileEdit, string, []*corev1.ConflictHunk, error) {
	if upstream.GetExists() && upstream.GetEntryKind() == "file" && upstream.GetContentHash() == edit.GetContentHash() {
		return edit, "", nil, nil // the same change landed upstream
	}

	var matched mergerules.MatchedRule
	var hasRule bool
	if rules != nil {
		var err error
		matched, hasRule, err = rules(edit.GetPath())
		if err != nil {
			return nil, "", nil, err
		}
	}

	// merge: lww (last-writer-wins) always accepts the incoming writer's edit
	// without 3-way merging, resolving text, binary, add/add, and modify/delete
	// races cleanly with zero conflicts.
	if hasRule && matched.Rule.Strategy == mergerules.LWW {
		return edit, "", nil, nil
	}

	if !old.GetExists() || old.GetEntryKind() != "file" || !upstream.GetExists() || upstream.GetEntryKind() != "file" {
		return edit, "restack_add_delete", nil, nil
	}

	// merge: regenerate NEVER trusts a 3-way text or structured merge (even a
	// clean one). When a CI daemon can run the configured regenerator check,
	// start from upstream's version as a clean placeholder so the check
	// regenerates and writes back the file into a submit_regenerate patchset.
	// Otherwise, fail explicitly so the author regenerates locally via gs sync.
	if hasRule && matched.Rule.Strategy == mergerules.Regenerate {
		if matched.Rule.Check != "" && s.canRunRegenerateCheck(ctx, cs, newBaseCommitID, newBaseTreeID, edit.GetPath(), matched.Rule.Check) {
			theirs, ok, err := s.restackContent(ctx, upstream.GetContentHash())
			if err != nil {
				return nil, "", nil, err
			}
			if ok {
				stored, err := s.blobs().uploadBlobs(ctx, cs.GetAuthoringSlice(), []*corev1.UploadBlobsEntry{{Data: theirs}})
				if err != nil {
					return nil, "", nil, err
				}
				out := cloneFileEdits([]*corev1.FileEdit{edit})[0]
				out.BlobId, out.ContentHash = stored[0].GetBlobId(), stored[0].GetContentHash()
				return out, "", nil, nil
			}
		}
		return edit, "restack_regenerate", nil, nil
	}

	// merge: fail NEVER auto-merges when both sides modified the path (not even
	// a clean 3-way line merge); always emit a restack_manual conflict (with
	// structured hunks if overlapping lines exist) and keep the patchset's copy.
	if hasRule && matched.Rule.Strategy == mergerules.Fail {
		var hunks []*corev1.ConflictHunk
		base, baseOK, err := s.restackContent(ctx, old.GetContentHash())
		if err != nil {
			return nil, "", nil, err
		}
		ours, oursOK, err := s.restackContent(ctx, edit.GetContentHash())
		if err != nil {
			return nil, "", nil, err
		}
		theirs, theirsOK, err := s.restackContent(ctx, upstream.GetContentHash())
		if err != nil {
			return nil, "", nil, err
		}
		if baseOK && oursOK && theirsOK {
			_, rawHunks := diffutil.Merge3WithHunks(base, ours, theirs, "changeset", "upstream")
			if len(rawHunks) > 0 {
				hunks = mergehunks.BuildProtoConflictHunks(edit.GetPath(), base, ours, theirs, rawHunks)
			}
		}
		return edit, "restack_manual", hunks, nil
	}

	base, ok, err := s.restackContent(ctx, old.GetContentHash())
	if err != nil || !ok {
		return edit, "restack_binary", nil, err
	}
	ours, ok, err := s.restackContent(ctx, edit.GetContentHash())
	if err != nil || !ok {
		return edit, "restack_binary", nil, err
	}
	theirs, ok, err := s.restackContent(ctx, upstream.GetContentHash())
	if err != nil || !ok {
		return edit, "restack_binary", nil, err
	}

	allowStructuredMerge := !hasRule || matched.Rule.Strategy == mergerules.AST || matched.Rule.Strategy == mergerules.Recheck
	var semanticReason string
	outcome, err := vfs.MergeFile(ctx, vfs.FileMergeInput{
		Path:   edit.GetPath(),
		Base:   base,
		Ours:   ours,
		Theirs: theirs,
	}, vfs.MergeOptions{
		OursLabel:   "changeset",
		TheirsLabel: "upstream",
		MaxBytes:    restackMergeMaxBytes,
		Hooks: vfs.MergeHooks{
			ValidateClean: func(p string, b, o, th, merged []byte) (string, []byte, bool) {
				if !allowStructuredMerge {
					return "", nil, true
				}
				if reason, valid := merge.ValidateMerged(p, b, o, th, merged); !valid {
					semanticReason = reason
					return reason, merge.BuildSemanticConflictContent(b, o, th, "changeset", "upstream", reason), false
				}
				return "", nil, true
			},
			ResolveConflict: func(p string, b, o, th []byte, _ []diffutil.ConflictHunk) (vfs.FileMergeOutcome, bool) {
				if allowStructuredMerge {
					if autoMerged, ok := merge.TryAutoMerge(p, b, o, th); ok {
						return vfs.FileMergeOutcome{Merged: autoMerged, Clean: true}, true
					}
				}
				if hasRule {
					switch matched.Rule.Strategy {
					case mergerules.Union:
						return vfs.FileMergeOutcome{Merged: mergerules.MergeUnion(b, o, th), Clean: true}, true
					case mergerules.Newest:
						return vfs.FileMergeOutcome{Merged: th, Clean: true}, true
					case mergerules.Ours:
						return vfs.FileMergeOutcome{Clean: true, KeepOurs: true}, true
					case mergerules.AST, mergerules.Line, mergerules.Recheck:
						// Overlapping edits that line/AST merge could not resolve still conflict.
					}
				}
				return vfs.FileMergeOutcome{}, false
			},
		},
	})
	if err != nil {
		return nil, "", nil, err
	}
	if outcome.Clean && outcome.KeepOurs {
		return edit, "", nil, nil
	}
	if outcome.ConflictClass == "binary" {
		return edit, "restack_binary", nil, nil
	}
	stored, err := s.blobs().uploadBlobs(ctx, cs.GetAuthoringSlice(), []*corev1.UploadBlobsEntry{{Data: outcome.Merged}})
	if err != nil {
		return nil, "", nil, err
	}
	out := cloneFileEdits([]*corev1.FileEdit{edit})[0]
	out.BlobId, out.ContentHash = stored[0].GetBlobId(), stored[0].GetContentHash()
	if !outcome.Clean {
		var hunks []*corev1.ConflictHunk
		if semanticReason != "" {
			hunks = mergehunks.BuildSemanticProtoConflictHunks(base, ours, theirs, semanticReason)
		} else {
			hunks = mergehunks.BuildProtoConflictHunks(edit.GetPath(), base, ours, theirs, outcome.Hunks)
		}
		return out, "restack_content", hunks, nil
	}
	return out, "", nil, nil
}

// restackContent reads a text file's content via vfs.ReadMergeableText; ok is
// false for a binary file or one too large to merge.
func (s *ChangesetStackService) restackContent(ctx context.Context, contentHash string) ([]byte, bool, error) {
	data, ok, err := vfs.ReadMergeableText(ctx, s.ObjectStore, contentHash, restackMergeMaxBytes)
	if err != nil {
		return nil, false, grpcError(err)
	}
	return data, ok, nil
}
