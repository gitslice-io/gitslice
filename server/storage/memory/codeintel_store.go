package memory

import (
	"context"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/protobuf/proto"
)

// CodeIntelStore is the in-memory mirror of storage.CodeIntelStore for tests.
type CodeIntelStore struct {
	b *backend
}

func cloneCodeIntelRecord(rec *storage.CodeIntelIndexRecord) *storage.CodeIntelIndexRecord {
	if rec == nil {
		return nil
	}
	var idx *corev1.CodeIntelIndex
	if rec.Index != nil {
		idx = proto.Clone(rec.Index).(*corev1.CodeIntelIndex)
	}
	return &storage.CodeIntelIndexRecord{
		SliceID:       rec.SliceID,
		RootObjectKey: rec.RootObjectKey,
		Index:         idx,
	}
}

func (s *CodeIntelStore) CreateCodeIntelIndex(_ context.Context, in storage.CreateCodeIntelIndexInput) (*storage.CodeIntelIndexRecord, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()

	sliceID := strings.TrimSpace(in.SliceID)
	commitID := strings.TrimSpace(in.CommitID)
	rootObjectKey := strings.TrimSpace(in.RootObjectKey)
	uploadedBy := strings.TrimSpace(in.UploadedBySubjectID)
	if sliceID == "" || in.Slice == nil || commitID == "" || rootObjectKey == "" || uploadedBy == "" {
		return nil, storage.ErrInvalid
	}
	if s.b.codeIntelIndexes == nil {
		s.b.codeIntelIndexes = make(map[string]*storage.CodeIntelIndexRecord)
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = s.b.nextIDLocked("ci")
	}
	if _, exists := s.b.codeIntelIndexes[id]; exists {
		return nil, storage.ErrConflict
	}
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	rec := &storage.CodeIntelIndexRecord{
		SliceID:       sliceID,
		RootObjectKey: rootObjectKey,
		Index: &corev1.CodeIntelIndex{
			Id:                  id,
			Slice:               cloneSliceRef(in.Slice),
			CommitId:            commitID,
			IndexerName:         strings.TrimSpace(in.IndexerName),
			IndexerVersion:      strings.TrimSpace(in.IndexerVersion),
			DocumentCount:       in.DocumentCount,
			SymbolCount:         in.SymbolCount,
			OccurrenceCount:     in.OccurrenceCount,
			SizeBytes:           in.SizeBytes,
			UploadedBySubjectId: uploadedBy,
			CreatedAt:           now,
		},
	}
	s.b.codeIntelIndexes[id] = rec
	return cloneCodeIntelRecord(rec), nil
}

func (s *CodeIntelStore) GetCodeIntelIndex(_ context.Context, id string) (*storage.CodeIntelIndexRecord, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.codeIntelIndexes[strings.TrimSpace(id)]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	return cloneCodeIntelRecord(rec), nil
}

func (s *CodeIntelStore) ListCodeIntelIndexes(_ context.Context, sliceID, commitID string, limit int) ([]*storage.CodeIntelIndexRecord, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	sliceID = strings.TrimSpace(sliceID)
	commitID = strings.TrimSpace(commitID)
	if sliceID == "" {
		return nil, storage.ErrInvalid
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	out := make([]*storage.CodeIntelIndexRecord, 0)
	for _, rec := range s.b.codeIntelIndexes {
		if rec.SliceID != sliceID {
			continue
		}
		if commitID != "" && rec.Index.GetCommitId() != commitID {
			continue
		}
		out = append(out, cloneCodeIntelRecord(rec))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Index.GetCreatedAt() != out[j].Index.GetCreatedAt() {
			return out[i].Index.GetCreatedAt() > out[j].Index.GetCreatedAt()
		}
		return out[i].Index.GetId() > out[j].Index.GetId()
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *CodeIntelStore) DeleteCodeIntelIndex(_ context.Context, id string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	id = strings.TrimSpace(id)
	if _, ok := s.b.codeIntelIndexes[id]; !ok {
		return storage.ErrNotFound
	}
	delete(s.b.codeIntelIndexes, id)
	return nil
}
