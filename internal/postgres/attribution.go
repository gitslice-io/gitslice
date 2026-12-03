package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"gitslice.io/gitslice/internal/sqldb"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func resolveAttributionQuery(ctx context.Context, q dbtx, fallbackSubjectID string) storage.ActorAttribution {
	attr := storage.ActorAttributionFrom(ctx, fallbackSubjectID)
	if attr.ActingSubjectID != "" && attr.ControllerSubjectID == "" && q != nil {
		var ctrl string
		err := q.QueryRowContext(ctx, `
			select coalesce(controller_subject_id, '')
			from subjects
			where id = $1
		`, attr.ActingSubjectID).Scan(&ctrl)
		if err == nil {
			ctrl = strings.TrimSpace(ctrl)
			if ctrl != "" && ctrl != attr.ActingSubjectID {
				attr.ControllerSubjectID = ctrl
			}
		}
	}
	return attr.Normalize()
}

func (s *ChangesetStore) listApprovals(ctx context.Context, changesetID string) ([]*corev1.ChangesetApproval, error) {
	byCS, err := s.listApprovalsForChangesets(ctx, []string{changesetID})
	if err != nil {
		return nil, err
	}
	return byCS[changesetID], nil
}

func (s *ChangesetStore) listApprovalsForChangesets(ctx context.Context, changesetIDs []string) (map[string][]*corev1.ChangesetApproval, error) {
	out := make(map[string][]*corev1.ChangesetApproval, len(changesetIDs))
	if len(changesetIDs) == 0 {
		return out, nil
	}
	err := sqldb.ChunkSlice(changesetIDs, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.db.QueryContext(ctx, `
			select changeset_id, patchset_id, subject_id, created_at,
			       acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id
			from approvals
			where changeset_id in (`+inSQL+`)
			order by changeset_id asc, created_at asc, subject_id asc
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var csID, patchsetID, subjectID string
			var createdAt time.Time
			var attr storage.ActorAttribution
			if err := rows.Scan(
				&csID,
				&patchsetID,
				&subjectID,
				&createdAt,
				&attr.ActingSubjectID,
				&attr.ControllerSubjectID,
				&attr.KeyID,
				&attr.DaemonID,
				&attr.ConversationID,
			); err != nil {
				return err
			}
			if attr.ActingSubjectID == "" {
				attr.ActingSubjectID = subjectID
			}
			out[csID] = append(out[csID], &corev1.ChangesetApproval{
				PatchsetId:  patchsetID,
				SubjectId:   subjectID,
				CreatedAt:   formatTime(createdAt),
				Attribution: attr.ToProto(),
			})
		}
		return rows.Err()
	})
	return out, err
}

func scanChangesetApproval(row scanner) (*corev1.ChangesetApproval, error) {
	var patchsetID, subjectID string
	var createdAt time.Time
	var attr storage.ActorAttribution
	if err := row.Scan(
		&patchsetID,
		&subjectID,
		&createdAt,
		&attr.ActingSubjectID,
		&attr.ControllerSubjectID,
		&attr.KeyID,
		&attr.DaemonID,
		&attr.ConversationID,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if attr.ActingSubjectID == "" {
		attr.ActingSubjectID = subjectID
	}
	return &corev1.ChangesetApproval{
		PatchsetId:  patchsetID,
		SubjectId:   subjectID,
		CreatedAt:   formatTime(createdAt),
		Attribution: attr.ToProto(),
	}, nil
}
