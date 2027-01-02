package memory

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/protobuf/proto"
)

const maxReproPatchBytes = 64 * 1024

func normalizeThreadSeverity(raw string) (string, error) {
	sev := strings.ToLower(strings.TrimSpace(raw))
	switch sev {
	case "", "p0", "p1", "p2", "p3", "nit":
		return sev, nil
	default:
		return "", fmt.Errorf("%w: invalid review thread severity %q", storage.ErrInvalid, raw)
	}
}

func (s *ChangesetStore) ListReviewThreads(_ context.Context, changesetID, statusFilter string) ([]*corev1.ReviewThread, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var err error
	changesetID, err = s.b.resolveChangesetSelectorLocked(changesetID)
	if err != nil {
		return nil, err
	}
	statusFilter = strings.ToLower(strings.TrimSpace(statusFilter))
	if statusFilter != "" && statusFilter != "open" && statusFilter != "addressed" && statusFilter != "resolved" {
		return nil, fmt.Errorf("%w: invalid review thread status %q", storage.ErrInvalid, statusFilter)
	}
	var out []*corev1.ReviewThread
	for _, th := range s.b.reviewThreads[changesetID] {
		if statusFilter != "" && th.Status != statusFilter {
			continue
		}
		out = append(out, proto.Clone(th).(*corev1.ReviewThread))
	}
	return out, nil
}

func (s *ChangesetStore) CreateReviewThread(ctx context.Context, in storage.CreateReviewThreadInput) (*corev1.ReviewThread, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var err error
	changesetID, err := s.b.resolveChangesetSelectorLocked(in.ChangesetID)
	if err != nil {
		return nil, err
	}
	cs := s.b.changesets[changesetID]
	if cs == nil {
		return nil, storage.ErrNotFound
	}
	author := strings.TrimSpace(in.AuthorSubjectID)
	body := strings.TrimSpace(in.Body)
	if author == "" {
		return nil, fmt.Errorf("%w: author is required", storage.ErrInvalid)
	}
	if body == "" && strings.TrimSpace(in.Suggestion) == "" {
		return nil, fmt.Errorf("%w: comment body or suggestion is required", storage.ErrInvalid)
	}
	severity, err := normalizeThreadSeverity(in.Severity)
	if err != nil {
		return nil, err
	}
	if len(in.ReproPatch) > maxReproPatchBytes {
		return nil, fmt.Errorf("%w: repro_patch exceeds %d bytes", storage.ErrInvalid, maxReproPatchBytes)
	}
	threadPath := strings.TrimSpace(in.Path)
	side := strings.ToLower(strings.TrimSpace(in.Side))
	startLine := in.StartLine
	endLine := in.EndLine
	if threadPath != "" {
		if side == "" {
			side = "new"
		}
		if side != "new" && side != "old" {
			return nil, fmt.Errorf("%w: side must be new or old", storage.ErrInvalid)
		}
		if startLine < 0 || endLine < 0 {
			return nil, fmt.Errorf("%w: line numbers must be non-negative", storage.ErrInvalid)
		}
		if startLine > 0 && endLine == 0 {
			endLine = startLine
		}
		if endLine > 0 && startLine == 0 {
			startLine = endLine
		}
		if endLine < startLine {
			startLine, endLine = endLine, startLine
		}
	} else {
		side = ""
		startLine = 0
		endLine = 0
	}
	patchsetID := strings.TrimSpace(in.PatchsetID)
	if patchsetID == "" {
		patchsetID = cs.CurrentPatchsetId
	}
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	attr := s.b.resolveAttributionLocked(ctx, author)
	threadID := s.b.nextIDLocked("thr")
	commentID := s.b.nextIDLocked("rcm")
	th := &corev1.ReviewThread{
		Id:                 threadID,
		ChangesetId:        changesetID,
		PatchsetId:         patchsetID,
		Path:               threadPath,
		Side:               side,
		StartLine:          startLine,
		EndLine:            endLine,
		Status:             "open",
		Severity:           severity,
		ReproPatch:         in.ReproPatch,
		CreatedBySubjectId: author,
		CreatedAt:          now,
		UpdatedAt:          now,
		Comments: []*corev1.ReviewComment{{
			Id:              commentID,
			ThreadId:        threadID,
			ChangesetId:     changesetID,
			AuthorSubjectId: author,
			Body:            body,
			Suggestion:      in.Suggestion,
			Attribution:     attr.ToProto(),
			CreatedAt:       now,
			UpdatedAt:       now,
		}},
	}
	if s.b.reviewThreads == nil {
		s.b.reviewThreads = make(map[string][]*corev1.ReviewThread)
	}
	s.b.reviewThreads[changesetID] = append(s.b.reviewThreads[changesetID], th)
	cs.UpdatedAt = now
	return proto.Clone(th).(*corev1.ReviewThread), nil
}

