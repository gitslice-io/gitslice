package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

type DecisionStore struct {
	db *sql.DB
}

func normalizeDecisionOptions(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, opt := range raw {
		v := strings.TrimSpace(opt)
		if v == "" {
			continue
		}
		if len(v) > 120 {
			v = v[:120]
		}
		key := strings.ToLower(v)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, v)
		if len(out) >= 12 {
			break
		}
	}
	if len(out) == 0 {
		return []string{"approve", "reject"}
	}
	return out
}

const decisionSelectColumns = `
	id, account, slice_id, slice_name, title, question, options, status,
	chosen_option, resolution_comment, issue_id, changeset_id, run_id,
	context_links, risk_level, estimated_cost, commit_to_path, committed_commit_id,
	created_by_subject_id, resolved_by_subject_id, resolved_at,
	acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
	created_at, updated_at
`

func scanDecisionRow(row scanner) (*corev1.Decision, error) {
	var d corev1.Decision
	var sliceID, sliceName string
	var optionsJSON, linksJSON []byte
	var resolvedAt sql.NullTime
	var attr storage.ActorAttribution
	var createdAt, updatedAt time.Time
	if err := row.Scan(
		&d.Id, &d.Account, &sliceID, &sliceName, &d.Title, &d.Question, &optionsJSON, &d.Status,
		&d.ChosenOption, &d.ResolutionComment, &d.IssueId, &d.ChangesetId, &d.RunId,
		&linksJSON, &d.RiskLevel, &d.EstimatedCost, &d.CommitToPath, &d.CommittedCommitId,
		&d.CreatedBySubjectId, &d.ResolvedBySubjectId, &resolvedAt,
		&attr.ActingSubjectID, &attr.ControllerSubjectID, &attr.KeyID, &attr.DaemonID, &attr.ConversationID,
		&createdAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	if sliceName != "" {
		d.Slice = &corev1.SliceRef{Account: d.Account, Slice: sliceName}
	}
	if len(optionsJSON) > 0 {
		_ = decodeJSON(optionsJSON, &d.Options)
	}
	if len(linksJSON) > 0 {
		_ = decodeJSON(linksJSON, &d.ContextLinks)
	}
	if resolvedAt.Valid {
		d.ResolvedAt = formatTime(resolvedAt.Time)
	}
	if attr.ActingSubjectID == "" {
		attr.ActingSubjectID = d.CreatedBySubjectId
	}
	d.Attribution = attr.ToProto()
	d.CreatedAt = formatTime(createdAt)
	d.UpdatedAt = formatTime(updatedAt)
	return &d, nil
}

func (s *DecisionStore) CreateDecision(ctx context.Context, in storage.CreateDecisionInput) (*corev1.Decision, error) {
	account := strings.TrimSpace(in.Account)
	title := strings.TrimSpace(in.Title)
	question := strings.TrimSpace(in.Question)
	creator := strings.TrimSpace(in.CreatedBySubjectID)
	if account == "" || title == "" || question == "" || creator == "" {
		return nil, fmt.Errorf("%w: account, title, question, and creator are required", ErrInvalid)
	}
	if len(title) > 500 {
		title = title[:500]
	}
	options := normalizeDecisionOptions(in.Options)
	var links []string
	for _, l := range in.ContextLinks {
		if t := strings.TrimSpace(l); t != "" {
			links = append(links, t)
		}
	}
	sliceName := ""
	if in.Slice != nil {
		sliceName = strings.TrimSpace(in.Slice.GetSlice())
	}
	id, err := objectid.RandomID("dec")
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	attr := resolveAttributionQuery(ctx, s.db, creator)
	if _, err := s.db.ExecContext(ctx, `
		insert into decisions(
			id, account, slice_id, slice_name, title, question, options, status,
			chosen_option, resolution_comment, issue_id, changeset_id, run_id,
			context_links, risk_level, estimated_cost, commit_to_path, committed_commit_id,
			created_by_subject_id, resolved_by_subject_id, resolved_at,
			acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
			created_at, updated_at
		)
		values ($1, $2, $3, $4, $5, $6, $7, $8, '', '', $9, $10, $11, $12, $13, $14, $15, '', $16, '', null, $17, $18, $19, $20, $21, $22, $22)
	`, id, account, strings.TrimSpace(in.SliceID), sliceName, title, question, jsonVal(options), storage.DecisionStatusPending,
		strings.TrimSpace(in.IssueID), strings.TrimSpace(in.ChangesetID), strings.TrimSpace(in.RunID),
		jsonVal(links), strings.TrimSpace(in.RiskLevel), strings.TrimSpace(in.EstimatedCost), strings.TrimSpace(in.CommitToPath),
		creator, attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID, now); err != nil {
		return nil, err
	}
	return s.GetDecision(ctx, id)
}

func (s *DecisionStore) GetDecision(ctx context.Context, id string) (*corev1.Decision, error) {
	d, err := scanDecisionRow(s.db.QueryRowContext(ctx, `
		select `+decisionSelectColumns+`
		from decisions
		where id = $1
	`, strings.TrimSpace(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return d, err
}

func (s *DecisionStore) ListDecisions(ctx context.Context, filter storage.ListDecisionsFilter) (storage.DecisionListResult, error) {
	account := strings.TrimSpace(filter.Account)
	sliceID := strings.TrimSpace(filter.SliceID)
	if account == "" && sliceID == "" {
		return storage.DecisionListResult{}, fmt.Errorf("%w: account or slice_id is required", ErrInvalid)
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	statusFilter := strings.ToLower(strings.TrimSpace(filter.Status))
	if statusFilter == "" {
		statusFilter = storage.DecisionStatusPending
	}

	var whereParts []string
	var args []any
	if sliceID != "" {
		args = append(args, sliceID)
		whereParts = append(whereParts, fmt.Sprintf("slice_id = $%d", len(args)))
	} else {
		args = append(args, account)
		whereParts = append(whereParts, fmt.Sprintf("account = $%d", len(args)))
	}
	scopeWhere := strings.Join(whereParts, " and ")

	var pendingCount, resolvedCount int32
	cRows, err := s.db.QueryContext(ctx, `
		select status, count(*)
		from decisions
		where `+scopeWhere+`
		group by status
	`, args...)
	if err != nil {
		return storage.DecisionListResult{}, err
	}
	for cRows.Next() {
		var st string
		var cnt int32
		if err := cRows.Scan(&st, &cnt); err != nil {
			cRows.Close()
			return storage.DecisionListResult{}, err
		}
		switch st {
		case storage.DecisionStatusPending:
			pendingCount = cnt
		case storage.DecisionStatusResolved:
			resolvedCount = cnt
		}
	}
	cRows.Close()

	queryWhere := scopeWhere
	qArgs := append([]any(nil), args...)
	if statusFilter != "all" {
		qArgs = append(qArgs, statusFilter)
		queryWhere += fmt.Sprintf(" and status = $%d", len(qArgs))
	}
	qArgs = append(qArgs, limit)
	rows, err := s.db.QueryContext(ctx, `
		select `+decisionSelectColumns+`
		from decisions
		where `+queryWhere+`
		order by created_at desc, id desc
		limit $`+fmt.Sprint(len(qArgs)), qArgs...)
	if err != nil {
		return storage.DecisionListResult{}, err
	}
	defer rows.Close()
	var items []*corev1.Decision
	for rows.Next() {
		d, err := scanDecisionRow(rows)
		if err != nil {
			return storage.DecisionListResult{}, err
		}
		items = append(items, d)
	}
	return storage.DecisionListResult{
		Decisions:     items,
		PendingCount:  pendingCount,
		ResolvedCount: resolvedCount,
	}, rows.Err()
}

func (s *DecisionStore) ResolveDecision(ctx context.Context, in storage.ResolveDecisionInput) (*corev1.Decision, error) {
	id := strings.TrimSpace(in.ID)
	actor := strings.TrimSpace(in.ActorSubjectID)
	if id == "" || actor == "" {
		return nil, fmt.Errorf("%w: decision id and actor are required", ErrInvalid)
	}
	nextStatus := storage.DecisionStatusResolved
	chosen := strings.TrimSpace(in.ChosenOption)
	if in.Cancel {
		nextStatus = storage.DecisionStatusCanceled
		chosen = ""
	} else if chosen == "" {
		return nil, fmt.Errorf("%w: chosen_option is required unless cancel is true", ErrInvalid)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	res, err := s.db.ExecContext(ctx, `
		update decisions
		set status = $1,
		    chosen_option = $2,
		    resolution_comment = $3,
		    resolved_by_subject_id = $4,
		    resolved_at = $5,
		    committed_commit_id = case when $6 <> '' then $6 else committed_commit_id end,
		    updated_at = $5
		where id = $7 and status = $8
	`, nextStatus, chosen, strings.TrimSpace(in.Comment), actor, now, strings.TrimSpace(in.CommittedCommitID), id, storage.DecisionStatusPending)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		cur, gerr := s.GetDecision(ctx, id)
		if gerr != nil {
			return nil, gerr
		}
		return nil, fmt.Errorf("%w: decision %s is already %s", storage.ErrConflict, cur.GetId(), cur.GetStatus())
	}
	return s.GetDecision(ctx, id)
}

func (s *DecisionStore) SetDecisionCommittedCommit(ctx context.Context, id, commitID string) error {
	_, err := s.db.ExecContext(ctx, `
		update decisions set committed_commit_id = $1, updated_at = $2 where id = $3
	`, strings.TrimSpace(commitID), time.Now().UTC().Truncate(time.Microsecond), strings.TrimSpace(id))
	return err
}
