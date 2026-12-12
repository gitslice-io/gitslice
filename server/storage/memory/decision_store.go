package memory

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/protobuf/proto"
)

type DecisionStore struct {
	b *backend
}

type memDecisionRecord struct {
	sliceID  string
	decision *corev1.Decision
}

func (s *DecisionStore) CreateDecision(ctx context.Context, in storage.CreateDecisionInput) (*corev1.Decision, error) {
	account := strings.TrimSpace(in.Account)
	title := strings.TrimSpace(in.Title)
	question := strings.TrimSpace(in.Question)
	creator := strings.TrimSpace(in.CreatedBySubjectID)
	if account == "" || title == "" || question == "" || creator == "" {
		return nil, storage.ErrInvalid
	}
	opts := make([]string, 0, len(in.Options))
	for _, o := range in.Options {
		if t := strings.TrimSpace(o); t != "" {
			opts = append(opts, t)
		}
	}
	if len(opts) == 0 {
		opts = []string{"approve", "reject"}
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if s.b.decisions == nil {
		s.b.decisions = make(map[string]*memDecisionRecord)
	}
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	attr := s.b.resolveAttributionLocked(ctx, creator)
	d := &corev1.Decision{
		Id:                 s.b.nextIDLocked("dec"),
		Account:            account,
		Slice:              cloneSliceRef(in.Slice),
		Title:              title,
		Question:           question,
		Options:            opts,
		Status:             storage.DecisionStatusPending,
		IssueId:            strings.TrimSpace(in.IssueID),
		ChangesetId:        strings.TrimSpace(in.ChangesetID),
		RunId:              strings.TrimSpace(in.RunID),
		ContextLinks:       append([]string(nil), in.ContextLinks...),
		RiskLevel:          strings.TrimSpace(in.RiskLevel),
		EstimatedCost:      strings.TrimSpace(in.EstimatedCost),
		CommitToPath:       strings.TrimSpace(in.CommitToPath),
		CreatedBySubjectId: creator,
		Attribution:        attr.ToProto(),
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	s.b.decisions[d.Id] = &memDecisionRecord{sliceID: strings.TrimSpace(in.SliceID), decision: d}
	return proto.Clone(d).(*corev1.Decision), nil
}

func (s *DecisionStore) GetDecision(_ context.Context, id string) (*corev1.Decision, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.decisions[strings.TrimSpace(id)]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	return proto.Clone(rec.decision).(*corev1.Decision), nil
}

func (s *DecisionStore) ListDecisions(_ context.Context, filter storage.ListDecisionsFilter) (storage.DecisionListResult, error) {
	account := strings.TrimSpace(filter.Account)
	sliceID := strings.TrimSpace(filter.SliceID)
	if account == "" && sliceID == "" {
		return storage.DecisionListResult{}, storage.ErrInvalid
	}
	statusFilter := strings.ToLower(strings.TrimSpace(filter.Status))
	if statusFilter == "" {
		statusFilter = storage.DecisionStatusPending
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var res storage.DecisionListResult
	var matched []*corev1.Decision
	for _, rec := range s.b.decisions {
		if sliceID != "" {
			if rec.sliceID != sliceID {
				continue
			}
		} else if rec.decision.Account != account {
			continue
		}
		switch rec.decision.Status {
		case storage.DecisionStatusPending:
			res.PendingCount++
		case storage.DecisionStatusResolved:
			res.ResolvedCount++
		}
		if statusFilter != "all" && rec.decision.Status != statusFilter {
			continue
		}
		matched = append(matched, proto.Clone(rec.decision).(*corev1.Decision))
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].CreatedAt != matched[j].CreatedAt {
			return matched[i].CreatedAt > matched[j].CreatedAt
		}
		return matched[i].Id > matched[j].Id
	})
	if len(matched) > limit {
		matched = matched[:limit]
	}
	res.Decisions = matched
	return res, nil
}

func (s *DecisionStore) ResolveDecision(_ context.Context, in storage.ResolveDecisionInput) (*corev1.Decision, error) {
	id := strings.TrimSpace(in.ID)
	actor := strings.TrimSpace(in.ActorSubjectID)
	if id == "" || actor == "" {
		return nil, storage.ErrInvalid
	}
	nextStatus := storage.DecisionStatusResolved
	chosen := strings.TrimSpace(in.ChosenOption)
	if in.Cancel {
		nextStatus = storage.DecisionStatusCanceled
		chosen = ""
	} else if chosen == "" {
		return nil, storage.ErrInvalid
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.decisions[id]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	if rec.decision.Status != storage.DecisionStatusPending {
		return nil, fmt.Errorf("%w: decision %s is already %s", storage.ErrConflict, id, rec.decision.Status)
	}
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	rec.decision.Status = nextStatus
	rec.decision.ChosenOption = chosen
	rec.decision.ResolutionComment = strings.TrimSpace(in.Comment)
	rec.decision.ResolvedBySubjectId = actor
	rec.decision.ResolvedAt = now
	if strings.TrimSpace(in.CommittedCommitID) != "" {
		rec.decision.CommittedCommitId = strings.TrimSpace(in.CommittedCommitID)
	}
	rec.decision.UpdatedAt = now
	return proto.Clone(rec.decision).(*corev1.Decision), nil
}

func (s *DecisionStore) SetDecisionCommittedCommit(_ context.Context, id, commitID string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.decisions[strings.TrimSpace(id)]
	if rec == nil {
		return storage.ErrNotFound
	}
	rec.decision.CommittedCommitId = strings.TrimSpace(commitID)
	rec.decision.UpdatedAt = time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	return nil
}
