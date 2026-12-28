package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"

	"gitslice.io/gitslice/contracts/keylock"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

const (
	maxCreateIssueNumberAttempts = 32
	createIssueRetryBaseWait     = 5 * time.Millisecond
	createIssueRetryMaxWait      = 50 * time.Millisecond
)

type IssueStore struct {
	db          *sql.DB
	readPool    *sql.DB
	createLocks keylock.Locker
}

func (s *IssueStore) readDB() *sql.DB {
	if s.readPool != nil {
		return s.readPool
	}
	return s.db
}

func normalizeIssueLabels(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		v := strings.TrimSpace(item)
		if v == "" {
			continue
		}
		if len(v) > 48 {
			v = v[:48]
		}
		key := strings.ToLower(v)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, v)
		if len(out) >= 20 {
			break
		}
	}
	return out
}

func normalizeIssueAssignees(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		v := strings.TrimSpace(item)
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
		if len(out) >= 10 {
			break
		}
	}
	return out
}

func (s *IssueStore) CreateIssue(ctx context.Context, in storage.CreateIssueInput) (*corev1.Issue, error) {
	sliceID := strings.TrimSpace(in.SliceID)
	title := strings.TrimSpace(in.Title)
	author := strings.TrimSpace(in.AuthorSubjectID)
	if sliceID == "" || in.Slice == nil {
		return nil, fmt.Errorf("%w: slice is required", ErrInvalid)
	}
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalid)
	}
	if len(title) > 500 {
		title = title[:500]
	}
	if author == "" {
		return nil, fmt.Errorf("%w: author is required", ErrInvalid)
	}
	labels := normalizeIssueLabels(in.Labels)
	assignees := normalizeIssueAssignees(in.Assignees)

	issueID, err := objectid.RandomID("iss")
	if err != nil {
		return nil, err
	}

	unlock, err := s.createLocks.LockContext(ctx, sliceID)
	if err != nil {
		return nil, err
	}
	defer unlock()

	lockClause := rowLockNoKeyUpdateDialect(dialectForDB(s.db))
	return retryCreateIssueNumber(ctx, maxCreateIssueNumberAttempts, createIssueRetryBaseWait, func() (*corev1.Issue, error) {
		return inTx(ctx, s.db, func(tx *sql.Tx) (*corev1.Issue, error) {
			// Serialize cross-replica per-slice issue number allocation via a
			// non-key row lock on slices (FOR NO KEY UPDATE on PostgreSQL so
			// FK FOR KEY SHARE checks are never blocked; FOR UPDATE on MySQL/TiDB).
			// Ignore sql.ErrNoRows for isolated tests without a seeded slices row;
			// retryCreateIssueNumber remains as defense-in-depth.
			var lockedSliceID string
			if err := tx.QueryRowContext(ctx, `
				select id
				from slices
				where id = $1
				`+lockClause, sliceID).Scan(&lockedSliceID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			var maxNum int64
			if err := tx.QueryRowContext(ctx, `
				select coalesce(max(number), 0)
				from issues
				where slice_id = $1
			`, sliceID).Scan(&maxNum); err != nil {
				return nil, err
			}
			nextNum := maxNum + 1
			now := time.Now().UTC().Truncate(time.Microsecond)
			attr := resolveAttributionQuery(ctx, tx, author)
			if _, err := tx.ExecContext(ctx, `
				insert into issues(
					id, slice_id, account, slice_name, number, title, body, status,
					author_subject_id, labels, assignees,
					closed_by_subject_id, closed_by_changeset_id, closed_at,
					acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
					created_at, updated_at
				)
				values ($1, $2, $3, $4, $5, $6, $7, 'open', $8, $9, $10, '', '', null, $11, $12, $13, $14, $15, $16, $16)
			`, issueID, sliceID, in.Slice.GetAccount(), in.Slice.GetSlice(), nextNum, title, strings.TrimSpace(in.Body),
				author, jsonVal(labels), jsonVal(assignees),
				attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID, now); err != nil {
				return nil, err
			}
			return &corev1.Issue{
				Id:              issueID,
				Slice:           &corev1.SliceRef{Account: in.Slice.GetAccount(), Slice: in.Slice.GetSlice()},
				Number:          nextNum,
				Title:           title,
				Body:            strings.TrimSpace(in.Body),
				Status:          "open",
				AuthorSubjectId: author,
				Labels:          labels,
				Assignees:       assignees,
				Attribution:     attr.ToProto(),
				CreatedAt:       formatTime(now),
				UpdatedAt:       formatTime(now),
			}, nil
		})
	})
}

