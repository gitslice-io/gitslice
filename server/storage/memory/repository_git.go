package memory

import (
	"context"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func (s *RepositoryStore) GetOrCreateGitImport(ctx context.Context, subjectID, source, mountPath string, sliceRef *corev1.SliceRef, sliceID, targetRef, mode string, totalCommits int) (*storage.GitImportRecord, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if err := s.b.checkGlobalRefFreezeLocked("get_or_create_git_import", targetRef); err != nil {
		return nil, err
	}
	normSource := storage.NormalizeGitImportSource(source)
	if normSource == "" {
		normSource = strings.TrimSpace(source)
	}
	if existing := s.findGitImportLocked(normSource, source, mountPath, sliceID, targetRef, mode); existing != nil {
		record := *existing
		record.Status = "running"
		if totalCommits > 0 {
			record.TotalCommits = totalCommits
		}
		record.UpdatedAt = time.Now().UTC()
		s.b.imports[record.ID] = &record
		return cloneGitImport(&record), nil
	}
	now := time.Now().UTC()
	record := &storage.GitImportRecord{
		ID:               s.b.nextIDLocked("gimp"),
		SubjectID:        subjectID,
		Source:           normSource,
		MountPath:        mountPath,
		AuthoringAccount: sliceRef.Account,
		AuthoringSlice:   sliceRef.Slice,
		AuthoringSliceID: sliceID,
		TargetRef:        targetRef,
		Mode:             mode,
		Status:           "running",
		TotalCommits:     totalCommits,
		UpdatedAt:        now,
	}
	s.b.imports[record.ID] = cloneGitImport(record)
	s.b.importsByKey[gitImportKey(normSource, mountPath, sliceID, targetRef, mode)] = record.ID
	return cloneGitImport(record), nil
}

func (s *RepositoryStore) GetGitImport(ctx context.Context, source, mountPath, sliceID, targetRef, mode string) (*storage.GitImportRecord, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	normSource := storage.NormalizeGitImportSource(source)
	if rec := s.findGitImportLocked(normSource, source, mountPath, sliceID, targetRef, mode); rec != nil {
		return cloneGitImport(rec), nil
	}
	return nil, storage.ErrNotFound
}

func (s *RepositoryStore) findGitImportLocked(normSource, rawSource, mountPath, sliceID, targetRef, mode string) *storage.GitImportRecord {
	if id := s.b.importsByKey[gitImportKey(normSource, mountPath, sliceID, targetRef, mode)]; id != "" {
		if rec := s.b.imports[id]; rec != nil {
			return rec
		}
	}
	if rawSource != normSource {
		if id := s.b.importsByKey[gitImportKey(rawSource, mountPath, sliceID, targetRef, mode)]; id != "" {
			if rec := s.b.imports[id]; rec != nil {
				return rec
			}
		}
	}
	var matches []*storage.GitImportRecord
	for _, rec := range s.b.imports {
		if rec == nil || rec.MountPath != mountPath || rec.AuthoringSliceID != sliceID || rec.TargetRef != targetRef || rec.Mode != mode {
			continue
		}
		if rec.Source == rawSource || (normSource != "" && storage.GitImportSourcesMatch(rec.Source, normSource)) {
			matches = append(matches, rec)
		}
	}
	if len(matches) == 0 {
		return nil
	}
	sort.Slice(matches, func(i, j int) bool {
		return gitImportRecordBefore(*matches[i], *matches[j])
	})
	return matches[0]
}

func gitImportRecordBefore(a, b storage.GitImportRecord) bool {
	if a.ImportedCount != b.ImportedCount {
		return a.ImportedCount > b.ImportedCount
	}
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return a.UpdatedAt.After(b.UpdatedAt)
	}
	return a.ID > b.ID
}

func (s *RepositoryStore) GetGitImportByID(ctx context.Context, importID string) (*storage.GitImportRecord, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.imports[importID]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	return cloneGitImport(rec), nil
}

