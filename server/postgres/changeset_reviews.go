package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

const maxReproPatchBytes = 64 * 1024

func normalizeThreadSeverity(raw string) (string, error) {
	sev := strings.ToLower(strings.TrimSpace(raw))
	switch sev {
	case "", "p0", "p1", "p2", "p3", "nit":
		return sev, nil
	default:
		return "", fmt.Errorf("%w: invalid review thread severity %q", ErrInvalid, raw)
	}
}

const reviewThreadSelectColumns = `id, changeset_id, patchset_id, path, side, start_line, end_line, status,
			       resolved_by_subject_id, resolved_at, created_by_subject_id, created_at, updated_at,
			       severity, addressed_in_patchset_id, reopen_count, coalesce(repro_patch, '')`

const reviewCommentSelectColumns = `id, thread_id, changeset_id, author_subject_id, body, suggestion,
			       acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
			       actor_model, actor_model_family, actor_model_attested,
			       created_at, updated_at`

func (s *ChangesetStore) ListReviewThreads(ctx context.Context, changesetID, statusFilter string) ([]*corev1.ReviewThread, error) {
	db := s.readDB()
	changesetID, err := s.resolveChangesetSelectorWith(ctx, db, changesetID)
	if err != nil {
		return nil, err
	}
	statusFilter = strings.ToLower(strings.TrimSpace(statusFilter))
	if statusFilter != "" && statusFilter != "open" && statusFilter != "addressed" && statusFilter != "resolved" {
		return nil, fmt.Errorf("%w: invalid review thread status %q", ErrInvalid, statusFilter)
	}

	var rows *sql.Rows
	if statusFilter != "" {
		rows, err = db.QueryContext(ctx, `
			select `+reviewThreadSelectColumns+`
			from changeset_review_threads
			where changeset_id = $1 and status = $2
			order by created_at asc, id asc
		`, changesetID, statusFilter)
	} else {
		rows, err = db.QueryContext(ctx, `
			select `+reviewThreadSelectColumns+`
			from changeset_review_threads
			where changeset_id = $1
			order by created_at asc, id asc
		`, changesetID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	threads := make([]*corev1.ReviewThread, 0)
	byID := make(map[string]*corev1.ReviewThread)
	threadIDs := make([]string, 0)
	for rows.Next() {
		th, err := scanReviewThread(rows)
		if err != nil {
			return nil, err
		}
		threads = append(threads, th)
		byID[th.Id] = th
		threadIDs = append(threadIDs, th.Id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(threadIDs) == 0 {
		return threads, nil
	}

	if err := sqldb.ChunkSlice(threadIDs, 500, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		cRows, err := db.QueryContext(ctx, `
			select `+reviewCommentSelectColumns+`
			from changeset_review_comments
			where thread_id in (`+inSQL+`)
			order by created_at asc, id asc
		`, args...)
		if err != nil {
			return err
		}
		defer cRows.Close()
		for cRows.Next() {
			c, err := scanReviewComment(cRows)
			if err != nil {
				return err
			}
			if th := byID[c.ThreadId]; th != nil {
				th.Comments = append(th.Comments, c)
			}
		}
		return cRows.Err()
	}); err != nil {
		return nil, err
	}

	return threads, nil
}

func (s *ChangesetStore) CreateReviewThread(ctx context.Context, in storage.CreateReviewThreadInput) (*corev1.ReviewThread, error) {
	changesetID, err := s.resolveChangesetSelector(ctx, in.ChangesetID)
	if err != nil {
		return nil, err
	}
	author := strings.TrimSpace(in.AuthorSubjectID)
	body := strings.TrimSpace(in.Body)
	if author == "" {
		return nil, fmt.Errorf("%w: author is required", ErrInvalid)
	}
	if body == "" && strings.TrimSpace(in.Suggestion) == "" {
		return nil, fmt.Errorf("%w: comment body or suggestion is required", ErrInvalid)
	}
	severity, err := normalizeThreadSeverity(in.Severity)
	if err != nil {
		return nil, err
	}
	if len(in.ReproPatch) > maxReproPatchBytes {
		return nil, fmt.Errorf("%w: repro_patch exceeds %d bytes", ErrInvalid, maxReproPatchBytes)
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
			return nil, fmt.Errorf("%w: side must be new or old", ErrInvalid)
		}
		if startLine < 0 || endLine < 0 {
			return nil, fmt.Errorf("%w: line numbers must be non-negative", ErrInvalid)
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

	threadID, err := objectid.RandomID("thr")
	if err != nil {
		return nil, err
	}
	commentID, err := objectid.RandomID("rcm")
	if err != nil {
		return nil, err
	}

	return inTx(ctx, s.db, func(tx *sql.Tx) (*corev1.ReviewThread, error) {
		var currentPatchsetID string
		err := tx.QueryRowContext(ctx, `
			select coalesce(current_patchset_id, '')
			from changesets
			where id = $1
		`, changesetID).Scan(&currentPatchsetID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		patchsetID := strings.TrimSpace(in.PatchsetID)
		if patchsetID == "" {
			patchsetID = currentPatchsetID
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		attr := resolveAttributionQuery(ctx, tx, author)
		if _, err := tx.ExecContext(ctx, `
			insert into changeset_review_threads(
				id, changeset_id, patchset_id, path, side, start_line, end_line, status,
				resolved_by_subject_id, resolved_at, created_by_subject_id, created_at, updated_at,
				severity, addressed_in_patchset_id, reopen_count, repro_patch
			)
			values ($1, $2, $3, $4, $5, $6, $7, 'open', '', null, $8, $9, $9, $10, '', 0, $11)
		`, threadID, changesetID, patchsetID, threadPath, side, startLine, endLine, author, now, severity, in.ReproPatch); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `
			insert into changeset_review_comments(
				id, thread_id, changeset_id, author_subject_id, body, suggestion,
				acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
				actor_model, actor_model_family, actor_model_attested,
				created_at, updated_at
			)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $15)
		`, commentID, threadID, changesetID, author, body, in.Suggestion,
			attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID,
			attr.Model, attr.ModelFamily, attr.ModelAttested, now); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `update changesets set updated_at = $1 where id = $2`, now, changesetID); err != nil {
			return nil, err
		}
		return &corev1.ReviewThread{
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
			CreatedAt:          formatTime(now),
			UpdatedAt:          formatTime(now),
			Comments: []*corev1.ReviewComment{{
				Id:              commentID,
				ThreadId:        threadID,
				ChangesetId:     changesetID,
				AuthorSubjectId: author,
				Body:            body,
				Suggestion:      in.Suggestion,
				Attribution:     attr.ToProto(),
				CreatedAt:       formatTime(now),
				UpdatedAt:       formatTime(now),
			}},
		}, nil
	})
}

func (s *ChangesetStore) ReplyReviewThread(ctx context.Context, in storage.ReplyReviewThreadInput) (*corev1.ReviewComment, error) {
	changesetID, err := s.resolveChangesetSelector(ctx, in.ChangesetID)
	if err != nil {
		return nil, err
	}
	threadID := strings.TrimSpace(in.ThreadID)
	author := strings.TrimSpace(in.AuthorSubjectID)
	body := strings.TrimSpace(in.Body)
	if threadID == "" {
		return nil, fmt.Errorf("%w: thread_id is required", ErrInvalid)
	}
	if author == "" {
		return nil, fmt.Errorf("%w: author is required", ErrInvalid)
	}
	if body == "" && strings.TrimSpace(in.Suggestion) == "" {
		return nil, fmt.Errorf("%w: comment body or suggestion is required", ErrInvalid)
	}

	commentID, err := objectid.RandomID("rcm")
	if err != nil {
		return nil, err
	}

	return inTx(ctx, s.db, func(tx *sql.Tx) (*corev1.ReviewComment, error) {
		var exists string
		err := tx.QueryRowContext(ctx, `
			select id from changeset_review_threads
			where id = $1 and changeset_id = $2
		`, threadID, changesetID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		attr := resolveAttributionQuery(ctx, tx, author)
		if _, err := tx.ExecContext(ctx, `
			insert into changeset_review_comments(
				id, thread_id, changeset_id, author_subject_id, body, suggestion,
				acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
				actor_model, actor_model_family, actor_model_attested,
				created_at, updated_at
			)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $15)
		`, commentID, threadID, changesetID, author, body, in.Suggestion,
			attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID,
			attr.Model, attr.ModelFamily, attr.ModelAttested, now); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `update changeset_review_threads set updated_at = $1 where id = $2`, now, threadID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `update changesets set updated_at = $1 where id = $2`, now, changesetID); err != nil {
			return nil, err
		}
		return &corev1.ReviewComment{
			Id:              commentID,
			ThreadId:        threadID,
			ChangesetId:     changesetID,
			AuthorSubjectId: author,
			Body:            body,
			Suggestion:      in.Suggestion,
			Attribution:     attr.ToProto(),
			CreatedAt:       formatTime(now),
			UpdatedAt:       formatTime(now),
		}, nil
	})
}

func (s *ChangesetStore) SetReviewThreadStatus(ctx context.Context, changesetID, threadID, status, actorSubjectID, addressedInPatchsetID string) (*corev1.ReviewThread, error) {
	changesetID, err := s.resolveChangesetSelector(ctx, changesetID)
	if err != nil {
		return nil, err
	}
	threadID = strings.TrimSpace(threadID)
	status = strings.ToLower(strings.TrimSpace(status))
	if threadID == "" {
		return nil, fmt.Errorf("%w: thread_id is required", ErrInvalid)
	}
	if status != "open" && status != "addressed" && status != "resolved" {
		return nil, fmt.Errorf("%w: status must be open, addressed, or resolved", ErrInvalid)
	}

	var updated *corev1.ReviewThread
	err = execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var prevStatus string
		if qerr := tx.QueryRowContext(ctx, `
			select status from changeset_review_threads
			where id = $1 and changeset_id = $2
			for update
		`, threadID, changesetID).Scan(&prevStatus); errors.Is(qerr, sql.ErrNoRows) {
			return ErrNotFound
		} else if qerr != nil {
			return qerr
		}

		now := time.Now().UTC().Truncate(time.Microsecond)
		var execErr error
		switch status {
		case "resolved":
			_, execErr = tx.ExecContext(ctx, `
				update changeset_review_threads
				set status = 'resolved', resolved_by_subject_id = $1, resolved_at = $2, updated_at = $2
				where id = $3 and changeset_id = $4
			`, strings.TrimSpace(actorSubjectID), now, threadID, changesetID)
		case "addressed":
			psID := strings.TrimSpace(addressedInPatchsetID)
			if psID == "" {
				_ = tx.QueryRowContext(ctx, `select coalesce(current_patchset_id, '') from changesets where id = $1`, changesetID).Scan(&psID)
			}
			_, execErr = tx.ExecContext(ctx, `
				update changeset_review_threads
				set status = 'addressed', resolved_by_subject_id = '', resolved_at = null,
				    addressed_in_patchset_id = $1, updated_at = $2
				where id = $3 and changeset_id = $4
			`, psID, now, threadID, changesetID)
		case "open":
			reopenInc := 0
			if prevStatus == "addressed" || prevStatus == "resolved" {
				reopenInc = 1
			}
			_, execErr = tx.ExecContext(ctx, `
				update changeset_review_threads
				set status = 'open', resolved_by_subject_id = '', resolved_at = null,
				    reopen_count = reopen_count + $1, updated_at = $2
				where id = $3 and changeset_id = $4
			`, reopenInc, now, threadID, changesetID)
		}
		if execErr != nil {
			return execErr
		}
		th, qerr := scanReviewThread(tx.QueryRowContext(ctx, `
			select `+reviewThreadSelectColumns+`
			from changeset_review_threads
			where id = $1 and changeset_id = $2
		`, threadID, changesetID))
		if qerr != nil {
			return qerr
		}
		cRows, qerr := tx.QueryContext(ctx, `
			select `+reviewCommentSelectColumns+`
			from changeset_review_comments
			where thread_id = $1
			order by created_at asc, id asc
		`, threadID)
		if qerr != nil {
			return qerr
		}
		defer cRows.Close()
		for cRows.Next() {
			c, serr := scanReviewComment(cRows)
			if serr != nil {
				return serr
			}
			th.Comments = append(th.Comments, c)
		}
		if err := cRows.Err(); err != nil {
			return err
		}
		updated = th
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *ChangesetStore) SubmitChangesetReview(ctx context.Context, in storage.SubmitReviewInput) (*corev1.ChangesetReview, error) {
	changesetID, err := s.resolveChangesetSelector(ctx, in.ChangesetID)
	if err != nil {
		return nil, err
	}
	subjectID := strings.TrimSpace(in.SubjectID)
	verdict := strings.ToLower(strings.TrimSpace(in.Verdict))
	body := strings.TrimSpace(in.Body)
	if subjectID == "" {
		return nil, fmt.Errorf("%w: subject is required", ErrInvalid)
	}
	switch verdict {
	case "approved", "changes_requested", "commented":
	default:
		return nil, fmt.Errorf("%w: verdict must be approved, changes_requested, or commented", ErrInvalid)
	}
	if verdict == "commented" && body == "" {
		return nil, fmt.Errorf("%w: review body is required when verdict is commented", ErrInvalid)
	}

	reviewID, err := objectid.RandomID("rev")
	if err != nil {
		return nil, err
	}

	return inTx(ctx, s.db, func(tx *sql.Tx) (*corev1.ChangesetReview, error) {
		var patchsetID, csStatus string
		err := tx.QueryRowContext(ctx, `
			select coalesce(current_patchset_id, ''), status
			from changesets
			where id = $1
			for update
		`, changesetID).Scan(&patchsetID, &csStatus)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if verdict == "approved" || verdict == "changes_requested" {
			if patchsetID == "" {
				return nil, fmt.Errorf("%w: changeset has no current patchset", ErrConflict)
			}
			if csStatus != "draft" {
				return nil, ErrConflict
			}
		}

		now := time.Now().UTC().Truncate(time.Microsecond)
		attr := resolveAttributionQuery(ctx, tx, subjectID)

		if verdict == "approved" {
			approveSQL := dialectForDB(s.db).UpsertDoNothingSQL(
				"approvals",
				[]string{
					"changeset_id", "patchset_id", "subject_id", "created_at",
					"acting_subject_id", "controller_subject_id", "key_id", "daemon_id", "conversation_id",
					"actor_model", "actor_model_family", "actor_model_attested",
				},
				[]string{"changeset_id", "patchset_id", "subject_id"},
				1,
			)
			if _, err := tx.ExecContext(ctx, approveSQL, changesetID, patchsetID, subjectID, now,
				attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID,
				attr.Model, attr.ModelFamily, attr.ModelAttested); err != nil {
				return nil, err
			}
			if err := clearRequirementBlockTx(ctx, tx, changesetID, patchsetID); err != nil {
				return nil, err
			}
		} else if verdict == "changes_requested" {
			// Requesting changes revokes any prior approval by this reviewer on the current patchset.
			if _, err := tx.ExecContext(ctx, `
				delete from approvals
				where changeset_id = $1 and patchset_id = $2 and subject_id = $3
			`, changesetID, patchsetID, subjectID); err != nil {
				return nil, err
			}
		}

		if _, err := tx.ExecContext(ctx, `
			insert into changeset_reviews(
				id, changeset_id, patchset_id, subject_id, verdict, body,
				acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
				actor_model, actor_model_family, actor_model_attested,
				created_at
			)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		`, reviewID, changesetID, patchsetID, subjectID, verdict, body,
			attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID,
			attr.Model, attr.ModelFamily, attr.ModelAttested, now); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `update changesets set updated_at = $1 where id = $2`, now, changesetID); err != nil {
			return nil, err
		}

		return &corev1.ChangesetReview{
			Id:          reviewID,
			ChangesetId: changesetID,
			PatchsetId:  patchsetID,
			SubjectId:   subjectID,
			Verdict:     verdict,
			Body:        body,
			Attribution: attr.ToProto(),
			CreatedAt:   formatTime(now),
		}, nil
	})
}

func (s *ChangesetStore) ListChangesetReviews(ctx context.Context, changesetID string) ([]*corev1.ChangesetReview, error) {
	db := s.readDB()
	changesetID, err := s.resolveChangesetSelectorWith(ctx, db, changesetID)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		select id, changeset_id, patchset_id, subject_id, verdict, body,
		       acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
		       actor_model, actor_model_family, actor_model_attested,
		       created_at
		from changeset_reviews
		where changeset_id = $1
		order by created_at asc, id asc
	`, changesetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*corev1.ChangesetReview, 0)
	for rows.Next() {
		rev, err := scanChangesetReview(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *ChangesetStore) ReviewSummaryCountsByChangesets(ctx context.Context, refs []storage.ChangesetPatchsetRef) (map[string]storage.ChangesetReviewCounts, error) {
	out := make(map[string]storage.ChangesetReviewCounts, len(refs))
	if len(refs) == 0 {
		return out, nil
	}
	csIDs := make([]string, 0, len(refs))
	currentPSByCS := make(map[string]string, len(refs))
	for _, ref := range refs {
		id := strings.TrimSpace(ref.ChangesetID)
		if id == "" {
			continue
		}
		if _, dup := currentPSByCS[id]; dup {
			continue
		}
		currentPSByCS[id] = strings.TrimSpace(ref.PatchsetID)
		csIDs = append(csIDs, id)
	}
	if len(csIDs) == 0 {
		return out, nil
	}

	db := s.readDB()

	// 1. Batched count of total and unresolved (open or addressed) review threads per changeset.
	if err := sqldb.ChunkSlice(csIDs, 500, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := db.QueryContext(ctx, `
			select changeset_id, count(*), coalesce(sum(case when status <> 'resolved' then 1 else 0 end), 0)
			from changeset_review_threads
			where changeset_id in (`+inSQL+`)
			group by changeset_id
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var csID string
			var totalCnt, openCnt int32
			if err := rows.Scan(&csID, &totalCnt, &openCnt); err != nil {
				return err
			}
			cur := out[csID]
			cur.TotalThreads = totalCnt
			cur.UnresolvedThreads = openCnt
			out[csID] = cur
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}

	// 2. Batched total reviews and latest review verdict per (changeset, reviewer) on current patchset.
	if err := sqldb.ChunkSlice(csIDs, 500, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := db.QueryContext(ctx, `
			select changeset_id, patchset_id, subject_id, verdict
			from changeset_reviews
			where changeset_id in (`+inSQL+`)
			order by created_at asc, id asc
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		latestVerdict := make(map[string]map[string]string)
		for rows.Next() {
			var csID, psID, subjectID, verdict string
			if err := rows.Scan(&csID, &psID, &subjectID, &verdict); err != nil {
				return err
			}
			cur := out[csID]
			cur.TotalReviews++
			out[csID] = cur
			if verdict != "approved" && verdict != "changes_requested" {
				continue
			}
			if wantPS := currentPSByCS[csID]; wantPS != "" && psID != wantPS {
				continue
			}
			bySubj := latestVerdict[csID]
			if bySubj == nil {
				bySubj = make(map[string]string)
				latestVerdict[csID] = bySubj
			}
			bySubj[subjectID] = verdict
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for csID, bySubj := range latestVerdict {
			var count int32
			for _, v := range bySubj {
				if v == "changes_requested" {
					count++
				}
			}
			if count > 0 {
				cur := out[csID]
				cur.ChangesRequested = count
				out[csID] = cur
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	return out, nil
}

func (s *ChangesetStore) UpsertReviewLoop(ctx context.Context, loop storage.ChangesetReviewLoop) (*storage.ChangesetReviewLoop, error) {
	csID, err := s.resolveChangesetSelector(ctx, loop.ChangesetID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if loop.CreatedAt.IsZero() {
		loop.CreatedAt = now
	}
	loop.ChangesetID = csID
	loop.UpdatedAt = now
	reviewers := slices.Clone(loop.ReviewerWorkflowIDs)
	if reviewers == nil {
		reviewers = []string{}
	}
	reviewersJSON, err := encodeJSON(reviewers)
	if err != nil {
		return nil, err
	}
	upsertSQL := upsertDoUpdateValuesSQL(
		dialectForDB(s.db),
		"changeset_review_loops",
		[]string{
			"changeset_id", "status", "round", "max_rounds", "severity_gate",
			"last_reviewed_patchset_id", "author_workflow_id", "reviewer_workflow_ids",
			"escalation_reason", "started_by_subject_id", "created_at", "updated_at",
		},
		[]string{"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8", "$9", "$10", "$11", "$12"},
		[]string{"changeset_id"},
		[]string{
			"status", "round", "max_rounds", "severity_gate",
			"last_reviewed_patchset_id", "author_workflow_id", "reviewer_workflow_ids",
			"escalation_reason", "started_by_subject_id", "updated_at",
		},
		nil,
	)
	if _, err := s.db.ExecContext(ctx, upsertSQL,
		csID, loop.Status, loop.Round, loop.MaxRounds, loop.SeverityGate,
		loop.LastReviewedPatchsetID, loop.AuthorWorkflowID, reviewersJSON,
		loop.EscalationReason, loop.StartedBySubjectID, loop.CreatedAt, loop.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return s.GetReviewLoop(ctx, csID)
}

func (s *ChangesetStore) GetReviewLoop(ctx context.Context, changesetID string) (*storage.ChangesetReviewLoop, error) {
	db := s.readDB()
	csID, err := s.resolveChangesetSelectorWith(ctx, db, changesetID)
	if err != nil {
		return nil, err
	}
	d := dialectForDB(db)
	revExpr := `coalesce(reviewer_workflow_ids::text, '[]')`
	if isMySQLDialect(d) {
		revExpr = `coalesce(cast(reviewer_workflow_ids as char), '[]')`
	}
	var loop storage.ChangesetReviewLoop
	var reviewersJSON []byte
	err = db.QueryRowContext(ctx, `
		select changeset_id, status, round, max_rounds, severity_gate,
		       last_reviewed_patchset_id, author_workflow_id, `+revExpr+`,
		       escalation_reason, started_by_subject_id, created_at, updated_at
		from changeset_review_loops
		where changeset_id = $1
	`, csID).Scan(
		&loop.ChangesetID, &loop.Status, &loop.Round, &loop.MaxRounds, &loop.SeverityGate,
		&loop.LastReviewedPatchsetID, &loop.AuthorWorkflowID, &reviewersJSON,
		&loop.EscalationReason, &loop.StartedBySubjectID, &loop.CreatedAt, &loop.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if len(reviewersJSON) > 0 {
		_ = decodeJSON(reviewersJSON, &loop.ReviewerWorkflowIDs)
	}
	loop.CreatedAt = loop.CreatedAt.UTC()
	loop.UpdatedAt = loop.UpdatedAt.UTC()
	return &loop, nil
}

func (s *ChangesetStore) SetChangesetTurnState(ctx context.Context, changesetID, waitingOn string, requestedReviewers []string) error {
	csID, err := s.resolveChangesetSelector(ctx, changesetID)
	if err != nil {
		return err
	}
	if requestedReviewers == nil {
		_, err = s.db.ExecContext(ctx, `
			update changesets set waiting_on = $1, updated_at = now() where id = $2
		`, strings.TrimSpace(waitingOn), csID)
		return err
	}
	revJSON, err := encodeJSON(requestedReviewers)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		update changesets set waiting_on = $1, requested_reviewers = $2, updated_at = now() where id = $3
	`, strings.TrimSpace(waitingOn), revJSON, csID)
	return err
}

func scanReviewThread(row scanner) (*corev1.ReviewThread, error) {
	var th corev1.ReviewThread
	var resolvedAt sql.NullTime
	var createdAt, updatedAt time.Time
	if err := row.Scan(
		&th.Id, &th.ChangesetId, &th.PatchsetId, &th.Path, &th.Side,
		&th.StartLine, &th.EndLine, &th.Status,
		&th.ResolvedBySubjectId, &resolvedAt,
		&th.CreatedBySubjectId, &createdAt, &updatedAt,
		&th.Severity, &th.AddressedInPatchsetId, &th.ReopenCount, &th.ReproPatch,
	); err != nil {
		return nil, err
	}
	if resolvedAt.Valid {
		th.ResolvedAt = formatTime(resolvedAt.Time)
	}
	th.CreatedAt = formatTime(createdAt)
	th.UpdatedAt = formatTime(updatedAt)
	return &th, nil
}

func scanReviewComment(row scanner) (*corev1.ReviewComment, error) {
	var c corev1.ReviewComment
	var attr storage.ActorAttribution
	var createdAt, updatedAt time.Time
	if err := row.Scan(
		&c.Id, &c.ThreadId, &c.ChangesetId, &c.AuthorSubjectId, &c.Body, &c.Suggestion,
		&attr.ActingSubjectID, &attr.ControllerSubjectID, &attr.KeyID, &attr.DaemonID, &attr.ConversationID,
		&attr.Model, &attr.ModelFamily, &attr.ModelAttested,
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
	return &c, nil
}

func scanChangesetReview(row scanner) (*corev1.ChangesetReview, error) {
	var rev corev1.ChangesetReview
	var attr storage.ActorAttribution
	var createdAt time.Time
	if err := row.Scan(
		&rev.Id, &rev.ChangesetId, &rev.PatchsetId, &rev.SubjectId, &rev.Verdict, &rev.Body,
		&attr.ActingSubjectID, &attr.ControllerSubjectID, &attr.KeyID, &attr.DaemonID, &attr.ConversationID,
		&attr.Model, &attr.ModelFamily, &attr.ModelAttested,
		&createdAt,
	); err != nil {
		return nil, err
	}
	if attr.ActingSubjectID == "" {
		attr.ActingSubjectID = rev.SubjectId
	}
	rev.Attribution = attr.ToProto()
	rev.CreatedAt = formatTime(createdAt)
	return &rev, nil
}
