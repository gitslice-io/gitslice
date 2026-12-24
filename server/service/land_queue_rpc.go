package service

import (
	"context"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// EnqueueLand authorizes and enqueues an asynchronous speculative land intent
// for a draft changeset on the slice's land queue lane.
func (s *ChangesetService) EnqueueLand(ctx context.Context, req *corev1.EnqueueLandRequest) (*corev1.LandQueueEntry, error) {
	if s == nil || s.landQueue == nil {
		return nil, status.Error(codes.FailedPrecondition, "land queue is not configured")
	}
	if req == nil || strings.TrimSpace(req.GetChangesetId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "changeset_id is required")
	}
	entry, err := s.landQueue.SubmitWithOptions(ctx, LandSubmitOptions{
		ChangesetID:               req.GetChangesetId(),
		ExpectedCurrentPatchsetID: req.GetExpectedCurrentPatchsetId(),
		AutoMerge:                 req.GetAutoMerge(),
		WaitForChecks:             req.GetWaitForChecks(),
		OverrideChecks:            req.GetOverrideChecks(),
		OverrideReason:            req.GetOverrideReason(),
	})
	if err != nil {
		return nil, err
	}
	return s.landEntryToProto(ctx, entry), nil
}

// GetLandStatus returns the current or terminal land queue entry for a
// changeset (or a specific entry_id). Requires read access on the changeset.
func (s *ChangesetService) GetLandStatus(ctx context.Context, req *corev1.GetLandStatusRequest) (*corev1.LandQueueEntry, error) {
	if s == nil || s.landQueue == nil {
		return nil, status.Error(codes.FailedPrecondition, "land queue is not configured")
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "changeset_id or entry_id is required")
	}
	entryID := strings.TrimSpace(req.GetEntryId())
	changesetID := strings.TrimSpace(req.GetChangesetId())
	if entryID == "" && changesetID == "" {
		return nil, status.Error(codes.InvalidArgument, "changeset_id or entry_id is required")
	}
	var (
		entry LandEntry
		err   error
	)
	if entryID != "" {
		entry, err = s.landQueue.Get(ctx, entryID)
		if err != nil {
			return nil, err
		}
		if changesetID != "" && entry.ChangesetID != changesetID {
			// Accept handle/selector that resolves to the same changeset ID.
			cs, csErr := s.Changesets.Get(ctx, changesetID)
			if csErr != nil || cs.GetId() != entry.ChangesetID {
				return nil, status.Error(codes.NotFound, "land queue entry not found for changeset")
			}
		}
	} else {
		entry, err = s.landQueue.Status(ctx, changesetID)
		if err != nil {
			return nil, err
		}
	}
	return s.landEntryToProto(ctx, entry), nil
}

// ListLandQueue lists active (and optionally retained terminal) land queue
// entries for a slice lane. Requires read access on the slice.
func (s *ChangesetService) ListLandQueue(ctx context.Context, req *corev1.ListLandQueueRequest) (*corev1.ListLandQueueResponse, error) {
	if s == nil || s.landQueue == nil {
		return nil, status.Error(codes.FailedPrecondition, "land queue is not configured")
	}
	if req == nil || req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	canonicalSlice := req.GetSlice()
	var resolvedSlice *corev1.Slice
	if s.Slices != nil {
		if resolved, resErr := s.Slices.Resolve(ctx, req.GetSlice()); resErr == nil && resolved != nil {
			resolvedSlice = resolved
			if resolved.GetRef() != nil {
				canonicalSlice = resolved.GetRef()
			}
		}
	}
	targetRef := strings.TrimSpace(req.GetTargetRef())
	if resolvedSlice != nil {
		if resolvedRef, rerr := resolveSliceTargetRef(ctx, s.Auth, resolvedSlice, targetRef); rerr == nil && resolvedRef != "" {
			targetRef = resolvedRef
		}
	} else if acct := strings.TrimSpace(canonicalSlice.GetAccount()); acct != "" {
		if resolvedRef, rerr := resolveAccountTargetRef(ctx, s.Auth, acct, targetRef); rerr == nil && resolvedRef != "" {
			targetRef = resolvedRef
		}
	}
	if targetRef == "" {
		targetRef = storage.DefaultTargetRef
	}
	entries, err := s.landQueue.List(ctx, req.GetSlice(), targetRef, req.GetIncludeTerminal())
	if err != nil {
		return nil, err
	}
	out := make([]*corev1.LandQueueEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, s.landEntryToProto(ctx, entry))
	}
	return &corev1.ListLandQueueResponse{
		Slice:     &corev1.SliceRef{Account: canonicalSlice.GetAccount(), Slice: canonicalSlice.GetSlice()},
		TargetRef: targetRef,
		Entries:   out,
	}, nil
}

// CancelLand cancels an active (queued, validating, or bisecting) land queue
// entry for a changeset. Requires submit/writer authorization on the changeset.
func (s *ChangesetService) CancelLand(ctx context.Context, req *corev1.CancelLandRequest) (*corev1.LandQueueEntry, error) {
	if s == nil || s.landQueue == nil {
		return nil, status.Error(codes.FailedPrecondition, "land queue is not configured")
	}
	if req == nil || strings.TrimSpace(req.GetChangesetId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "changeset_id is required")
	}
	entry, err := s.landQueue.Cancel(ctx, req.GetChangesetId())
	if err != nil {
		return nil, err
	}
	return s.landEntryToProto(ctx, entry), nil
}

func (s *ChangesetService) landEntryToProto(ctx context.Context, entry LandEntry) *corev1.LandQueueEntry {
	var handle string
	if s != nil && s.Changesets != nil && strings.TrimSpace(entry.ChangesetID) != "" {
		if cs, err := s.Changesets.Get(ctx, entry.ChangesetID); err == nil && cs != nil {
			handle = cs.GetHandle()
		}
	}
	out := &corev1.LandQueueEntry{
		Id:                        entry.ID,
		TargetRef:                 entry.Key.TargetRef,
		ChangesetId:               entry.ChangesetID,
		ExpectedCurrentPatchsetId: entry.ExpectedCurrentPatchsetID,
		EditedPaths:               append([]string(nil), entry.EditedPaths...),
		SubmittedBy:               entry.SubmittedBy,
		State:                     string(entry.State),
		BatchId:                   entry.BatchID,
		Position:                  int32(entry.Position),
		CommitId:                  entry.CommitID,
		FailureReason:             entry.FailureReason,
		LastError:                 entry.LastError,
		ValidationAttempts:        int32(entry.ValidationAttempts),
		InfraAttempts:             int32(entry.InfraAttempts),
		ChangesetHandle:           handle,
		AutoMerge:                 entry.AutoMerge,
		WaitForChecks:             entry.WaitForChecks,
	}
	if entry.Key.Account != "" || entry.Key.Slice != "" {
		out.Slice = &corev1.SliceRef{Account: entry.Key.Account, Slice: entry.Key.Slice}
	}
	if !entry.EnqueuedAt.IsZero() {
		out.EnqueuedAt = entry.EnqueuedAt.UTC().Format(time.RFC3339)
	}
	if !entry.UpdatedAt.IsZero() {
		out.UpdatedAt = entry.UpdatedAt.UTC().Format(time.RFC3339)
	}
	if entry.CompletedAt != nil && !entry.CompletedAt.IsZero() {
		out.CompletedAt = entry.CompletedAt.UTC().Format(time.RFC3339)
	}
	return out
}
