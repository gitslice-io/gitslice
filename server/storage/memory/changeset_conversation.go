package memory

import (
	"context"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/protobuf/proto"
)

func (s *ChangesetStore) UpsertPatchsetConversation(_ context.Context, rec storage.PatchsetConversationRecord) (*corev1.PatchsetConversationSummary, error) {
	if rec.Summary == nil || strings.TrimSpace(rec.Summary.GetChangesetId()) == "" || strings.TrimSpace(rec.Summary.GetPatchsetId()) == "" {
		return nil, storage.ErrInvalid
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()

	cs, ok := s.b.changesets[rec.Summary.GetChangesetId()]
	if !ok || cs == nil {
		return nil, storage.ErrNotFound
	}
	foundPS := false
	for _, ps := range cs.GetPatchsets() {
		if ps != nil && ps.GetId() == rec.Summary.GetPatchsetId() {
			foundPS = true
			break
		}
	}
	if !foundPS {
		return nil, storage.ErrNotFound
	}

	summary := proto.Clone(rec.Summary).(*corev1.PatchsetConversationSummary)
	if strings.TrimSpace(summary.CreatedAt) == "" {
		summary.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	s.b.patchsetConversations[summary.PatchsetId] = storage.PatchsetConversationRecord{
		Summary:     summary,
		PayloadHash: rec.PayloadHash,
	}
	return proto.Clone(summary).(*corev1.PatchsetConversationSummary), nil
}

func (s *ChangesetStore) GetPatchsetConversationRecord(_ context.Context, changesetID, patchsetID string) (*storage.PatchsetConversationRecord, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()

	rec, ok := s.b.patchsetConversations[patchsetID]
	if !ok || rec.Summary == nil {
		return nil, storage.ErrNotFound
	}
	if changesetID != "" && rec.Summary.GetChangesetId() != changesetID {
		return nil, storage.ErrNotFound
	}
	return &storage.PatchsetConversationRecord{
		Summary:     proto.Clone(rec.Summary).(*corev1.PatchsetConversationSummary),
		PayloadHash: rec.PayloadHash,
	}, nil
}

func (s *ChangesetStore) DeletePatchsetConversation(_ context.Context, changesetID, patchsetID string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()

	rec, ok := s.b.patchsetConversations[patchsetID]
	if !ok || rec.Summary == nil {
		return storage.ErrNotFound
	}
	if changesetID != "" && rec.Summary.GetChangesetId() != changesetID {
		return storage.ErrNotFound
	}
	delete(s.b.patchsetConversations, patchsetID)
	return nil
}
