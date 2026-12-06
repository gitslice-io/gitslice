package service

import (
	"context"
	"log/slog"
	"sort"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type canonicalEditKey struct {
	op          string
	path        string
	oldPath     string
	contentHash string
	mode        uint32
}

func effectiveEditMode(edit *corev1.FileEdit) uint32 {
	if edit == nil {
		return 0
	}
	if edit.Mode == 0 && edit.Op == "upsert" {
		return 0o100644
	}
	return edit.Mode
}

func canonicalizeFileEdits(edits []*corev1.FileEdit) []canonicalEditKey {
	out := make([]canonicalEditKey, 0, len(edits))
	for _, e := range edits {
		if e == nil {
			continue
		}
		out = append(out, canonicalEditKey{
			op:          strings.TrimSpace(e.Op),
			path:        strings.TrimSpace(e.Path),
			oldPath:     strings.TrimSpace(e.OldPath),
			contentHash: strings.TrimSpace(e.ContentHash),
			mode:        effectiveEditMode(e),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].path != out[j].path {
			return out[i].path < out[j].path
		}
		if out[i].oldPath != out[j].oldPath {
			return out[i].oldPath < out[j].oldPath
		}
		if out[i].op != out[j].op {
			return out[i].op < out[j].op
		}
		if out[i].contentHash != out[j].contentHash {
			return out[i].contentHash < out[j].contentHash
		}
		return out[i].mode < out[j].mode
	})
	return out
}

func pathBaseFingerprintMap(bases []*corev1.PathBase) map[string]string {
	out := make(map[string]string, len(bases))
	for _, b := range bases {
		if b == nil || strings.TrimSpace(b.Path) == "" {
			continue
		}
		out[strings.TrimSpace(b.Path)] = strings.TrimSpace(b.EntryFingerprint)
	}
	return out
}

func patchsetBaseChanged(prev, next *corev1.Patchset) bool {
	if prev == nil || next == nil {
		return false
	}
	return prev.GetBaseTreeId() != next.GetBaseTreeId() ||
		prev.GetBaseKind() != next.GetBaseKind() ||
		prev.GetBasePatchsetId() != next.GetBasePatchsetId() ||
		prev.GetBaseCommitId() != next.GetBaseCommitId()
}

// patchsetEditsAndBasesEquivalent reports whether next applies the exact same
// conflict-free edits onto untouched path bases after moving to a new base.
// Any content change, 3-way merge, conflict, or upstream change to any touched
// (or rename/copy source) path returns false (fail-closed).
func patchsetEditsAndBasesEquivalent(prev, next *corev1.Patchset) bool {
	if prev == nil || next == nil {
		return false
	}
	if len(prev.GetConflicts()) > 0 || len(next.GetConflicts()) > 0 {
		return false
	}
	if prev.GetKind() == "conflict" || next.GetKind() == "conflict" {
		return false
	}
	if !patchsetBaseChanged(prev, next) {
		return false
	}
	prevEdits := canonicalizeFileEdits(prev.GetFileEdits())
	nextEdits := canonicalizeFileEdits(next.GetFileEdits())
	if len(prevEdits) == 0 || len(prevEdits) != len(nextEdits) {
		return false
	}
	for i := range prevEdits {
		if prevEdits[i] != nextEdits[i] {
			return false
		}
	}
	prevBases := pathBaseFingerprintMap(prev.GetPathBases())
	nextBases := pathBaseFingerprintMap(next.GetPathBases())
	for _, e := range nextEdits {
		if prevBases[e.path] != nextBases[e.path] {
			return false
		}
		if e.oldPath != "" && prevBases[e.oldPath] != nextBases[e.oldPath] {
			return false
		}
	}
	return true
}

// patchsetsApprovalEquivalent reports whether approvals granted on prev can be
// safely carried forward onto next. Approvals carry over only on a conflict-free
// base move (rebase/restack/submit-merge) that produces either the exact same
// ResultTreeId or the exact same canonical FileEdits against identical PathBases.
func patchsetsApprovalEquivalent(prev, next *corev1.Patchset) bool {
	if prev == nil || next == nil || prev.GetId() == "" || next.GetId() == "" || prev.GetId() == next.GetId() {
		return false
	}
	if len(prev.GetConflicts()) > 0 || len(next.GetConflicts()) > 0 {
		return false
	}
	if prev.GetKind() == "conflict" || next.GetKind() == "conflict" {
		return false
	}
	if !patchsetBaseChanged(prev, next) {
		return false
	}
	if prev.GetResultTreeId() != "" && prev.GetResultTreeId() == next.GetResultTreeId() {
		return true
	}
	return patchsetEditsAndBasesEquivalent(prev, next)
}

func (s *ChangesetService) carryForwardApprovals(ctx context.Context, cs *corev1.Changeset, prior, next *corev1.Patchset) {
	if s.Changesets == nil || cs == nil || !patchsetsApprovalEquivalent(prior, next) {
		return
	}
	if err := s.Changesets.CopyApprovals(ctx, cs.GetId(), prior.GetId(), next.GetId()); err != nil {
		slog.Warn("carry forward approvals failed", "changeset", cs.GetId(), "from_patchset", prior.GetId(), "to_patchset", next.GetId(), "error", err)
	}
}