func (s *RepositoryStore) ListGitImportsByMount(ctx context.Context, mountPath, targetRef string) ([]storage.GitImportRecord, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []storage.GitImportRecord
	for _, rec := range s.b.imports {
		if rec == nil || rec.MountPath != mountPath || rec.TargetRef != targetRef {
			continue
		}
		out = append(out, *cloneGitImport(rec))
	}
	sort.Slice(out, func(i, j int) bool {
		return gitImportRecordBefore(out[i], out[j])
	})
	return out, nil
}

func (s *RepositoryStore) ResumeGitImport(ctx context.Context, importID string, totalCommits int) (*storage.GitImportRecord, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.imports[importID]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	if err := s.b.checkGlobalRefFreezeLocked("resume_git_import", rec.TargetRef); err != nil {
		return nil, err
	}
	updated := *rec
	updated.Status = "running"
	if totalCommits > 0 {
		updated.TotalCommits = totalCommits
	}
	updated.UpdatedAt = time.Now().UTC()
	s.b.imports[importID] = &updated
	return cloneGitImport(&updated), nil
}

func (s *RepositoryStore) ListGitImportCommits(ctx context.Context, importID string) ([]storage.GitImportedCommitRecord, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	return append([]storage.GitImportedCommitRecord(nil), s.b.importedCommits[importID]...), nil
}

func (s *RepositoryStore) RecordGitImportCommit(ctx context.Context, record storage.GitImportedCommitRecord) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	imp := s.b.imports[record.ImportID]
	if imp == nil {
		return storage.ErrNotFound
	}
	list := s.b.importedCommits[record.ImportID]
	updated := false
	for i := range list {
		if list[i].GitCommitID == record.GitCommitID {
			list[i] = record
			updated = true
			break
		}
	}
	if !updated {
		list = append(list, record)
	}
	s.b.importedCommits[record.ImportID] = list
	imp.ImportedCount = len(list)
	if record.GitCommitID != "" {
		imp.LastGitCommitID = record.GitCommitID
	}
	if record.NativeCommitID != "" {
		imp.FinalNativeCommitID = record.NativeCommitID
	}
	imp.UpdatedAt = time.Now().UTC()
	return nil
}

func (s *RepositoryStore) ChangesetsForCommits(ctx context.Context, commitIDs []string) (map[string]string, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	wanted := map[string]bool{}
	for _, id := range commitIDs {
		wanted[id] = true
	}
	out := map[string]string{}
	for id, cs := range s.b.changesets {
		if cs != nil && cs.CommitId != "" && wanted[cs.CommitId] {
			out[cs.CommitId] = id
		}
	}
	return out, nil
}

func (s *RepositoryStore) GitImportsForCommits(ctx context.Context, nativeCommitIDs []string) (map[string]storage.GitImportedCommitRecord, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	wanted := map[string]bool{}
	for _, id := range nativeCommitIDs {
		wanted[id] = true
	}
	out := map[string]storage.GitImportedCommitRecord{}
	for _, records := range s.b.importedCommits {
		for _, record := range records {
			if wanted[record.NativeCommitID] {
				out[record.NativeCommitID] = record
			}
		}
	}
	return out, nil
}

func (s *RepositoryStore) CompleteGitImport(ctx context.Context, importID, finalNativeCommitID string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	record := s.b.imports[importID]
	if record == nil {
		return storage.ErrNotFound
	}
	record.Status = "completed"
	record.FinalNativeCommitID = finalNativeCommitID
	record.ImportedCount = len(s.b.importedCommits[importID])
	record.UpdatedAt = time.Now().UTC()
	return nil
}

func (s *RepositoryStore) FailGitImport(ctx context.Context, importID string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	record := s.b.imports[importID]
	if record == nil {
		return storage.ErrNotFound
	}
	if record.Status == "running" {
		record.Status = "failed"
		record.UpdatedAt = time.Now().UTC()
	}
	return nil
}

func gitImportKey(source, mountPath, sliceID, targetRef, mode string) string {
	return source + "\x00" + mountPath + "\x00" + sliceID + "\x00" + targetRef + "\x00" + mode
}