func (s *ChangesetStore) ReplyReviewThread(ctx context.Context, in storage.ReplyReviewThreadInput) (*corev1.ReviewComment, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	changesetID, err := s.b.resolveChangesetSelectorLocked(in.ChangesetID)
	if err != nil {
		return nil, err
	}
	cs := s.b.changesets[changesetID]
	if cs == nil {
		return nil, storage.ErrNotFound
	}
	threadID := strings.TrimSpace(in.ThreadID)
	author := strings.TrimSpace(in.AuthorSubjectID)
	body := strings.TrimSpace(in.Body)
	if threadID == "" || author == "" {
		return nil, fmt.Errorf("%w: thread_id and author are required", storage.ErrInvalid)
	}
	if body == "" && strings.TrimSpace(in.Suggestion) == "" {
		return nil, fmt.Errorf("%w: comment body or suggestion is required", storage.ErrInvalid)
	}
	var target *corev1.ReviewThread
	for _, th := range s.b.reviewThreads[changesetID] {
		if th.Id == threadID {
			target = th
			break
		}
	}
	if target == nil {
		return nil, storage.ErrNotFound
	}
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	attr := s.b.resolveAttributionLocked(ctx, author)
	c := &corev1.ReviewComment{
		Id:              s.b.nextIDLocked("rcm"),
		ThreadId:        threadID,
		ChangesetId:     changesetID,
		AuthorSubjectId: author,
		Body:            body,
		Suggestion:      in.Suggestion,
		Attribution:     attr.ToProto(),
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	target.Comments = append(target.Comments, c)
	target.UpdatedAt = now
	cs.UpdatedAt = now
	return proto.Clone(c).(*corev1.ReviewComment), nil
}

func (s *ChangesetStore) SetReviewThreadStatus(_ context.Context, changesetID, threadID, status, actorSubjectID, addressedInPatchsetID string) (*corev1.ReviewThread, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var err error
	changesetID, err = s.b.resolveChangesetSelectorLocked(changesetID)
	if err != nil {
		return nil, err
	}
	cs := s.b.changesets[changesetID]
	status = strings.ToLower(strings.TrimSpace(status))
	if status != "open" && status != "addressed" && status != "resolved" {
		return nil, fmt.Errorf("%w: status must be open, addressed, or resolved", storage.ErrInvalid)
	}
	for _, th := range s.b.reviewThreads[changesetID] {
		if th.Id != strings.TrimSpace(threadID) {
			continue
		}
		prevStatus := th.Status
		now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
		th.Status = status
		th.UpdatedAt = now
		switch status {
		case "resolved":
			th.ResolvedBySubjectId = strings.TrimSpace(actorSubjectID)
			th.ResolvedAt = now
		case "addressed":
			th.ResolvedBySubjectId = ""
			th.ResolvedAt = ""
			psID := strings.TrimSpace(addressedInPatchsetID)
			if psID == "" && cs != nil {
				psID = cs.CurrentPatchsetId
			}
			th.AddressedInPatchsetId = psID
		case "open":
			th.ResolvedBySubjectId = ""
			th.ResolvedAt = ""
			if prevStatus == "addressed" || prevStatus == "resolved" {
				th.ReopenCount++
			}
		}
		return proto.Clone(th).(*corev1.ReviewThread), nil
	}
	return nil, storage.ErrNotFound
}

func (s *ChangesetStore) SubmitChangesetReview(ctx context.Context, in storage.SubmitReviewInput) (*corev1.ChangesetReview, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	changesetID, err := s.b.resolveChangesetSelectorLocked(in.ChangesetID)
	if err != nil {
		return nil, err
	}
	cs := s.b.changesets[changesetID]
	if cs == nil {
		return nil, storage.ErrNotFound
	}
	subjectID := strings.TrimSpace(in.SubjectID)
	verdict := strings.ToLower(strings.TrimSpace(in.Verdict))
	body := strings.TrimSpace(in.Body)
	if subjectID == "" {
		return nil, fmt.Errorf("%w: subject is required", storage.ErrInvalid)
	}
	switch verdict {
	case "approved", "changes_requested", "commented":
	default:
		return nil, fmt.Errorf("%w: verdict must be approved, changes_requested, or commented", storage.ErrInvalid)
	}
	if verdict == "commented" && body == "" {
		return nil, fmt.Errorf("%w: review body is required when verdict is commented", storage.ErrInvalid)
	}
	patchsetID := cs.CurrentPatchsetId
	if verdict == "approved" || verdict == "changes_requested" {
		if patchsetID == "" || cs.Status != "draft" {
			return nil, storage.ErrConflict
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	attr := s.b.resolveAttributionLocked(ctx, subjectID)

	if verdict == "approved" {
		key := patchsetRequirementKey(changesetID, patchsetID)
		if s.b.approvals[key] == nil {
			s.b.approvals[key] = map[string]struct{}{}
		}
		if _, exists := s.b.approvals[key][subjectID]; !exists {
			s.b.approvals[key][subjectID] = struct{}{}
			cs.Approvals = append(cs.Approvals, &corev1.ChangesetApproval{
				PatchsetId:  patchsetID,
				SubjectId:   subjectID,
				CreatedAt:   now,
				Attribution: attr.ToProto(),
			})
		}
		cs.SubmitBlockedReason = ""
		delete(s.b.submitBlockedCodes, cs.Id)
	} else if verdict == "changes_requested" {
		key := patchsetRequirementKey(changesetID, patchsetID)
		delete(s.b.approvals[key], subjectID)
		filtered := cs.Approvals[:0]
		for _, app := range cs.Approvals {
			if app != nil && app.PatchsetId == patchsetID && app.SubjectId == subjectID {
				continue
			}
			filtered = append(filtered, app)
		}
		cs.Approvals = filtered
	}

	rev := &corev1.ChangesetReview{
		Id:          s.b.nextIDLocked("rev"),
		ChangesetId: changesetID,
		PatchsetId:  patchsetID,
		SubjectId:   subjectID,
		Verdict:     verdict,
		Body:        body,
		Attribution: attr.ToProto(),
		CreatedAt:   now,
	}
	if s.b.changesetReviews == nil {
		s.b.changesetReviews = make(map[string][]*corev1.ChangesetReview)
	}
	s.b.changesetReviews[changesetID] = append(s.b.changesetReviews[changesetID], rev)
	cs.UpdatedAt = now
	return proto.Clone(rev).(*corev1.ChangesetReview), nil
}

func (s *ChangesetStore) ListChangesetReviews(_ context.Context, changesetID string) ([]*corev1.ChangesetReview, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var err error
	changesetID, err = s.b.resolveChangesetSelectorLocked(changesetID)
	if err != nil {
		return nil, err
	}
	var out []*corev1.ChangesetReview
	for _, rev := range s.b.changesetReviews[changesetID] {
		out = append(out, proto.Clone(rev).(*corev1.ChangesetReview))
	}
	return out, nil
}

func (s *ChangesetStore) ReviewSummaryCountsByChangesets(_ context.Context, refs []storage.ChangesetPatchsetRef) (map[string]storage.ChangesetReviewCounts, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	out := make(map[string]storage.ChangesetReviewCounts, len(refs))
	for _, ref := range refs {
		csID := strings.TrimSpace(ref.ChangesetID)
		if csID == "" {
			continue
		}
		var counts storage.ChangesetReviewCounts
		for _, th := range s.b.reviewThreads[csID] {
			counts.TotalThreads++
			if th.Status != "resolved" {
				counts.UnresolvedThreads++
			}
		}
		latest := map[string]string{}
		for _, rev := range s.b.changesetReviews[csID] {
			counts.TotalReviews++
			if ref.PatchsetID != "" && rev.PatchsetId != ref.PatchsetID {
				continue
			}
			if rev.Verdict == "approved" || rev.Verdict == "changes_requested" {
				latest[rev.SubjectId] = rev.Verdict
			}
		}
		for _, v := range latest {
			if v == "changes_requested" {
				counts.ChangesRequested++
			}
		}
		if counts.TotalThreads > 0 || counts.UnresolvedThreads > 0 || counts.TotalReviews > 0 || counts.ChangesRequested > 0 {
			out[csID] = counts
		}
	}
	return out, nil
}

func (s *ChangesetStore) UpsertReviewLoop(_ context.Context, loop storage.ChangesetReviewLoop) (*storage.ChangesetReviewLoop, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	csID, err := s.b.resolveChangesetSelectorLocked(loop.ChangesetID)
	if err != nil {
		return nil, err
	}
	if s.b.changesets[csID] == nil {
		return nil, storage.ErrNotFound
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if s.b.reviewLoops == nil {
		s.b.reviewLoops = make(map[string]storage.ChangesetReviewLoop)
	}
	if existing, ok := s.b.reviewLoops[csID]; ok && loop.CreatedAt.IsZero() {
		loop.CreatedAt = existing.CreatedAt
	}
	if loop.CreatedAt.IsZero() {
		loop.CreatedAt = now
	}
	loop.ChangesetID = csID
	loop.UpdatedAt = now
	loop.ReviewerWorkflowIDs = slices.Clone(loop.ReviewerWorkflowIDs)
	s.b.reviewLoops[csID] = loop
	cp := loop
	cp.ReviewerWorkflowIDs = slices.Clone(loop.ReviewerWorkflowIDs)
	return &cp, nil
}

func (s *ChangesetStore) GetReviewLoop(_ context.Context, changesetID string) (*storage.ChangesetReviewLoop, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	csID, err := s.b.resolveChangesetSelectorLocked(changesetID)
	if err != nil {
		return nil, err
	}
	loop, ok := s.b.reviewLoops[csID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	cp := loop
	cp.ReviewerWorkflowIDs = slices.Clone(loop.ReviewerWorkflowIDs)
	return &cp, nil
}

func (s *ChangesetStore) SetChangesetTurnState(_ context.Context, changesetID, waitingOn string, requestedReviewers []string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	csID, err := s.b.resolveChangesetSelectorLocked(changesetID)
	if err != nil {
		return err
	}
	cs := s.b.changesets[csID]
	if cs == nil {
		return storage.ErrNotFound
	}
	cs.WaitingOn = strings.TrimSpace(waitingOn)
	if requestedReviewers != nil {
		cs.RequestedReviewers = slices.Clone(requestedReviewers)
	}
	return nil
}