func isIssueNumberConflict(err error) bool {
	if !isUniqueViolation(err) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.ConstraintName == "" ||
			pgErr.ConstraintName == "issues_slice_id_number_key" ||
			strings.Contains(pgErr.ConstraintName, "slice_id_number")
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		msg := strings.ToLower(mysqlErr.Message)
		return strings.Contains(msg, "uq_issues_slice_number") ||
			strings.Contains(msg, "issues_slice_id_number_key") ||
			strings.Contains(msg, "slice_id")
	}
	return true
}

func retryCreateIssueNumber(ctx context.Context, attempts int, baseWait time.Duration, run func() (*corev1.Issue, error)) (*corev1.Issue, error) {
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		iss, err := run()
		if err == nil {
			return iss, nil
		}
		lastErr = err
		if !isIssueNumberConflict(err) || attempt == attempts-1 {
			return nil, err
		}
		if baseWait > 0 {
			wait := time.Duration(attempt+1) * baseWait
			if wait > createIssueRetryMaxWait {
				wait = createIssueRetryMaxWait
			}
			if jitter := wait / 2; jitter > 0 {
				wait += time.Duration(rand.Int64N(int64(jitter)))
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		} else if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

const issueSelectColumns = `
	i.id, i.account, i.slice_name, i.number, i.title, i.body, i.status,
	i.author_subject_id, i.labels, i.assignees,
	i.closed_by_subject_id, i.closed_by_changeset_id, i.closed_at,
	i.claimed_by_subject_id, i.claim_run_id, i.claim_expires_at,
	i.acting_subject_id, i.controller_subject_id, i.key_id, i.daemon_id, i.conversation_id,
	i.created_at, i.updated_at,
	(select count(*) from issue_comments ic where ic.issue_id = i.id)
`

func scanIssueRow(row scanner) (*corev1.Issue, error) {
	var iss corev1.Issue
	var account, sliceName string
	var labelsJSON, assigneesJSON []byte
	var closedAt, claimExpiresAt sql.NullTime
	var attr storage.ActorAttribution
	var createdAt, updatedAt time.Time
	if err := row.Scan(
		&iss.Id, &account, &sliceName, &iss.Number, &iss.Title, &iss.Body, &iss.Status,
		&iss.AuthorSubjectId, &labelsJSON, &assigneesJSON,
		&iss.ClosedBySubjectId, &iss.ClosedByChangesetId, &closedAt,
		&iss.ClaimedBySubjectId, &iss.ClaimRunId, &claimExpiresAt,
		&attr.ActingSubjectID, &attr.ControllerSubjectID, &attr.KeyID, &attr.DaemonID, &attr.ConversationID,
		&createdAt, &updatedAt, &iss.CommentCount,
	); err != nil {
		return nil, err
	}
	iss.Slice = &corev1.SliceRef{Account: account, Slice: sliceName}
	if len(labelsJSON) > 0 {
		_ = decodeJSON(labelsJSON, &iss.Labels)
	}
	if len(assigneesJSON) > 0 {
		_ = decodeJSON(assigneesJSON, &iss.Assignees)
	}
	if closedAt.Valid {
		iss.ClosedAt = formatTime(closedAt.Time)
	}
	if iss.ClosedByChangesetId != "" {
		iss.ClosedByChangesetHandle = storage.ShortChangesetID(iss.ClosedByChangesetId)
	}
	if claimExpiresAt.Valid && claimExpiresAt.Time.After(time.Now().UTC()) {
		iss.ClaimExpiresAt = formatTime(claimExpiresAt.Time)
	} else {
		// Expired claims are surfaced as unclaimed to callers.
		iss.ClaimedBySubjectId = ""
		iss.ClaimRunId = ""
		iss.ClaimExpiresAt = ""
	}
	if attr.ActingSubjectID == "" {
		attr.ActingSubjectID = iss.AuthorSubjectId
	}
	iss.Attribution = attr.ToProto()
	iss.CreatedAt = formatTime(createdAt)
	iss.UpdatedAt = formatTime(updatedAt)
	return &iss, nil
}

func (s *IssueStore) GetIssue(ctx context.Context, id string) (*corev1.Issue, error) {
	return s.getIssueWith(ctx, s.readDB(), id)
}

func (s *IssueStore) getIssueWith(ctx context.Context, q *sql.DB, id string) (*corev1.Issue, error) {
	iss, err := scanIssueRow(q.QueryRowContext(ctx, `
		select `+issueSelectColumns+`
		from issues i
		where i.id = $1
	`, strings.TrimSpace(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := s.populateLinkedChangesetsWith(ctx, q, iss); err != nil {
		return nil, err
	}
	return iss, nil
}

func (s *IssueStore) GetIssueByNumber(ctx context.Context, sliceID string, number int64) (*corev1.Issue, error) {
	db := s.readDB()
	iss, err := scanIssueRow(db.QueryRowContext(ctx, `
		select `+issueSelectColumns+`
		from issues i
		where i.slice_id = $1 and i.number = $2
	`, strings.TrimSpace(sliceID), number))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := s.populateLinkedChangesetsWith(ctx, db, iss); err != nil {
		return nil, err
	}
	return iss, nil
}

func (s *IssueStore) ListIssues(ctx context.Context, filter storage.ListIssuesFilter) (storage.IssueListResult, error) {
	sliceIDs := make([]string, 0, 1+len(filter.SliceIDs))
	seen := make(map[string]struct{}, 1+len(filter.SliceIDs))
	addSliceID := func(raw string) {
		id := strings.TrimSpace(raw)
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		sliceIDs = append(sliceIDs, id)
	}
	addSliceID(filter.SliceID)
	for _, id := range filter.SliceIDs {
		addSliceID(id)
	}
	if len(sliceIDs) == 0 {
		return storage.IssueListResult{}, fmt.Errorf("%w: slice_id is required", ErrInvalid)
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	statusFilter := strings.ToLower(strings.TrimSpace(filter.Status))
	if statusFilter == "" {
		statusFilter = "open"
	}

	db := s.readDB()
	inSQL, inArgs := inClauseStrings(1, sliceIDs)
	slicePred := "slice_id = $1"
	if len(sliceIDs) > 1 {
		slicePred = "slice_id in (" + inSQL + ")"
	}
	var openCount, closedCount int32
	cRows, err := db.QueryContext(ctx, `
		select status, count(*)
		from issues
		where `+slicePred+`
		group by status
	`, inArgs...)
	if err != nil {
		return storage.IssueListResult{}, err
	}
	for cRows.Next() {
		var st string
		var cnt int32
		if err := cRows.Scan(&st, &cnt); err != nil {
			cRows.Close()
			return storage.IssueListResult{}, err
		}
		if st == "closed" {
			closedCount = cnt
		} else {
			openCount += cnt
		}
	}
	if err := cRows.Err(); err != nil {
		cRows.Close()
		return storage.IssueListResult{}, err
	}
	cRows.Close()

	selectSlicePred := "i.slice_id = $1"
	if len(sliceIDs) > 1 {
		selectSlicePred = "i.slice_id in (" + inSQL + ")"
	}
	where := []string{selectSlicePred}
	args := append([]any(nil), inArgs...)
	if statusFilter == "open" || statusFilter == "closed" {
		args = append(args, statusFilter)
		where = append(where, fmt.Sprintf("i.status = $%d", len(args)))
	}
	if authorFilter := strings.TrimSpace(filter.AuthorSubjectID); authorFilter != "" {
		args = append(args, authorFilter)
		where = append(where, fmt.Sprintf("i.author_subject_id = $%d", len(args)))
	}
	args = append(args, limit*4)
	rows, err := db.QueryContext(ctx, `
		select `+issueSelectColumns+`
		from issues i
		where `+strings.Join(where, " and ")+`
		order by i.updated_at desc, i.number desc
		limit `+fmt.Sprintf("$%d", len(args))+`
	`, args...)
	if err != nil {
		return storage.IssueListResult{}, err
	}
	defer rows.Close()

	labelFilter := strings.ToLower(strings.TrimSpace(filter.Label))
	assigneeFilter := strings.TrimSpace(filter.Assignee)
	queryFilter := strings.ToLower(strings.TrimSpace(filter.Query))

	out := make([]*corev1.Issue, 0)
	for rows.Next() {
		iss, err := scanIssueRow(rows)
		if err != nil {
			return storage.IssueListResult{}, err
		}
		if labelFilter != "" && !slices.ContainsFunc(iss.Labels, func(l string) bool { return strings.ToLower(l) == labelFilter }) {
			continue
		}
		if assigneeFilter != "" && !slices.Contains(iss.Assignees, assigneeFilter) {
			continue
		}
		if queryFilter != "" {
			numStr := fmt.Sprintf("#%d", iss.Number)
			if !strings.Contains(strings.ToLower(iss.Title), queryFilter) &&
				!strings.Contains(strings.ToLower(iss.Body), queryFilter) &&
				!strings.Contains(numStr, queryFilter) {
				continue
			}
		}
		out = append(out, iss)
		if len(out) >= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return storage.IssueListResult{}, err
	}
	if err := s.populateLinkedChangesetsWith(ctx, db, out...); err != nil {
		return storage.IssueListResult{}, err
	}
	return storage.IssueListResult{
		Issues:      out,
		OpenCount:   openCount,
		ClosedCount: closedCount,
	}, nil
}

func (s *IssueStore) UpdateIssue(ctx context.Context, in storage.UpdateIssueInput) (*corev1.Issue, error) {
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalid)
	}
	err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var curTitle, curBody, curStatus, curClosedBy, curClosedCS string
		var labelsJSON, assigneesJSON []byte
		var curClosedAt sql.NullTime
		err := tx.QueryRowContext(ctx, `
			select title, body, status, labels, assignees, closed_by_subject_id, closed_by_changeset_id, closed_at
			from issues
			where id = $1
			for update
		`, id).Scan(&curTitle, &curBody, &curStatus, &labelsJSON, &assigneesJSON, &curClosedBy, &curClosedCS, &curClosedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var labels, assignees []string
		_ = decodeJSON(labelsJSON, &labels)
		_ = decodeJSON(assigneesJSON, &assignees)

		nextTitle := curTitle
		if in.Title != nil {
			t := strings.TrimSpace(*in.Title)
			if t == "" {
				return fmt.Errorf("%w: title cannot be empty", ErrInvalid)
			}
			if len(t) > 500 {
				t = t[:500]
			}
			nextTitle = t
		}
		nextBody := curBody
		if in.Body != nil {
			nextBody = strings.TrimSpace(*in.Body)
		}
		nextStatus := curStatus
		nextClosedBy := curClosedBy
		nextClosedCS := curClosedCS
		nextClosedAt := curClosedAt
		now := time.Now().UTC().Truncate(time.Microsecond)
		if in.Status != nil {
			st := strings.ToLower(strings.TrimSpace(*in.Status))
			if st != "open" && st != "closed" {
				return fmt.Errorf("%w: status must be open or closed", ErrInvalid)
			}
			nextStatus = st
			if st == "closed" && curStatus != "closed" {
				nextClosedBy = strings.TrimSpace(in.ActorSubjectID)
				nextClosedCS = strings.TrimSpace(in.ClosedByChangeset)
				nextClosedAt = sql.NullTime{Time: now, Valid: true}
			} else if st == "open" {
				nextClosedBy = ""
				nextClosedCS = ""
				nextClosedAt = sql.NullTime{}
			}
		}
		if in.UpdateLabels {
			labels = normalizeIssueLabels(in.Labels)
		}
		if in.UpdateAssignees {
			assignees = normalizeIssueAssignees(in.Assignees)
		}
		_, err = tx.ExecContext(ctx, `
			update issues
			set title = $1, body = $2, status = $3, labels = $4, assignees = $5,
			    closed_by_subject_id = $6, closed_by_changeset_id = $7, closed_at = $8, updated_at = $9
			where id = $10
		`, nextTitle, nextBody, nextStatus, jsonVal(labels), jsonVal(assignees),
			nextClosedBy, nextClosedCS, nextClosedAt, now, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.getIssueWith(ctx, s.db, id)
}

func (s *IssueStore) CreateIssueComment(ctx context.Context, issueID, authorSubjectID, body string) (*corev1.IssueComment, error) {
	issueID = strings.TrimSpace(issueID)
	author := strings.TrimSpace(authorSubjectID)
	body = strings.TrimSpace(body)
	if issueID == "" || author == "" || body == "" {
		return nil, fmt.Errorf("%w: issue_id, author, and body are required", ErrInvalid)
	}
	commentID, err := objectid.RandomID("icm")
	if err != nil {
		return nil, err
	}
	return inTx(ctx, s.db, func(tx *sql.Tx) (*corev1.IssueComment, error) {
		var exists string
		if err := tx.QueryRowContext(ctx, `select id from issues where id = $1`, issueID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		} else if err != nil {
			return nil, err
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		attr := resolveAttributionQuery(ctx, tx, author)
		if _, err := tx.ExecContext(ctx, `
			insert into issue_comments(
				id, issue_id, author_subject_id, body,
				acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
				created_at, updated_at
			)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10)
		`, commentID, issueID, author, body,
			attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID, now); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `update issues set updated_at = $1 where id = $2`, now, issueID); err != nil {
			return nil, err
		}
		return &corev1.IssueComment{
			Id:              commentID,
			IssueId:         issueID,
			AuthorSubjectId: author,
			Body:            body,
			Attribution:     attr.ToProto(),
			CreatedAt:       formatTime(now),
			UpdatedAt:       formatTime(now),
		}, nil
	})
}

func (s *IssueStore) ListIssueComments(ctx context.Context, issueID string) ([]*corev1.IssueComment, error) {
	rows, err := s.readDB().QueryContext(ctx, `
		select id, issue_id, author_subject_id, body,
		       acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
		       created_at, updated_at
		from issue_comments
		where issue_id = $1
		order by created_at asc, id asc
	`, strings.TrimSpace(issueID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*corev1.IssueComment, 0)
	for rows.Next() {
		var c corev1.IssueComment
		var attr storage.ActorAttribution
		var createdAt, updatedAt time.Time
		if err := rows.Scan(
			&c.Id, &c.IssueId, &c.AuthorSubjectId, &c.Body,
			&attr.ActingSubjectID, &attr.ControllerSubjectID, &attr.KeyID, &attr.DaemonID, &attr.ConversationID,
			&createdAt, &updatedAt,
		); err != nil {
			return nil, err
		}
		if attr.ActingSubjectID == "" {
			attr.ActingSubjectID = c.AuthorSubjectId
		}
		c.Attribution = attr.ToProto()
		c.CreatedAt = formatTime(createdAt)
		c.UpdatedAt = formatTime(updatedAt)
		out = append(out, &c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *IssueStore) SyncChangesetIssueLinks(ctx context.Context, sliceID, changesetID string, links []storage.IssueRefLink) error {
	sliceID = strings.TrimSpace(sliceID)
	changesetID = strings.TrimSpace(changesetID)
	if sliceID == "" || changesetID == "" {
		return nil
	}
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `delete from issue_changeset_links where changeset_id = $1`, changesetID); err != nil {
			return err
		}
		if len(links) == 0 {
			return nil
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		upsertSQL := dialectForDB(s.db).UpsertDoUpdateSQL(
			"issue_changeset_links",
			[]string{"issue_id", "changeset_id", "relation", "created_at"},
			[]string{"issue_id", "changeset_id"},
			[]string{"relation"},
			1,
		)
		for _, link := range links {
			var issueID string
			err := tx.QueryRowContext(ctx, `select id from issues where slice_id = $1 and number = $2`, sliceID, link.Number).Scan(&issueID)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			rel := link.Relation
			if rel != "fixes" {
				rel = "mentions"
			}
			if _, err := tx.ExecContext(ctx, upsertSQL, issueID, changesetID, rel, now); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *IssueStore) ListLinkedIssuesForChangeset(ctx context.Context, changesetID string) ([]*corev1.ChangesetLinkedIssue, error) {
	changesetID = strings.TrimSpace(changesetID)
	if changesetID == "" {
		return nil, nil
	}
	rows, err := s.readDB().QueryContext(ctx, `
		select i.id, i.account, i.slice_name, i.number, i.title, i.status, l.relation
		from issue_changeset_links l
		join issues i on i.id = l.issue_id
		where l.changeset_id = $1
		order by case when l.relation = 'fixes' then 0 else 1 end, i.number asc, i.id asc
	`, changesetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*corev1.ChangesetLinkedIssue
	for rows.Next() {
		var id, account, sliceName, title, status, relation string
		var number int64
		if err := rows.Scan(&id, &account, &sliceName, &number, &title, &status, &relation); err != nil {
			return nil, err
		}
		out = append(out, &corev1.ChangesetLinkedIssue{
			IssueId:  id,
			Slice:    &corev1.SliceRef{Account: account, Slice: sliceName},
			Number:   number,
			Title:    title,
			Status:   status,
			Relation: relation,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *IssueStore) CloseFixedIssuesForChangeset(ctx context.Context, changesetID, actorSubjectID string) ([]*corev1.Issue, error) {
	changesetID = strings.TrimSpace(changesetID)
	if changesetID == "" {
		return nil, nil
	}
	var closedIDs []string
	err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			select i.id
			from issue_changeset_links l
			join issues i on i.id = l.issue_id
			where l.changeset_id = $1 and l.relation = 'fixes' and i.status = 'open'
		`, changesetID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			closedIDs = append(closedIDs, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(closedIDs) == 0 {
			return nil
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		for _, id := range closedIDs {
			if _, err := tx.ExecContext(ctx, `
				update issues
				set status = 'closed',
				    closed_by_subject_id = $1,
				    closed_by_changeset_id = $2,
				    closed_at = $3,
				    updated_at = $3
				where id = $4 and status = 'open'
			`, strings.TrimSpace(actorSubjectID), changesetID, now, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || len(closedIDs) == 0 {
		return nil, err
	}
	out := make([]*corev1.Issue, 0, len(closedIDs))
	for _, id := range closedIDs {
		if iss, gerr := s.getIssueWith(ctx, s.db, id); gerr == nil && iss != nil {
			out = append(out, iss)
		}
	}
	return out, nil
}

func (s *IssueStore) populateLinkedChangesets(ctx context.Context, issues ...*corev1.Issue) error {
	return s.populateLinkedChangesetsWith(ctx, s.readDB(), issues...)
}

func (s *IssueStore) populateLinkedChangesetsWith(ctx context.Context, q *sql.DB, issues ...*corev1.Issue) error {
	if len(issues) == 0 {
		return nil
	}
	byID := make(map[string]*corev1.Issue, len(issues))
	ids := make([]string, 0, len(issues))
	for _, iss := range issues {
		if iss == nil || iss.Id == "" {
			continue
		}
		byID[iss.Id] = iss
		ids = append(ids, iss.Id)
	}
	if len(ids) == 0 {
		return nil
	}
	return sqldb.ChunkSlice(ids, 500, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := q.QueryContext(ctx, `
			select l.issue_id, c.id, c.title, c.status, l.relation
			from issue_changeset_links l
			join changesets c on c.id = l.changeset_id
			where l.issue_id in (`+inSQL+`)
			order by l.created_at asc, c.id asc
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var issueID, csID, title, status, relation string
			if err := rows.Scan(&issueID, &csID, &title, &status, &relation); err != nil {
				return err
			}
			if iss := byID[issueID]; iss != nil {
				iss.LinkedChangesets = append(iss.LinkedChangesets, &corev1.IssueLinkedChangeset{
					ChangesetId: csID,
					Handle:      storage.ShortChangesetID(csID),
					Title:       title,
					Status:      status,
					Relation:    relation,
				})
			}
		}
		return rows.Err()
	})
}

func (s *IssueStore) ClaimIssue(ctx context.Context, in storage.ClaimIssueInput) (*corev1.Issue, error) {
	id := strings.TrimSpace(in.ID)
	actor := strings.TrimSpace(in.ActorSubjectID)
	runID := strings.TrimSpace(in.RunID)
	if id == "" || actor == "" {
		return nil, fmt.Errorf("%w: issue id and actor are required", ErrInvalid)
	}
	lease := in.LeaseDuration
	if lease <= 0 {
		lease = 30 * time.Minute
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	expiresAt := now.Add(lease)
	res, err := s.db.ExecContext(ctx, `
		update issues
		set claimed_by_subject_id = $1,
		    claim_run_id = $2,
		    claim_expires_at = $3,
		    updated_at = $4
		where id = $5
		  and status = 'open'
		  and (
		      claimed_by_subject_id = ''
		      or claim_expires_at is null
		      or claim_expires_at <= $4
		      or (claimed_by_subject_id = $1 and claim_run_id = $2)
		  )
	`, actor, runID, expiresAt, now, id)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		cur, gerr := s.getIssueWith(ctx, s.db, id)
		if gerr != nil {
			return nil, gerr
		}
		if cur.GetStatus() != "open" {
			return nil, fmt.Errorf("%w: issue #%d is %s and cannot be claimed", storage.ErrConflict, cur.GetNumber(), cur.GetStatus())
		}
		return nil, fmt.Errorf("%w: issue #%d is already claimed until %s", storage.ErrConflict, cur.GetNumber(), cur.GetClaimExpiresAt())
	}
	return s.getIssueWith(ctx, s.db, id)
}

func (s *IssueStore) RenewIssueClaim(ctx context.Context, in storage.RenewIssueClaimInput) (*corev1.Issue, error) {
	id := strings.TrimSpace(in.ID)
	actor := strings.TrimSpace(in.ActorSubjectID)
	runID := strings.TrimSpace(in.RunID)
	if id == "" || actor == "" {
		return nil, fmt.Errorf("%w: issue id and actor are required", ErrInvalid)
	}
	lease := in.LeaseDuration
	if lease <= 0 {
		lease = 30 * time.Minute
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	expiresAt := now.Add(lease)
	res, err := s.db.ExecContext(ctx, `
		update issues
		set claim_expires_at = $1,
		    updated_at = $2
		where id = $3
		  and claimed_by_subject_id = $4
		  and ($5 = '' or claim_run_id = $5)
		  and claim_expires_at is not null
		  and claim_expires_at > $2
	`, expiresAt, now, id, actor, runID)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		if _, gerr := s.getIssueWith(ctx, s.db, id); gerr != nil {
			return nil, gerr
		}
		return nil, fmt.Errorf("%w: caller does not hold an active claim on this issue", storage.ErrConflict)
	}
	return s.getIssueWith(ctx, s.db, id)
}

func (s *IssueStore) ReleaseIssueClaim(ctx context.Context, in storage.ReleaseIssueClaimInput) (*corev1.Issue, error) {
	id := strings.TrimSpace(in.ID)
	actor := strings.TrimSpace(in.ActorSubjectID)
	if id == "" || actor == "" {
		return nil, fmt.Errorf("%w: issue id and actor are required", ErrInvalid)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	var res sql.Result
	var err error
	if in.Force {
		res, err = s.db.ExecContext(ctx, `
			update issues
			set claimed_by_subject_id = '',
			    claim_run_id = '',
			    claim_expires_at = null,
			    updated_at = $1
			where id = $2
		`, now, id)
	} else {
		res, err = s.db.ExecContext(ctx, `
			update issues
			set claimed_by_subject_id = '',
			    claim_run_id = '',
			    claim_expires_at = null,
			    updated_at = $1
			where id = $2
			  and (claimed_by_subject_id = '' or claimed_by_subject_id = $3 or claim_expires_at is null or claim_expires_at <= $1)
		`, now, id, actor)
	}
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		if _, gerr := s.getIssueWith(ctx, s.db, id); gerr != nil {
			return nil, gerr
		}
		return nil, fmt.Errorf("%w: issue claim is held by another subject", storage.ErrConflict)
	}
	return s.getIssueWith(ctx, s.db, id)
}
