package postgres

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/server/internal/sqldb"
)

type entityAllocKey struct {
	accountID string
	commitID  string
	path      string
	kind      string
}

type entityPathAllocKey struct {
	accountID string
	path      string
	kind      string
}

type entityAllocationRecord struct {
	AccountID       string
	CommitID        string
	Path            string
	Kind            string
	EntityID        string
	ParentAccountID string
	ParentEntityID  string
	ParentCutoffAt  *time.Time
}

type entityAllocationSet struct {
	byCommit map[entityAllocKey]entityAllocationRecord
	byPath   map[entityPathAllocKey]entityAllocationRecord
}

func (s *entityAllocationSet) lookup(accountID, commitID, p, kind string) (entityAllocationRecord, bool) {
	if s == nil {
		return entityAllocationRecord{}, false
	}
	if commitID != "" {
		if rec, ok := s.byCommit[entityAllocKey{accountID: accountID, commitID: commitID, path: p, kind: kind}]; ok {
			return rec, true
		}
	}
	if rec, ok := s.byPath[entityPathAllocKey{accountID: accountID, path: p, kind: kind}]; ok {
		return rec, true
	}
	return entityAllocationRecord{}, false
}

func deterministicFallbackEntityID(accountID, commitID, p, kind string) string {
	h := sha256.New()
	h.Write([]byte("gitslice.entity.v1"))
	h.Write([]byte{0})
	h.Write([]byte(accountID))
	h.Write([]byte{0})
	h.Write([]byte(commitID))
	h.Write([]byte{0})
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write([]byte(p))
	return "ent_det_" + hex.EncodeToString(h.Sum(nil))[:32]
}

func recordEntityAllocationsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, allocs []entityAllocationRecord) error {
	if len(allocs) == 0 {
		return nil
	}
	seen := make(map[entityAllocKey]struct{}, len(allocs))
	deduped := make([]entityAllocationRecord, 0, len(allocs))
	for _, a := range allocs {
		if a.AccountID == "" || a.CommitID == "" || a.Path == "" || a.Kind == "" || a.EntityID == "" {
			continue
		}
		k := entityAllocKey{
			accountID: a.AccountID,
			commitID:  a.CommitID,
			path:      a.Path,
			kind:      a.Kind,
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		deduped = append(deduped, a)
	}
	if len(deduped) == 0 {
		return nil
	}
	d = dialectOrDefault(d)
	return sqldb.ChunkSlice(deduped, 500, func(chunk []entityAllocationRecord) error {
		q := d.UpsertDoNothingSQL(
			"entity_allocations",
			[]string{"account_id", "commit_id", "path", "kind", "entity_id", "parent_account_id", "parent_entity_id", "parent_cutoff_at"},
			[]string{"account_id", "commit_id", "path", "kind"},
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*8)
		for _, a := range chunk {
			var cutoff any
			if a.ParentCutoffAt != nil {
				cutoff = a.ParentCutoffAt.UTC()
			}
			args = append(args,
				a.AccountID,
				a.CommitID,
				a.Path,
				a.Kind,
				a.EntityID,
				nullString(a.ParentAccountID),
				nullString(a.ParentEntityID),
				cutoff,
			)
		}
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	})
}

func loadEntityAllocationsForCommitsTx(ctx context.Context, tx *sql.Tx, commitIDs []string, accountIDFilter string) (*entityAllocationSet, error) {
	out := &entityAllocationSet{
		byCommit: map[entityAllocKey]entityAllocationRecord{},
		byPath:   map[entityPathAllocKey]entityAllocationRecord{},
	}
	commitIDs = uniqueSortedStrings(commitIDs)
	if len(commitIDs) == 0 {
		return out, nil
	}
	err := sqldb.ChunkSlice(commitIDs, 500, func(chunk []string) error {
		var (
			query string
			args  []any
		)
		if accountIDFilter != "" {
			inSQL, inArgs := inClauseStrings(2, chunk)
			args = append([]any{accountIDFilter}, inArgs...)
			query = `
				select account_id, commit_id, path, kind, entity_id, parent_account_id, parent_entity_id, parent_cutoff_at
				from entity_allocations
				where account_id = $1 and commit_id in (` + inSQL + `)
				order by created_at asc, commit_id asc, path asc
			`
		} else {
			inSQL, inArgs := inClauseStrings(1, chunk)
			args = inArgs
			query = `
				select account_id, commit_id, path, kind, entity_id, parent_account_id, parent_entity_id, parent_cutoff_at
				from entity_allocations
				where commit_id in (` + inSQL + `)
				order by created_at asc, commit_id asc, path asc
			`
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec entityAllocationRecord
			var parentAccountID, parentEntityID sql.NullString
			var parentCutoff sql.NullTime
			if err := rows.Scan(&rec.AccountID, &rec.CommitID, &rec.Path, &rec.Kind, &rec.EntityID, &parentAccountID, &parentEntityID, &parentCutoff); err != nil {
				return err
			}
			rec.ParentAccountID = parentAccountID.String
			rec.ParentEntityID = parentEntityID.String
			if parentCutoff.Valid {
				t := parentCutoff.Time.UTC()
				rec.ParentCutoffAt = &t
			}
			out.byCommit[entityAllocKey{
				accountID: rec.AccountID,
				commitID:  rec.CommitID,
				path:      rec.Path,
				kind:      rec.Kind,
			}] = rec
			out.byPath[entityPathAllocKey{
				accountID: rec.AccountID,
				path:      rec.Path,
				kind:      rec.Kind,
			}] = rec
		}
		return rows.Err()
	})
	return out, err
}

func pathBelongsToAccount(p, accountSlug string) bool {
	accountSlug = strings.TrimSpace(accountSlug)
	if accountSlug == "" {
		return false
	}
	root := "/" + accountSlug
	return p == root || strings.HasPrefix(p, root+"/")
}

type baselineFSEntity struct {
	AccountID       string     `json:"account_id"`
	EntityID        string     `json:"entity_id"`
	Kind            string     `json:"kind"`
	CreatedCommitID string     `json:"created_commit_id,omitempty"`
	DeletedCommitID string     `json:"deleted_commit_id,omitempty"`
	ParentAccountID string     `json:"parent_account_id,omitempty"`
	ParentEntityID  string     `json:"parent_entity_id,omitempty"`
	ParentCutoffAt  *time.Time `json:"parent_cutoff_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

type baselineCurrentPathRow struct {
	Path        string    `json:"path"`
	AccountID   string    `json:"account_id"`
	EntityID    string    `json:"entity_id"`
	Kind        string    `json:"kind"`
	ContentHash string    `json:"content_hash,omitempty"`
	Mode        uint32    `json:"mode,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type baselineEntityChangeRow struct {
	CommitID    string    `json:"commit_id"`
	AccountID   string    `json:"account_id"`
	EntityID    string    `json:"entity_id"`
	Kind        string    `json:"kind"`
	Path        string    `json:"path"`
	OldPath     string    `json:"old_path,omitempty"`
	ChangeKind  string    `json:"change_kind"`
	Source      string    `json:"source"`
	Confidence  int       `json:"confidence"`
	ContentHash string    `json:"content_hash,omitempty"`
	Mode        uint32    `json:"mode,omitempty"`
	CommittedAt time.Time `json:"committed_at"`
}

type entityBaselinePayload struct {
	Version             int                       `json:"version"`
	AccountID           string                    `json:"account_id"`
	AccountSlug         string                    `json:"account_slug"`
	SourceRef           string                    `json:"source_ref"`
	TargetRef           string                    `json:"target_ref"`
	SourceHeadCommitID  string                    `json:"source_head_commit_id"`
	ForkCommitID        string                    `json:"fork_commit_id"`
	Entities            []baselineFSEntity        `json:"entities"`
	CurrentPathEntities []baselineCurrentPathRow  `json:"current_path_entities"`
	EntityChanges       []baselineEntityChangeRow `json:"entity_changes"`
}

// captureAccountEntityBaselineTx snapshots an account's complete pre-fork
// entity identity graph (fs_entities including parent copy lineage,
// current_path_entities on targetRef, and pre-fork commit_entity_changes on
// targetRef) into the immutable account_ref_entity_baselines table.
func captureAccountEntityBaselineTx(
	ctx context.Context,
	tx *sql.Tx,
	d sqldb.Dialect,
	accountID, accountSlug, sourceRef, targetRef, sourceHeadCommitID, forkCommitID string,
) error {
	payload := entityBaselinePayload{
		Version:            1,
		AccountID:          accountID,
		AccountSlug:        accountSlug,
		SourceRef:          sourceRef,
		TargetRef:          targetRef,
		SourceHeadCommitID: sourceHeadCommitID,
		ForkCommitID:       forkCommitID,
	}

	// 1. All fs_entities owned by accountID.
	rows, err := tx.QueryContext(ctx, `
		select account_id, entity_id, kind, created_commit_id, deleted_commit_id,
		       parent_account_id, parent_entity_id, parent_cutoff_at, created_at
		from fs_entities
		where account_id = $1
		order by entity_id asc
	`, accountID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var e baselineFSEntity
		var createdCommit, deletedCommit, parentAcct, parentEnt sql.NullString
		var parentCutoff sql.NullTime
		if err := rows.Scan(&e.AccountID, &e.EntityID, &e.Kind, &createdCommit, &deletedCommit, &parentAcct, &parentEnt, &parentCutoff, &e.CreatedAt); err != nil {
			_ = rows.Close()
			return err
		}
		e.CreatedCommitID = createdCommit.String
		e.DeletedCommitID = deletedCommit.String
		e.ParentAccountID = parentAcct.String
		e.ParentEntityID = parentEnt.String
		if parentCutoff.Valid {
			t := parentCutoff.Time.UTC()
			e.ParentCutoffAt = &t
		}
		e.CreatedAt = e.CreatedAt.UTC()
		payload.Entities = append(payload.Entities, e)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	// 2. All current_path_entities on targetRef at the fork commit.
	rows, err = tx.QueryContext(ctx, `
		select path, account_id, entity_id, kind, content_hash, mode, updated_at
		from current_path_entities
		where target_ref = $1 and account_id = $2
		order by path asc
	`, targetRef, accountID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r baselineCurrentPathRow
		var hash sql.NullString
		var mode sql.NullInt64
		if err := rows.Scan(&r.Path, &r.AccountID, &r.EntityID, &r.Kind, &hash, &mode, &r.UpdatedAt); err != nil {
			_ = rows.Close()
			return err
		}
		r.ContentHash = hash.String
		if mode.Valid && mode.Int64 > 0 {
			r.Mode = uint32(mode.Int64)
		}
		r.UpdatedAt = r.UpdatedAt.UTC()
		payload.CurrentPathEntities = append(payload.CurrentPathEntities, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	// 3. All pre-fork commit_entity_changes on targetRef for accountID.
	rows, err = tx.QueryContext(ctx, `
		select commit_id, account_id, entity_id, kind, path, old_path, change_kind,
		       source, confidence, content_hash, mode, committed_at
		from commit_entity_changes
		where target_ref = $1 and account_id = $2
		order by committed_at asc, commit_id asc, path asc, entity_id asc, change_kind asc
	`, targetRef, accountID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var c baselineEntityChangeRow
		var oldPath, hash sql.NullString
		var mode sql.NullInt64
		if err := rows.Scan(&c.CommitID, &c.AccountID, &c.EntityID, &c.Kind, &c.Path, &oldPath, &c.ChangeKind,
			&c.Source, &c.Confidence, &hash, &mode, &c.CommittedAt); err != nil {
			_ = rows.Close()
			return err
		}
		c.OldPath = oldPath.String
		c.ContentHash = hash.String
		if mode.Valid && mode.Int64 > 0 {
			c.Mode = uint32(mode.Int64)
		}
		c.CommittedAt = c.CommittedAt.UTC()
		payload.EntityChanges = append(payload.EntityChanges, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal account entity baseline: %w", err)
	}
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()
		return fmt.Errorf("compress account entity baseline: %w", err)
	}
	if err := gw.Close(); err != nil {
		return fmt.Errorf("finalize account entity baseline gzip: %w", err)
	}
	gzBytes := gzBuf.Bytes()
	sum := sha256.Sum256(gzBytes)
	shaHex := hex.EncodeToString(sum[:])

	q := dialectOrDefault(d).UpsertDoNothingSQL(
		"account_ref_entity_baselines",
		[]string{"account_id", "target_ref", "fork_commit_id", "payload_gzip", "payload_sha256"},
		[]string{"account_id", "fork_commit_id"},
		1,
	)
	_, err = tx.ExecContext(ctx, q, accountID, targetRef, forkCommitID, gzBytes, shaHex)
	return err
}

func loadAccountEntityBaseline(ctx context.Context, q dbtx, targetRef string) (*entityBaselinePayload, error) {
	var (
		gzBytes []byte
		shaHex  string
	)
	err := q.QueryRowContext(ctx, `
		select payload_gzip, payload_sha256
		from account_ref_entity_baselines
		where target_ref = $1
		order by created_at desc, fork_commit_id desc
		limit 1
	`, targetRef).Scan(&gzBytes, &shaHex)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(gzBytes)
	if got := hex.EncodeToString(sum[:]); got != shaHex {
		return nil, fmt.Errorf("account entity baseline for %s checksum mismatch: got %s, want %s", targetRef, got, shaHex)
	}
	gr, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		return nil, fmt.Errorf("open account entity baseline gzip for %s: %w", targetRef, err)
	}
	defer gr.Close()
	raw, err := io.ReadAll(gr)
	if err != nil {
		return nil, fmt.Errorf("decompress account entity baseline for %s: %w", targetRef, err)
	}
	var payload entityBaselinePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("unmarshal account entity baseline for %s: %w", targetRef, err)
	}
	return &payload, nil
}

func restoreAccountEntityBaselineTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef string, baseline *entityBaselinePayload) error {
	if baseline == nil {
		return nil
	}
	d = dialectOrDefault(d)

	// 1. Restore fs_entities using upsert-do-update so baseline fields (especially
	// deleted_commit_id and parent copy lineage) return to their exact pre-fork
	// state even if refs/global/main still holds references to those rows.
	if len(baseline.Entities) > 0 {
		err := sqldb.ChunkSlice(baseline.Entities, 500, func(chunk []baselineFSEntity) error {
			q := d.UpsertDoUpdateSQL(
				"fs_entities",
				[]string{"account_id", "entity_id", "kind", "created_commit_id", "deleted_commit_id", "parent_account_id", "parent_entity_id", "parent_cutoff_at", "created_at"},
				[]string{"account_id", "entity_id"},
				[]string{"kind", "created_commit_id", "deleted_commit_id", "parent_account_id", "parent_entity_id", "parent_cutoff_at", "created_at"},
				len(chunk),
			)
			args := make([]any, 0, len(chunk)*9)
			for _, e := range chunk {
				var cutoff any
				if e.ParentCutoffAt != nil {
					cutoff = e.ParentCutoffAt.UTC()
				}
				args = append(args,
					e.AccountID,
					e.EntityID,
					e.Kind,
					nullString(e.CreatedCommitID),
					nullString(e.DeletedCommitID),
					nullString(e.ParentAccountID),
					nullString(e.ParentEntityID),
					cutoff,
					e.CreatedAt.UTC(),
				)
			}
			_, err := tx.ExecContext(ctx, q, args...)
			return err
		})
		if err != nil {
			return err
		}
	}

	// 2. Restore current_path_entities at C_fork on targetRef.
	if len(baseline.CurrentPathEntities) > 0 {
		err := sqldb.ChunkSlice(baseline.CurrentPathEntities, 500, func(chunk []baselineCurrentPathRow) error {
			q := d.UpsertDoUpdateSQL(
				"current_path_entities",
				[]string{"target_ref", "path", "account_id", "entity_id", "kind", "content_hash", "mode", "updated_at"},
				[]string{"target_ref", "path"},
				[]string{"account_id", "entity_id", "kind", "content_hash", "mode", "updated_at"},
				len(chunk),
			)
			args := make([]any, 0, len(chunk)*8)
			for _, r := range chunk {
				var mode any
				if r.Mode > 0 {
					mode = int32(r.Mode)
				}
				args = append(args, targetRef, r.Path, r.AccountID, r.EntityID, r.Kind, nullString(r.ContentHash), mode, r.UpdatedAt.UTC())
			}
			_, err := tx.ExecContext(ctx, q, args...)
			return err
		})
		if err != nil {
			return err
		}
	}

	// 3. Restore pre-fork commit_entity_changes on targetRef.
	if len(baseline.EntityChanges) > 0 {
		err := sqldb.ChunkSlice(baseline.EntityChanges, 500, func(chunk []baselineEntityChangeRow) error {
			q := d.UpsertDoNothingSQL(
				"commit_entity_changes",
				[]string{
					"target_ref", "commit_id", "account_id", "entity_id", "kind", "path", "old_path",
					"change_kind", "source", "confidence", "content_hash", "mode", "committed_at",
				},
				nil,
				len(chunk),
			)
			args := make([]any, 0, len(chunk)*13)
			for _, c := range chunk {
				source := c.Source
				if source == "" {
					source = "explicit"
				}
				confidence := c.Confidence
				if confidence == 0 {
					confidence = 100
				}
				var mode any
				if c.Mode > 0 {
					mode = int32(c.Mode)
				}
				args = append(args,
					targetRef, c.CommitID, c.AccountID, c.EntityID, c.Kind, c.Path, nullString(c.OldPath),
					c.ChangeKind, source, confidence, nullString(c.ContentHash), mode, c.CommittedAt.UTC(),
				)
			}
			_, err := tx.ExecContext(ctx, q, args...)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// walkCommitsUpToBoundary traverses commits starting at headCommitID, stopping
// before stopCommitID (exclusive: stopCommitID and its ancestors are NOT
// returned). When stopCommitID is "", all reachable commits are returned.
func walkCommitsUpToBoundary(ctx context.Context, q dbtx, d sqldb.Dialect, headCommitID, stopCommitID string) ([]reachableCommit, error) {
	if headCommitID == "" || headCommitID == stopCommitID {
		return nil, nil
	}
	if !isMySQLDialect(d) {
		rows, err := q.QueryContext(ctx, `
			with recursive walk(id) as (
				select $1::text
				union
				select p.parent_id
				from walk w
				join commits c on c.id = w.id
				cross join lateral jsonb_array_elements_text(c.parent_ids) as p(parent_id)
				where p.parent_id <> ''
				  and ($2 = '' or p.parent_id <> $2)
			)
			select c.id, c.parent_ids, c.changed_paths, c.created_at
			from walk w
			join commits c on c.id = w.id
			order by c.created_at asc, c.id asc
		`, headCommitID, stopCommitID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []reachableCommit
		for rows.Next() {
			var c reachableCommit
			var parentRaw, changedRaw []byte
			if err := rows.Scan(&c.id, &parentRaw, &changedRaw, &c.createdAt); err != nil {
				return nil, err
			}
			if err := decodeJSON(parentRaw, &c.parentIDs); err != nil {
				return nil, err
			}
			if err := decodeJSON(changedRaw, &c.changedPaths); err != nil {
				return nil, err
			}
			out = append(out, c)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}
	visited := map[string]bool{headCommitID: true}
	if stopCommitID != "" {
		visited[stopCommitID] = true
	}
	frontier := []string{headCommitID}
	var out []reachableCommit
	const batchSize = 512
	for len(frontier) > 0 {
		end := min(len(frontier), batchSize)
		batch := frontier[:end]
		frontier = frontier[end:]

		inSQL, args := inClauseStrings(1, batch)
		rows, err := q.QueryContext(ctx, `
			select id, parent_ids, changed_paths, created_at
			from commits
			where id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return nil, err
		}
		var loaded []reachableCommit
		for rows.Next() {
			var c reachableCommit
			var parentRaw, changedRaw []byte
			if err := rows.Scan(&c.id, &parentRaw, &changedRaw, &c.createdAt); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if err := decodeJSON(parentRaw, &c.parentIDs); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if err := decodeJSON(changedRaw, &c.changedPaths); err != nil {
				_ = rows.Close()
				return nil, err
			}
			loaded = append(loaded, c)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		for _, c := range loaded {
			out = append(out, c)
			for _, p := range c.parentIDs {
				if p != "" && !visited[p] {
					visited[p] = true
					frontier = append(frontier, p)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].createdAt.Equal(out[j].createdAt) {
			return out[i].id < out[j].id
		}
		return out[i].createdAt.Before(out[j].createdAt)
	})
	return out, nil
}
