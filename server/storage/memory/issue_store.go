package memory

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/protobuf/proto"
)

type IssueStore struct {
	b *backend
}

type memIssueRecord struct {
	sliceID string
	issue   *corev1.Issue
}

type memIssueLink struct {
	issueID     string
	changesetID string
	relation    string
}

func (s *IssueStore) CreateIssue(ctx context.Context, in storage.CreateIssueInput) (*corev1.Issue, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	sliceID := strings.TrimSpace(in.SliceID)
	title := strings.TrimSpace(in.Title)
	author := strings.TrimSpace(in.AuthorSubjectID)
	if sliceID == "" || in.Slice == nil || title == "" || author == "" {
		return nil, storage.ErrInvalid
	}
	if s.b.issues == nil {
		s.b.issues = make(map[string]*memIssueRecord)
	}
	var maxNum int64
	for _, rec := range s.b.issues {
		if rec.sliceID == sliceID && rec.issue.Number > maxNum {
			maxNum = rec.issue.Number
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	attr := s.b.resolveAttributionLocked(ctx, author)
	iss := &corev1.Issue{
		Id:              s.b.nextIDLocked("iss"),
		Slice:           cloneSliceRef(in.Slice),
		Number:          maxNum + 1,
		Title:           title,
		Body:            strings.TrimSpace(in.Body),
		Status:          "open",
		AuthorSubjectId: author,
		Labels:          append([]string(nil), in.Labels...),
		Assignees:       append([]string(nil), in.Assignees...),
		Attribution:     attr.ToProto(),
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	s.b.issues[iss.Id] = &memIssueRecord{sliceID: sliceID, issue: iss}
	return s.cloneIssueLocked(iss), nil
}

func (s *IssueStore) cloneIssueLocked(iss *corev1.Issue) *corev1.Issue {
	out := proto.Clone(iss).(*corev1.Issue)
	if !memClaimActive(out, time.Now().UTC()) {
		out.ClaimedBySubjectId = ""
		out.ClaimRunId = ""
		out.ClaimExpiresAt = ""
	}
	out.CommentCount = int32(len(s.b.issueComments[iss.Id]))
	out.LinkedChangesets = nil
	for _, link := range s.b.issueLinks {
		if link.issueID != iss.Id {
			continue
		}
		cs := s.b.changesets[link.changesetID]
		if cs == nil {
			continue
		}
		out.LinkedChangesets = append(out.LinkedChangesets, &corev1.IssueLinkedChangeset{
			ChangesetId: cs.Id,
			Handle:      storage.ShortChangesetID(cs.Id),
			Title:       cs.Title,
			Status:      cs.Status,
			Relation:    link.relation,
		})
	}
	return out
}

func (s *IssueStore) GetIssue(_ context.Context, id string) (*corev1.Issue, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.issues[strings.TrimSpace(id)]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	return s.cloneIssueLocked(rec.issue), nil
}

func (s *IssueStore) GetIssueByNumber(_ context.Context, sliceID string, number int64) (*corev1.Issue, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	for _, rec := range s.b.issues {
		if rec.sliceID == strings.TrimSpace(sliceID) && rec.issue.Number == number {
			return s.cloneIssueLocked(rec.issue), nil
		}
	}
	return nil, storage.ErrNotFound
}

func (s *IssueStore) ListIssues(_ context.Context, filter storage.ListIssuesFilter) (storage.IssueListResult, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	allowedSliceIDs := make(map[string]struct{})
	if sliceID := strings.TrimSpace(filter.SliceID); sliceID != "" {
		allowedSliceIDs[sliceID] = struct{}{}
	}
	for _, id := range filter.SliceIDs {
		if id = strings.TrimSpace(id); id != "" {
			allowedSliceIDs[id] = struct{}{}
		}
	}
	if len(allowedSliceIDs) == 0 {
		return storage.IssueListResult{}, storage.ErrInvalid
	}
	statusFilter := strings.ToLower(strings.TrimSpace(filter.Status))
	if statusFilter == "" {
		statusFilter = "open"
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	labelFilter := strings.ToLower(strings.TrimSpace(filter.Label))
	assigneeFilter := strings.TrimSpace(filter.Assignee)
	authorFilter := strings.TrimSpace(filter.AuthorSubjectID)
	queryFilter := strings.ToLower(strings.TrimSpace(filter.Query))

	var res storage.IssueListResult
	var matched []*corev1.Issue
	for _, rec := range s.b.issues {
		if _, ok := allowedSliceIDs[rec.sliceID]; !ok {
			continue
		}
		if rec.issue.Status == "closed" {
			res.ClosedCount++
		} else {
			res.OpenCount++
		}
		if (statusFilter == "open" || statusFilter == "closed") && rec.issue.Status != statusFilter {
			continue
		}
		if authorFilter != "" && rec.issue.AuthorSubjectId != authorFilter {
			continue
		}
		if labelFilter != "" && !slices.ContainsFunc(rec.issue.Labels, func(l string) bool { return strings.ToLower(l) == labelFilter }) {
			continue
		}
		if assigneeFilter != "" && !slices.Contains(rec.issue.Assignees, assigneeFilter) {
			continue
		}
		if queryFilter != "" {
			numStr := fmt.Sprintf("#%d", rec.issue.Number)
			if !strings.Contains(strings.ToLower(rec.issue.Title), queryFilter) &&
				!strings.Contains(strings.ToLower(rec.issue.Body), queryFilter) &&
				!strings.Contains(numStr, queryFilter) {
				continue
			}
		}
		matched = append(matched, s.cloneIssueLocked(rec.issue))
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].UpdatedAt != matched[j].UpdatedAt {
			return matched[i].UpdatedAt > matched[j].UpdatedAt
		}
		return matched[i].Number > matched[j].Number
	})
	if len(matched) > limit {
		matched = matched[:limit]
	}
	res.Issues = matched
	return res, nil
}

func (s *IssueStore) UpdateIssue(_ context.Context, in storage.UpdateIssueInput) (*corev1.Issue, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.issues[strings.TrimSpace(in.ID)]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	iss := rec.issue
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t == "" {
			return nil, storage.ErrInvalid
		}
		iss.Title = t
	}
	if in.Body != nil {
		iss.Body = strings.TrimSpace(*in.Body)
	}
	if in.Status != nil {
		st := strings.ToLower(strings.TrimSpace(*in.Status))
		if st != "open" && st != "closed" {
			return nil, storage.ErrInvalid
		}
		if st == "closed" && iss.Status != "closed" {
			iss.ClosedBySubjectId = strings.TrimSpace(in.ActorSubjectID)
			iss.ClosedByChangesetId = strings.TrimSpace(in.ClosedByChangeset)
			if iss.ClosedByChangesetId != "" {
				iss.ClosedByChangesetHandle = storage.ShortChangesetID(iss.ClosedByChangesetId)
			}
			iss.ClosedAt = now
		} else if st == "open" {
			iss.ClosedBySubjectId = ""
			iss.ClosedByChangesetId = ""
			iss.ClosedByChangesetHandle = ""
			iss.ClosedAt = ""
		}
		iss.Status = st
	}
	if in.UpdateLabels {
		iss.Labels = append([]string(nil), in.Labels...)
	}
	if in.UpdateAssignees {
		iss.Assignees = append([]string(nil), in.Assignees...)
	}
	iss.UpdatedAt = now
	return s.cloneIssueLocked(iss), nil
}

func (s *IssueStore) CreateIssueComment(ctx context.Context, issueID, authorSubjectID, body string) (*corev1.IssueComment, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.issues[strings.TrimSpace(issueID)]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	body = strings.TrimSpace(body)
	author := strings.TrimSpace(authorSubjectID)
	if body == "" || author == "" {
		return nil, storage.ErrInvalid
	}
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	attr := s.b.resolveAttributionLocked(ctx, author)
	c := &corev1.IssueComment{
		Id:              s.b.nextIDLocked("icm"),
		IssueId:         rec.issue.Id,
		AuthorSubjectId: author,
		Body:            body,
		Attribution:     attr.ToProto(),
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if s.b.issueComments == nil {
		s.b.issueComments = make(map[string][]*corev1.IssueComment)
	}
	s.b.issueComments[rec.issue.Id] = append(s.b.issueComments[rec.issue.Id], c)
	rec.issue.UpdatedAt = now
	return proto.Clone(c).(*corev1.IssueComment), nil
}

func (s *IssueStore) ListIssueComments(_ context.Context, issueID string) ([]*corev1.IssueComment, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []*corev1.IssueComment
	for _, c := range s.b.issueComments[strings.TrimSpace(issueID)] {
		out = append(out, proto.Clone(c).(*corev1.IssueComment))
	}
	return out, nil
}

func (s *IssueStore) SyncChangesetIssueLinks(_ context.Context, sliceID, changesetID string, links []storage.IssueRefLink) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	kept := s.b.issueLinks[:0]
	for _, existing := range s.b.issueLinks {
		if existing.changesetID != changesetID {
			kept = append(kept, existing)
		}
	}
	s.b.issueLinks = kept
	for _, link := range links {
		for _, rec := range s.b.issues {
			if rec.sliceID == sliceID && rec.issue.Number == link.Number {
				rel := link.Relation
				if rel != "fixes" {
					rel = "mentions"
				}
				s.b.issueLinks = append(s.b.issueLinks, memIssueLink{
					issueID:     rec.issue.Id,
					changesetID: changesetID,
					relation:    rel,
				})
				break
			}
		}
	}
	return nil
}

func (s *IssueStore) ListLinkedIssuesForChangeset(_ context.Context, changesetID string) ([]*corev1.ChangesetLinkedIssue, error) {
	changesetID = strings.TrimSpace(changesetID)
	if changesetID == "" {
		return nil, nil
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []*corev1.ChangesetLinkedIssue
	for _, link := range s.b.issueLinks {
		if link.changesetID != changesetID {
			continue
		}
		rec := s.b.issues[link.issueID]
		if rec == nil || rec.issue == nil {
			continue
		}
		var sliceRef *corev1.SliceRef
		if rec.issue.Slice != nil {
			sliceRef = proto.Clone(rec.issue.Slice).(*corev1.SliceRef)
		}
		out = append(out, &corev1.ChangesetLinkedIssue{
			IssueId:  rec.issue.Id,
			Slice:    sliceRef,
			Number:   rec.issue.Number,
			Title:    rec.issue.Title,
			Status:   rec.issue.Status,
			Relation: link.relation,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		ri := 1
		if out[i].Relation == "fixes" {
			ri = 0
		}
		rj := 1
		if out[j].Relation == "fixes" {
			rj = 0
		}
		if ri != rj {
			return ri < rj
		}
		if out[i].Number != out[j].Number {
			return out[i].Number < out[j].Number
		}
		return out[i].IssueId < out[j].IssueId
	})
	return out, nil
}

func (s *IssueStore) CloseFixedIssuesForChangeset(_ context.Context, changesetID, actorSubjectID string) ([]*corev1.Issue, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	var closed []*corev1.Issue
	for _, link := range s.b.issueLinks {
		if link.changesetID != changesetID || link.relation != "fixes" {
			continue
		}
		rec := s.b.issues[link.issueID]
		if rec == nil || rec.issue.Status != "open" {
			continue
		}
		rec.issue.Status = "closed"
		rec.issue.ClosedBySubjectId = strings.TrimSpace(actorSubjectID)
		rec.issue.ClosedByChangesetId = changesetID
		rec.issue.ClosedByChangesetHandle = storage.ShortChangesetID(changesetID)
		rec.issue.ClosedAt = now
		rec.issue.UpdatedAt = now
		closed = append(closed, s.cloneIssueLocked(rec.issue))
	}
	return closed, nil
}

func memClaimActive(iss *corev1.Issue, now time.Time) bool {
	if iss == nil || strings.TrimSpace(iss.ClaimedBySubjectId) == "" || strings.TrimSpace(iss.ClaimExpiresAt) == "" {
		return false
	}
	exp, err := time.Parse(time.RFC3339Nano, iss.ClaimExpiresAt)
	if err != nil {
		return false
	}
	return exp.After(now)
}

func (s *IssueStore) ClaimIssue(_ context.Context, in storage.ClaimIssueInput) (*corev1.Issue, error) {
	id := strings.TrimSpace(in.ID)
	actor := strings.TrimSpace(in.ActorSubjectID)
	runID := strings.TrimSpace(in.RunID)
	if id == "" || actor == "" {
		return nil, storage.ErrInvalid
	}
	lease := in.LeaseDuration
	if lease <= 0 {
		lease = 30 * time.Minute
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.issues[id]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	iss := rec.issue
	if iss.Status != "open" {
		return nil, fmt.Errorf("%w: issue #%d is %s and cannot be claimed", storage.ErrConflict, iss.Number, iss.Status)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if memClaimActive(iss, now) {
		if iss.ClaimedBySubjectId != actor || iss.ClaimRunId != runID {
			return nil, fmt.Errorf("%w: issue #%d is already claimed until %s", storage.ErrConflict, iss.Number, iss.ClaimExpiresAt)
		}
	}
	iss.ClaimedBySubjectId = actor
	iss.ClaimRunId = runID
	iss.ClaimExpiresAt = now.Add(lease).Format(time.RFC3339Nano)
	iss.UpdatedAt = now.Format(time.RFC3339Nano)
	return s.cloneIssueLocked(iss), nil
}

func (s *IssueStore) RenewIssueClaim(_ context.Context, in storage.RenewIssueClaimInput) (*corev1.Issue, error) {
	id := strings.TrimSpace(in.ID)
	actor := strings.TrimSpace(in.ActorSubjectID)
	runID := strings.TrimSpace(in.RunID)
	if id == "" || actor == "" {
		return nil, storage.ErrInvalid
	}
	lease := in.LeaseDuration
	if lease <= 0 {
		lease = 30 * time.Minute
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.issues[id]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	iss := rec.issue
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !memClaimActive(iss, now) || iss.ClaimedBySubjectId != actor || (runID != "" && iss.ClaimRunId != runID) {
		return nil, fmt.Errorf("%w: caller does not hold an active claim on this issue", storage.ErrConflict)
	}
	iss.ClaimExpiresAt = now.Add(lease).Format(time.RFC3339Nano)
	iss.UpdatedAt = now.Format(time.RFC3339Nano)
	return s.cloneIssueLocked(iss), nil
}

func (s *IssueStore) ReleaseIssueClaim(_ context.Context, in storage.ReleaseIssueClaimInput) (*corev1.Issue, error) {
	id := strings.TrimSpace(in.ID)
	actor := strings.TrimSpace(in.ActorSubjectID)
	if id == "" || actor == "" {
		return nil, storage.ErrInvalid
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.issues[id]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	iss := rec.issue
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !in.Force && memClaimActive(iss, now) && iss.ClaimedBySubjectId != actor {
		return nil, fmt.Errorf("%w: issue claim is held by another subject", storage.ErrConflict)
	}
	iss.ClaimedBySubjectId = ""
	iss.ClaimRunId = ""
	iss.ClaimExpiresAt = ""
	iss.UpdatedAt = now.Format(time.RFC3339Nano)
	return s.cloneIssueLocked(iss), nil
}
