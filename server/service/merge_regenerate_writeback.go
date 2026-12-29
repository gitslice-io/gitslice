package service

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
)

func ensureMaterializePaths(existing, required []string) []string {
	if len(required) == 0 {
		return existing
	}
	for _, p := range existing {
		if strings.TrimSpace(p) == "/" {
			return existing
		}
	}
	out := append([]string(nil), existing...)
	seen := make(map[string]struct{}, len(out))
	for _, p := range out {
		seen[strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(p)), "/")] = struct{}{}
	}
	for _, r := range required {
		norm := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(r)), "/")
		if norm == "" || norm == "." {
			continue
		}
		if _, ok := seen[norm]; !ok {
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	return out
}

// applyRegeneratedRunFiles writes back files captured by a passing merge: regenerate
// workflow run into a follow-up submit_regenerate patchset, strictly enforcing
// workflows.ValidateRegenerationWriteback (H15).
func (s *RunnerService) applyRegeneratedRunFiles(ctx context.Context, run storage.WorkflowRunRecord, captured []*corev1.CapturedRunFile) error {
	if s == nil || s.changesets == nil || s.Changesets == nil || s.Repository == nil || s.ObjectStore == nil || len(captured) == 0 {
		return nil
	}
	if run.ChangesetID == "" || run.PatchsetID == "" {
		return nil
	}
	cs, err := s.Changesets.Get(ctx, run.ChangesetID)
	if err != nil {
		return err
	}
	if cs == nil || cs.GetStatus() == "submitted" || cs.GetStatus() == "pending_publish" || cs.GetStatus() == "abandoned" {
		return nil
	}
	if cs.GetCurrentPatchsetId() != run.PatchsetID {
		return nil
	}
	patchset := currentPatchset(cs)
	if patchset == nil || patchset.GetKind() == storage.SubmitRegenerateKind {
		return nil
	}
	account := strings.TrimSpace(cs.GetAuthoringSlice().GetAccount())
	if account == "" {
		return nil
	}

	eval, err := evaluateMergedPatchsetRules(ctx, s.Repository, s.ObjectStore, cs, patchset)
	if err != nil {
		return err
	}
	allowedList := eval.RegenerateByCheck[run.WorkflowID]
	if len(allowedList) == 0 {
		return fmt.Errorf("workflow %q is not authorized to write back files on patchset %s", run.WorkflowID, patchset.GetId())
	}

	filesToCheck := make([]workflows.CapturedFile, 0, len(captured))
	updates := map[string]*corev1.CapturedRunFile{}
	for _, cf := range captured {
		if cf == nil {
			continue
		}
		logical := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(cf.GetPath())), "/")
		canonPath := "/" + account + "/" + logical
		isSymlink := cf.GetMode()&0o170000 == 0o120000
		filesToCheck = append(filesToCheck, workflows.CapturedFile{
			Path:      canonPath,
			Content:   cf.GetContent(),
			Deleted:   cf.GetDeleted(),
			IsSymlink: isSymlink,
		})
		updates[canonPath] = cf
	}

	baseTreeID := patchset.GetBaseTreeId()
	if baseTreeID == "" && patchset.GetBaseCommitId() != "" {
		baseTreeID, _ = s.Repository.RootTreeForCommit(ctx, patchset.GetBaseCommitId())
	}
	if err := workflows.ValidateRegenerationWriteback(
		workflows.RunTokenClaims{AllowedOps: []workflows.CapabilityOp{workflows.OpRegenWriteback}},
		allowedList,
		baseTreeID,
		baseTreeID,
		int(patchset.GetNumber()),
		int(patchset.GetNumber()),
		1,
		filesToCheck,
	); err != nil {
		return err
	}

	resultTreeID := strings.TrimSpace(patchset.GetResultTreeId())
	var changedPaths []string
	for canonPath, cf := range updates {
		var curEntry *storage.TreeEntry
		if resultTreeID != "" {
			entry, gerr := s.Repository.GetEntryAtTree(ctx, resultTreeID, canonPath)
			if gerr != nil && !errors.Is(gerr, storage.ErrNotFound) {
				return gerr
			}
			curEntry = entry
		}
		if cf.GetDeleted() {
			if curEntry != nil {
				changedPaths = append(changedPaths, canonPath)
			}
			continue
		}
		newHash := objectid.RawContentHash(cf.GetContent())
		newMode := cf.GetMode()
		if newMode == 0 {
			newMode = 0o100644
		}
		if curEntry == nil || curEntry.Kind != "file" || curEntry.ContentHash != newHash || (curEntry.Mode != 0 && curEntry.Mode != newMode) {
			changedPaths = append(changedPaths, canonPath)
		}
	}
	if len(changedPaths) == 0 {
		return nil
	}
	sort.Strings(changedPaths)

	nextEdits := cloneFileEdits(patchset.GetFileEdits())
	editIdx := make(map[string]int, len(nextEdits))
	for i, e := range nextEdits {
		if e != nil {
			editIdx[e.GetPath()] = i
		}
	}
	var uploadEntries []*corev1.UploadBlobsEntry
	var uploadPaths []string
	for _, canonPath := range changedPaths {
		cf := updates[canonPath]
		if cf.GetDeleted() {
			delEdit := &corev1.FileEdit{Op: "delete", Path: canonPath}
			if idx, ok := editIdx[canonPath]; ok {
				nextEdits[idx] = delEdit
			} else {
				editIdx[canonPath] = len(nextEdits)
				nextEdits = append(nextEdits, delEdit)
			}
			continue
		}
		uploadEntries = append(uploadEntries, &corev1.UploadBlobsEntry{Data: cf.GetContent()})
		uploadPaths = append(uploadPaths, canonPath)
	}
	if len(uploadEntries) > 0 {
		stored, uerr := s.changesets.blobs().uploadBlobs(ctx, cs.GetAuthoringSlice(), uploadEntries)
		if uerr != nil {
			return fmt.Errorf("upload regenerated blobs: %w", uerr)
		}
		for i, canonPath := range uploadPaths {
			cf := updates[canonPath]
			mode := cf.GetMode()
			if mode == 0 {
				mode = 0o100644
			}
			op := "update"
			if baseTreeID != "" {
				if _, entryErr := s.Repository.GetEntryAtTree(ctx, baseTreeID, canonPath); errors.Is(entryErr, storage.ErrNotFound) {
					op = "add"
				}
			}
			newEdit := &corev1.FileEdit{
				Op:          op,
				Path:        canonPath,
				BlobId:      stored[i].GetBlobId(),
				ContentHash: stored[i].GetContentHash(),
				Mode:        mode,
			}
			if idx, ok := editIdx[canonPath]; ok {
				nextEdits[idx] = newEdit
			} else {
				editIdx[canonPath] = len(nextEdits)
				nextEdits = append(nextEdits, newEdit)
			}
		}
	}

	writeCtx := authctx.WithSubjectID(ctx, cs.GetAuthor())
	_, err = s.changesets.updateChangeset(writeCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: patchset.GetId(),
		BaseCommitId:              patchset.GetBaseCommitId(),
		BaseKind:                  patchset.GetBaseKind(),
		FileEdits:                 nextEdits,
		PatchsetKind:              storage.SubmitRegenerateKind,
	}, true)
	return err
}
