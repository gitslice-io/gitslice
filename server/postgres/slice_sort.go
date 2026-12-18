package postgres

import (
	"context"
	"strings"
	"time"

	"gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func (s *SliceStore) ListSorted(ctx context.Context, account, visibilityMode, subjectID, afterCursor string, limit int, includeArchived bool, sortOrder storage.SliceSort) ([]*corev1.Slice, string, error) {
	if sortOrder == "" || sortOrder == storage.SliceSortName {
		publicOnly := visibilityMode != "all"
		sharedWith := ""
		if visibilityMode == "visible" {
			sharedWith = strings.TrimSpace(subjectID)
		}
		if limit <= 0 || limit > 1000 {
			limit = 50
		}
		slices, err := s.list(ctx, account, afterCursor, limit+1, publicOnly, sharedWith, includeArchived)
		if err != nil {
			return nil, "", err
		}
		var next string
		if len(slices) > limit {
			slices = slices[:limit]
			next = slices[limit-1].GetRef().GetSlice()
		}
		return slices, next, nil
	}
	return s.listSortedKeyset(ctx, account, visibilityMode, subjectID, afterCursor, limit, includeArchived, sortOrder)
}

func (s *SliceStore) listSortedKeyset(ctx context.Context, account, visibilityMode, subjectID, afterCursor string, limit int, includeArchived bool, sortOrder storage.SliceSort) ([]*corev1.Slice, string, error) {
	account, err := storage.NormalizeSlug(account, "account")
	if err != nil {
		return nil, "", err
	}
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	cur, hasCur, err := storage.DecodeSliceCursor(afterCursor)
	if err != nil {
		return nil, "", err
	}
	publicOnly := visibilityMode != "all"
	sharedWith := ""
	if visibilityMode == "visible" {
		sharedWith = strings.TrimSpace(subjectID)
	}
	sortTsExpr := "base.sort_created_at"
	if sortOrder == storage.SliceSortActive {
		sortTsExpr = "base.active_at"
	}
	curIsHome := 0
	if cur.IsHome {
		curIsHome = 1
	}
	db := s.readDB()
	query := `
		with base as (
			select ` + sliceSelectColumnsFor(dialectForDB(db)) + `,
			       slices.created_at as sort_created_at,
			       coalesce((
			           select max(c.updated_at)
			           from changesets c
			           where c.authoring_slice_id = slices.id and c.status = 'submitted'
			       ), slices.created_at) as active_at,
			       case when slices.slug = 'home' then 1 else 0 end as sort_is_home,
			       slices.slug as sort_slug
			from slices
			join accounts on accounts.id = slices.account_id
			where accounts.slug = $1 and slices.deleted_at is null
			  and ($4 or slices.archived_at is null)
			  and (not $2 or slices.visibility = 'public' or ($3 <> '' and (
				exists (select 1 from slice_members sm where sm.slice_id = slices.id and sm.subject_id = $3)
				or exists (
					select 1
					from slice_group_members sgm
					join account_group_members agm on agm.group_id = sgm.group_id
					where sgm.slice_id = slices.id and agm.subject_id = $3
				)
			  )))
		),
		candidates as (
			select base.*,
			       ` + sortTsExpr + ` as sort_ts
			from base
		)
		select id, account_slug, slice_slug, version, definition_hash,
		       ci_daemon_id, ci_daemon_name, visibility, included_paths,
		       required_approvals, required_human_approvals, approvers_group,
		       is_archived, description, merge_on_submit, merge_queue_mode,
		       ci_daemons_json, aliases_json,
		       sort_created_at, active_at, sort_is_home, sort_ts, sort_slug
		from candidates
		where (
			not $5
			or (sort_is_home < $6)
			or (sort_is_home = $6 and sort_ts < $7)
			or (sort_is_home = $6 and sort_ts = $7 and sort_slug > $8)
		)
		order by sort_is_home desc, sort_ts desc, sort_slug asc
		limit $9
	`
	rows, err := db.QueryContext(ctx, query, account, publicOnly, sharedWith, includeArchived, hasCur, curIsHome, cur.Ts, cur.Slug, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	type rowMeta struct {
		isHome bool
		sortTs time.Time
		slug   string
	}
	var out []*corev1.Slice
	var metas []rowMeta
	for rows.Next() {
		var createdAt, activeAt, sortTs time.Time
		var isHomeInt int
		var sortSlug string
		slice, err := scanSlice(metaScanner{row: rows, dest: []any{&createdAt, &activeAt, &isHomeInt, &sortTs, &sortSlug}})
		if err != nil {
			return nil, "", err
		}
		slice.CreatedAt = formatTime(createdAt)
		slice.LastActivityAt = formatTime(activeAt)
		out = append(out, slice)
		metas = append(metas, rowMeta{isHome: isHomeInt == 1, sortTs: sortTs, slug: sortSlug})
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var next string
	if len(out) > limit {
		out = out[:limit]
		last := metas[limit-1]
		next = storage.EncodeSliceCursor(last.isHome, last.sortTs, last.slug)
	}
	if err := s.hydrateSlicesWith(ctx, db, out); err != nil {
		return nil, "", err
	}
	return out, next, nil
}

type metaScanner struct {
	row  scanner
	dest []any
}

func (m metaScanner) Scan(dest ...any) error {
	dest = append(dest, m.dest...)
	return m.row.Scan(dest...)
}
