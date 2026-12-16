package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

type ReleaseStore struct {
	db       *sql.DB
	readPool *sql.DB
}

func (s *ReleaseStore) readDB() *sql.DB {
	if s.readPool != nil {
		return s.readPool
	}
	return s.db
}

func releaseAssetDownloadURL(releaseID, name string) string {
	return "/v1/releases/" + url.PathEscape(releaseID) + "/assets/" + url.PathEscape(name)
}

func (s *ReleaseStore) CreateRelease(ctx context.Context, in storage.CreateReleaseInput) (*corev1.Release, error) {
	sliceID := strings.TrimSpace(in.SliceID)
	tagName := strings.TrimSpace(in.TagName)
	title := strings.TrimSpace(in.Title)
	author := strings.TrimSpace(in.AuthorSubjectID)
	if sliceID == "" || in.Slice == nil || tagName == "" || author == "" {
		return nil, fmt.Errorf("%w: slice, tag_name, and author are required", ErrInvalid)
	}
	if title == "" {
		title = tagName
	}
	if len(title) > 500 {
		title = title[:500]
	}

	releaseID, err := objectid.RandomID("rel")
	if err != nil {
		return nil, err
	}

	return inTx(ctx, s.db, func(tx *sql.Tx) (*corev1.Release, error) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		var publishedAt sql.NullTime
		if !in.Draft {
			publishedAt = sql.NullTime{Time: now, Valid: true}
		}
		attr := resolveAttributionQuery(ctx, tx, author)
		if _, err := tx.ExecContext(ctx, `
			insert into releases(
				id, slice_id, account, slice_name, tag_name, commit_id, title, body,
				prerelease, draft, author_subject_id,
				acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
				published_at, created_at, updated_at
			)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $18)
		`, releaseID, sliceID, in.Slice.GetAccount(), in.Slice.GetSlice(), tagName, strings.TrimSpace(in.CommitID),
			title, strings.TrimSpace(in.Body), in.Prerelease, in.Draft, author,
			attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID,
			publishedAt, now); err != nil {
			if isUniqueViolation(err) {
				return nil, fmt.Errorf("%w: release for tag %q already exists", ErrConflict, tagName)
			}
			return nil, err
		}
		rel := &corev1.Release{
			Id:              releaseID,
			Slice:           &corev1.SliceRef{Account: in.Slice.GetAccount(), Slice: in.Slice.GetSlice()},
			TagName:         tagName,
			CommitId:        strings.TrimSpace(in.CommitID),
			Title:           title,
			Body:            strings.TrimSpace(in.Body),
			Prerelease:      in.Prerelease,
			Draft:           in.Draft,
			AuthorSubjectId: author,
			Attribution:     attr.ToProto(),
			CreatedAt:       formatTime(now),
			UpdatedAt:       formatTime(now),
		}
		if publishedAt.Valid {
			rel.PublishedAt = formatTime(publishedAt.Time)
		}
		return rel, nil
	})
}

const releaseSelectColumns = `
	id, account, slice_name, tag_name, commit_id, title, body,
	prerelease, draft, author_subject_id,
	acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id,
	published_at, created_at, updated_at
`

