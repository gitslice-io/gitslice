package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/server/storage"
)

// NotificationStore persists per-subject inbox notifications in PostgreSQL or MySQL/TiDB.
type NotificationStore struct {
	db *sql.DB
}

const notificationColumns = `id, recipient_subject_id, kind, actor_subject_id, title, body, href, changeset_id, patchset_id, account, slice_id, dedupe_key, read_at, created_at`

func scanNotification(row scanner) (storage.Notification, error) {
	var n storage.Notification
	var readAt sql.NullTime
	if err := row.Scan(
		&n.ID,
		&n.RecipientSubjectID,
		&n.Kind,
		&n.ActorSubjectID,
		&n.Title,
		&n.Body,
		&n.Href,
		&n.ChangesetID,
		&n.PatchsetID,
		&n.Account,
		&n.SliceID,
		&n.DedupeKey,
		&readAt,
		&n.CreatedAt,
	); err != nil {
		return storage.Notification{}, err
	}
	if readAt.Valid {
		t := readAt.Time.UTC()
		n.ReadAt = &t
	}
	n.CreatedAt = n.CreatedAt.UTC()
	return n, nil
}

func (s *NotificationStore) CreateNotification(ctx context.Context, n storage.Notification) (*storage.Notification, bool, error) {
	n.RecipientSubjectID = strings.TrimSpace(n.RecipientSubjectID)
	n.Kind = strings.TrimSpace(n.Kind)
	n.Title = strings.TrimSpace(n.Title)
	n.DedupeKey = strings.TrimSpace(n.DedupeKey)
	if n.RecipientSubjectID == "" || n.Kind == "" || n.Title == "" {
		return nil, false, fmt.Errorf("%w: recipient_subject_id, kind, and title are required", storage.ErrInvalid)
	}
	if n.DedupeKey != "" {
		existing, err := scanNotification(s.db.QueryRowContext(ctx, `
			select `+notificationColumns+`
			from notifications
			where recipient_subject_id = $1 and dedupe_key = $2
			order by created_at desc
			limit 1
		`, n.RecipientSubjectID, n.DedupeKey))
		if err == nil {
			return &existing, false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}
	if strings.TrimSpace(n.ID) == "" {
		id, err := objectid.RandomID("ntf")
		if err != nil {
			return nil, false, err
		}
		n.ID = id
	}
	insertSQL := `
		insert into notifications (
			id, recipient_subject_id, kind, actor_subject_id, title, body, href,
			changeset_id, patchset_id, account, slice_id, dedupe_key
		) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
	`
	usePgOnConflict := n.DedupeKey != "" && !isMySQLDialect(dialectForDB(s.db))
	if usePgOnConflict {
		insertSQL += ` on conflict (recipient_subject_id, dedupe_key) where dedupe_key <> '' do nothing`
	}
	res, err := s.db.ExecContext(ctx, insertSQL,
		n.ID, n.RecipientSubjectID, n.Kind, strings.TrimSpace(n.ActorSubjectID),
		n.Title, n.Body, strings.TrimSpace(n.Href),
		strings.TrimSpace(n.ChangesetID), strings.TrimSpace(n.PatchsetID),
		strings.TrimSpace(n.Account), strings.TrimSpace(n.SliceID), n.DedupeKey,
	)
	if err != nil {
		if n.DedupeKey != "" && isUniqueViolation(err) {
			existing, qerr := scanNotification(s.db.QueryRowContext(ctx, `
				select `+notificationColumns+`
				from notifications
				where recipient_subject_id = $1 and dedupe_key = $2
				order by created_at desc
				limit 1
			`, n.RecipientSubjectID, n.DedupeKey))
			if qerr == nil {
				return &existing, false, nil
			}
			return nil, false, qerr
		}
		return nil, false, err
	}
	if usePgOnConflict {
		if affected, rerr := res.RowsAffected(); rerr == nil && affected == 0 {
			existing, qerr := scanNotification(s.db.QueryRowContext(ctx, `
				select `+notificationColumns+`
				from notifications
				where recipient_subject_id = $1 and dedupe_key = $2
				order by created_at desc
				limit 1
			`, n.RecipientSubjectID, n.DedupeKey))
			if qerr == nil {
				return &existing, false, nil
			}
			return nil, false, qerr
		}
	}
	created, err := scanNotification(s.db.QueryRowContext(ctx, `select `+notificationColumns+` from notifications where id = $1`, n.ID))
	if err != nil {
		return nil, false, err
	}
	return &created, true, nil
}

func (s *NotificationStore) ListNotifications(ctx context.Context, recipientSubjectID string, unreadOnly bool, limit int) ([]storage.Notification, int, error) {
	recipientSubjectID = strings.TrimSpace(recipientSubjectID)
	if recipientSubjectID == "" {
		return nil, 0, fmt.Errorf("%w: recipient_subject_id is required", storage.ErrInvalid)
	}
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var unreadCount int
	if err := s.db.QueryRowContext(ctx, `
		select count(*) from notifications where recipient_subject_id = $1 and read_at is null
	`, recipientSubjectID).Scan(&unreadCount); err != nil {
		return nil, 0, err
	}
	query := `select ` + notificationColumns + ` from notifications where recipient_subject_id = $1`
	if unreadOnly {
		query += ` and read_at is null`
	}
	query += ` order by created_at desc, id desc limit $2`
	rows, err := s.db.QueryContext(ctx, query, recipientSubjectID, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []storage.Notification
	for rows.Next() {
		n, err := scanNotification(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, n)
	}
	return out, unreadCount, rows.Err()
}

func (s *NotificationStore) MarkNotificationRead(ctx context.Context, recipientSubjectID, id string) (*storage.Notification, error) {
	recipientSubjectID = strings.TrimSpace(recipientSubjectID)
	id = strings.TrimSpace(id)
	if recipientSubjectID == "" || id == "" {
		return nil, fmt.Errorf("%w: recipient_subject_id and id are required", storage.ErrInvalid)
	}
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `
		update notifications
		set read_at = coalesce(read_at, $1)
		where id = $2 and recipient_subject_id = $3
	`, now, id, recipientSubjectID)
	if err != nil {
		return nil, err
	}
	if n, rerr := res.RowsAffected(); rerr == nil && n == 0 {
		// Verify existence (idempotent if already read and dialect returned 0).
		existing, serr := scanNotification(s.db.QueryRowContext(ctx, `
			select `+notificationColumns+` from notifications where id = $1 and recipient_subject_id = $2
		`, id, recipientSubjectID))
		if errors.Is(serr, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		if serr != nil {
			return nil, serr
		}
		return &existing, nil
	}
	updated, err := scanNotification(s.db.QueryRowContext(ctx, `
		select `+notificationColumns+` from notifications where id = $1 and recipient_subject_id = $2
	`, id, recipientSubjectID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, storage.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

func (s *NotificationStore) MarkAllNotificationsRead(ctx context.Context, recipientSubjectID string) (int64, error) {
	recipientSubjectID = strings.TrimSpace(recipientSubjectID)
	if recipientSubjectID == "" {
		return 0, fmt.Errorf("%w: recipient_subject_id is required", storage.ErrInvalid)
	}
	res, err := s.db.ExecContext(ctx, `
		update notifications
		set read_at = $1
		where recipient_subject_id = $2 and read_at is null
	`, time.Now().UTC(), recipientSubjectID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
