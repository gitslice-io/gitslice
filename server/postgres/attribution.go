package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

func resolveAttributionQuery(ctx context.Context, q dbtx, fallbackSubjectID string) storage.ActorAttribution {
	attr := storage.ActorAttributionFrom(ctx, fallbackSubjectID)
	if attr.ActingSubjectID != "" && (attr.ControllerSubjectID == "" || (attr.Model == "" && attr.ModelFamily == "")) && q != nil {
		var ctrl, defModel, defFamily string
		err := q.QueryRowContext(ctx, `
			select coalesce(controller_subject_id, ''), coalesce(default_model, ''), coalesce(default_model_family, '')
			from subjects
			where id = $1
		`, attr.ActingSubjectID).Scan(&ctrl, &defModel, &defFamily)
		if err == nil {
			ctrl = strings.TrimSpace(ctrl)
			if attr.ControllerSubjectID == "" && ctrl != "" && ctrl != attr.ActingSubjectID {
				attr.ControllerSubjectID = ctrl
			}
			if attr.Model == "" && attr.ModelFamily == "" && (strings.TrimSpace(defModel) != "" || strings.TrimSpace(defFamily) != "") {
				attr.Model = strings.TrimSpace(defModel)
				attr.ModelFamily = strings.TrimSpace(defFamily)
				attr.ModelAttested = true
			}
		}
	}
	return attr.Normalize()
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
			       acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
			       actor_model, actor_model_family, actor_model_attested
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
				&attr.Model,
				&attr.ModelFamily,
				&attr.ModelAttested,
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
		&attr.Model,
		&attr.ModelFamily,
		&attr.ModelAttested,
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