func scanReleaseRow(row scanner) (*corev1.Release, error) {
	var rel corev1.Release
	var account, sliceName string
	var attr storage.ActorAttribution
	var publishedAt sql.NullTime
	var createdAt, updatedAt time.Time
	if err := row.Scan(
		&rel.Id, &account, &sliceName, &rel.TagName, &rel.CommitId, &rel.Title, &rel.Body,
		&rel.Prerelease, &rel.Draft, &rel.AuthorSubjectId,
		&attr.ActingSubjectID, &attr.ControllerSubjectID, &attr.KeyID, &attr.DaemonID, &attr.ConversationID,
		&publishedAt, &createdAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	rel.Slice = &corev1.SliceRef{Account: account, Slice: sliceName}
	if attr.ActingSubjectID == "" {
		attr.ActingSubjectID = rel.AuthorSubjectId
	}
	rel.Attribution = attr.ToProto()
	if publishedAt.Valid {
		rel.PublishedAt = formatTime(publishedAt.Time)
	}
	rel.CreatedAt = formatTime(createdAt)
	rel.UpdatedAt = formatTime(updatedAt)
	return &rel, nil
}

func (s *ReleaseStore) GetRelease(ctx context.Context, id string) (*corev1.Release, error) {
	return s.getReleaseWith(ctx, s.readDB(), id)
}

func (s *ReleaseStore) getReleaseWith(ctx context.Context, q *sql.DB, id string) (*corev1.Release, error) {
	rel, err := scanReleaseRow(q.QueryRowContext(ctx, `
		select `+releaseSelectColumns+`
		from releases
		where id = $1
	`, strings.TrimSpace(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := s.populateReleaseAssetsWith(ctx, q, rel); err != nil {
		return nil, err
	}
	return rel, nil
}

func (s *ReleaseStore) GetReleaseByTag(ctx context.Context, sliceID, tagName string) (*corev1.Release, error) {
	db := s.readDB()
	rel, err := scanReleaseRow(db.QueryRowContext(ctx, `
		select `+releaseSelectColumns+`
		from releases
		where slice_id = $1 and tag_name = $2
	`, strings.TrimSpace(sliceID), strings.TrimSpace(tagName)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := s.populateReleaseAssetsWith(ctx, db, rel); err != nil {
		return nil, err
	}
	return rel, nil
}

func (s *ReleaseStore) ListReleases(ctx context.Context, sliceID string, includeDrafts bool, limit int) ([]*corev1.Release, error) {
	sliceID = strings.TrimSpace(sliceID)
	if sliceID == "" {
		return nil, fmt.Errorf("%w: slice_id is required", ErrInvalid)
	}
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	db := s.readDB()
	var rows *sql.Rows
	var err error
	if includeDrafts {
		rows, err = db.QueryContext(ctx, `
			select `+releaseSelectColumns+`
			from releases
			where slice_id = $1
			order by coalesce(published_at, created_at) desc, created_at desc, id desc
			limit $2
		`, sliceID, limit)
	} else {
		rows, err = db.QueryContext(ctx, `
			select `+releaseSelectColumns+`
			from releases
			where slice_id = $1 and draft = false
			order by coalesce(published_at, created_at) desc, created_at desc, id desc
			limit $2
		`, sliceID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*corev1.Release, 0)
	for rows.Next() {
		rel, err := scanReleaseRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rel)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.populateReleaseAssetsWith(ctx, db, out...); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *ReleaseStore) UpdateRelease(ctx context.Context, in storage.UpdateReleaseInput) (*corev1.Release, error) {
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalid)
	}
	err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var curTitle, curBody string
		var curPre, curDraft bool
		var curPublishedAt sql.NullTime
		err := tx.QueryRowContext(ctx, `
			select title, body, prerelease, draft, published_at
			from releases
			where id = $1
			for update
		`, id).Scan(&curTitle, &curBody, &curPre, &curDraft, &curPublishedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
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
		nextPre := curPre
		if in.Prerelease != nil {
			nextPre = *in.Prerelease
		}
		nextDraft := curDraft
		nextPublishedAt := curPublishedAt
		now := time.Now().UTC().Truncate(time.Microsecond)
		if in.Draft != nil {
			nextDraft = *in.Draft
			if !nextDraft && !nextPublishedAt.Valid {
				nextPublishedAt = sql.NullTime{Time: now, Valid: true}
			}
		}
		_, err = tx.ExecContext(ctx, `
			update releases
			set title = $1, body = $2, prerelease = $3, draft = $4, published_at = $5, updated_at = $6
			where id = $7
		`, nextTitle, nextBody, nextPre, nextDraft, nextPublishedAt, now, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.getReleaseWith(ctx, s.db, id)
}

func (s *ReleaseStore) DeleteRelease(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `delete from releases where id = $1`, strings.TrimSpace(id))
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *ReleaseStore) UpsertReleaseAsset(ctx context.Context, in storage.UpsertReleaseAssetInput) (*corev1.ReleaseAsset, error) {
	releaseID := strings.TrimSpace(in.ReleaseID)
	name := strings.TrimSpace(in.Name)
	if releaseID == "" || name == "" || strings.TrimSpace(in.ObjectKey) == "" {
		return nil, fmt.Errorf("%w: release_id, name, and object_key are required", ErrInvalid)
	}
	contentType := strings.TrimSpace(in.ContentType)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	assetID, err := objectid.RandomID("ras")
	if err != nil {
		return nil, err
	}
	return inTx(ctx, s.db, func(tx *sql.Tx) (*corev1.ReleaseAsset, error) {
		var exists string
		if err := tx.QueryRowContext(ctx, `select id from releases where id = $1`, releaseID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		} else if err != nil {
			return nil, err
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		upsertSQL := dialectForDB(s.db).UpsertDoUpdateSQL(
			"release_assets",
			[]string{"id", "release_id", "name", "content_type", "size_bytes", "sha256", "object_key", "download_count", "uploaded_by_subject_id", "created_at"},
			[]string{"release_id", "name"},
			[]string{"content_type", "size_bytes", "sha256", "object_key", "uploaded_by_subject_id", "created_at"},
			1,
		)
		if _, err := tx.ExecContext(ctx, upsertSQL, assetID, releaseID, name, contentType, in.SizeBytes, in.SHA256, in.ObjectKey, 0, in.UploadedBySubjectID, now); err != nil {
			return nil, err
		}
		rec, err := scanReleaseAsset(tx.QueryRowContext(ctx, `
			select id, release_id, name, content_type, size_bytes, sha256, object_key, download_count, uploaded_by_subject_id, created_at
			from release_assets
			where release_id = $1 and name = $2
		`, releaseID, name))
		if err != nil {
			return nil, err
		}
		return rec.Asset, nil
	})
}

func (s *ReleaseStore) GetReleaseAssetByName(ctx context.Context, releaseID, name string) (*storage.ReleaseAssetRecord, error) {
	rec, err := scanReleaseAsset(s.readDB().QueryRowContext(ctx, `
		select id, release_id, name, content_type, size_bytes, sha256, object_key, download_count, uploaded_by_subject_id, created_at
		from release_assets
		where release_id = $1 and name = $2
	`, strings.TrimSpace(releaseID), strings.TrimSpace(name)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return rec, err
}

func (s *ReleaseStore) IncrementReleaseAssetDownload(ctx context.Context, assetID string) error {
	_, err := s.db.ExecContext(ctx, `update release_assets set download_count = download_count + 1 where id = $1`, strings.TrimSpace(assetID))
	return err
}

func (s *ReleaseStore) DeleteReleaseAsset(ctx context.Context, releaseID, assetID string) error {
	res, err := s.db.ExecContext(ctx, `delete from release_assets where release_id = $1 and id = $2`, strings.TrimSpace(releaseID), strings.TrimSpace(assetID))
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *ReleaseStore) populateReleaseAssets(ctx context.Context, releases ...*corev1.Release) error {
	return s.populateReleaseAssetsWith(ctx, s.readDB(), releases...)
}

func (s *ReleaseStore) populateReleaseAssetsWith(ctx context.Context, q *sql.DB, releases ...*corev1.Release) error {
	if len(releases) == 0 {
		return nil
	}
	byID := make(map[string]*corev1.Release, len(releases))
	ids := make([]string, 0, len(releases))
	for _, rel := range releases {
		if rel == nil || rel.Id == "" {
			continue
		}
		byID[rel.Id] = rel
		ids = append(ids, rel.Id)
	}
	if len(ids) == 0 {
		return nil
	}
	return sqldb.ChunkSlice(ids, 500, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := q.QueryContext(ctx, `
			select id, release_id, name, content_type, size_bytes, sha256, object_key, download_count, uploaded_by_subject_id, created_at
			from release_assets
			where release_id in (`+inSQL+`)
			order by name asc, id asc
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			rec, err := scanReleaseAsset(rows)
			if err != nil {
				return err
			}
			if rel := byID[rec.Asset.ReleaseId]; rel != nil {
				rel.Assets = append(rel.Assets, rec.Asset)
			}
		}
		return rows.Err()
	})
}

func scanReleaseAsset(row scanner) (*storage.ReleaseAssetRecord, error) {
	var a corev1.ReleaseAsset
	var objectKey string
	var createdAt time.Time
	if err := row.Scan(
		&a.Id, &a.ReleaseId, &a.Name, &a.ContentType, &a.SizeBytes,
		&a.Sha256, &objectKey, &a.DownloadCount, &a.UploadedBySubjectId, &createdAt,
	); err != nil {
		return nil, err
	}
	a.CreatedAt = formatTime(createdAt)
	a.DownloadUrl = releaseAssetDownloadURL(a.ReleaseId, a.Name)
	return &storage.ReleaseAssetRecord{Asset: &a, ObjectKey: objectKey}, nil
}
