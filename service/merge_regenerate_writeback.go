package service

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	maxServerCapturedFileBytes  = 8 << 20
	maxServerCapturedTotalBytes = 16 << 20
)

// ensureMaterializePaths guarantees every path in required is covered by
// materializePaths (returning a new slice when additions are needed).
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
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

// applyRegeneratedCheckFiles writes back files captured by a passing
// `merge: regenerate` CI check into a follow-up `submit_regenerate` patchset.
// Every captured path is strictly validated against the landed base's
// `.gitslice/merge.yaml` for run.CheckName so a daemon can never write to
// arbitrary paths.
func (s *RunnerService) applyRegeneratedCheckFiles(ctx context.Context, run *corev1.CheckRun, captured []*corev1.CapturedCheckFile) error {
	if s == nil || s.changesets == nil || s.Changesets == nil || s.Repository == nil || s.ObjectStore == nil || run == nil || len(captured) == 0 {
		return nil
	}
	cs, err := s.Changesets.Get(ctx, run.GetChangesetId())
	if err != nil {
		return err
	}
	if cs == nil || cs.GetStatus() == "submitted" || cs.GetStatus() == "pending_publish" || cs.GetStatus() == "abandoned" {
		return nil
	}
	if cs.GetCurrentPatchsetId() != run.GetPatchsetId() {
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
	allowedList := eval.RegenerateByCheck[run.GetCheckName()]
	if len(allowedList) == 0 {
		return fmt.Errorf("check %q is not authorized to write back files on patchset %s", run.GetCheckName(), patchset.GetId())
	}
	allowed := make(map[string]struct{}, len(allowedList))
	for _, p := range allowedList {
		allowed[p] = struct{}{}
	}

	resultTreeID := strings.TrimSpace(patchset.GetResultTreeId())
	var totalBytes int64
	updates := map[string]*corev1.CapturedCheckFile{}
	for _, cf := range captured {
		if cf == nil {
			continue
		}
		logical := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(cf.GetPath())), "/")
		if logical == "" || logical == "." || strings.HasPrefix(logical, "..") {
			return fmt.Errorf("invalid captured path %q", cf.GetPath())
		}
		canonPath := "/" + account + "/" + logical
		if _, ok := allowed[canonPath]; !ok {
			return fmt.Errorf("captured path %q is not authorized by merge.yaml for check %q", canonPath, run.GetCheckName())
		}
		if !cf.GetDeleted() {
			if len(cf.GetContent()) > maxServerCapturedFileBytes {
				return fmt.Errorf("captured file %q exceeds %d MiB limit", canonPath, maxServerCapturedFileBytes>>20)
			}
			totalBytes += int64(len(cf.GetContent()))
			if totalBytes > maxServerCapturedTotalBytes {
				return fmt.Errorf("captured files exceed %d MiB total limit", maxServerCapturedTotalBytes>>20)
			}
		}
		updates[canonPath] = cf
	}
	if len(updates) == 0 {
		return nil
	}

	// Determine which allowed files actually changed compared to the patchset's
	// current result tree.
	var changedPaths []string
	for canonPath, cf := range updates {
		var curEntry *storage.TreeEntry
		if resultTreeID != "" {
			entry, err := s.Repository.GetEntryAtTree(ctx, resultTreeID, canonPath)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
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

	// Upload blobs for non-deleted changed files and merge them into a copy of
	// the patchset's file edits.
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
		stored, err := s.changesets.blobs().uploadBlobs(ctx, cs.GetAuthoringSlice(), uploadEntries)
		if err != nil {
			return fmt.Errorf("upload regenerated blobs: %w", err)
		}
		for i, canonPath := range uploadPaths {
			cf := updates[canonPath]
			mode := cf.GetMode()
			if mode == 0 {
				mode = 0o100644
			}
			op := "update"
			if patchset.GetBaseCommitId() != "" {
				if baseTree, treeErr := s.Repository.RootTreeForCommit(ctx, patchset.GetBaseCommitId()); treeErr == nil {
					if _, entryErr := s.Repository.GetEntryAtTree(ctx, baseTree, canonPath); errors.Is(entryErr, storage.ErrNotFound) {
						op = "add"
					}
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
