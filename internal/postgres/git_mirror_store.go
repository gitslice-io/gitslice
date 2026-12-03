package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/internal/storage"
)

// GitMirrorStore keeps slice Git mirrors (design/35_git_mirrors.md).
type GitMirrorStore struct {
	db *sql.DB
}

const gitMirrorColumns = `m.slice_id, accounts.slug, slices.slug, m.url, m.branch, m.username, m.token_secret,
	m.mode, m.webhook_secret, m.poll_interval_seconds,
	m.mirror_changesets, m.changeset_ref_prefix, m.open_pull_requests, m.created_by,
	m.created_at, m.updated_at, m.pending_seq, m.pushed_seq, m.next_attempt_at, m.lease_until, m.failures,
	m.last_attempt_at, m.last_pushed_at, m.last_pushed_commit, m.last_pushed_native, m.last_error`

const gitMirrorFrom = ` from slice_git_mirrors m
	join slices on slices.id = m.slice_id and slices.deleted_at is null
	join accounts on accounts.id = slices.account_id`

func scanGitMirror(row scanner) (*storage.GitMirror, error) {
	var m storage.GitMirror
	var lease, attempted, pushed sql.NullTime
	if err := row.Scan(&m.SliceID, &m.Account, &m.Slice, &m.URL, &m.Branch, &m.Username, &m.TokenSecret,
		&m.Mode, &m.WebhookSecret, &m.PollIntervalSeconds,
		&m.MirrorChangesets, &m.ChangesetRefPrefix, &m.OpenPullRequests, &m.CreatedBy,
		&m.CreatedAt, &m.UpdatedAt, &m.PendingSeq, &m.PushedSeq, &m.NextAttemptAt, &lease, &m.Failures,
		&attempted, &pushed, &m.LastPushedCommit, &m.LastPushedNative, &m.LastError); err != nil {
		return nil, err
	}
	m.Mode = m.EffectiveMode()
	m.LeaseUntil, m.LastAttemptAt, m.LastPushedAt = lease.Time, attempted.Time, pushed.Time
	return &m, nil
}

func (s *GitMirrorStore) GetGitMirror(ctx context.Context, sliceID string) (*storage.GitMirror, error) {
	m, err := scanGitMirror(s.db.QueryRowContext(ctx, `select `+gitMirrorColumns+gitMirrorFrom+` where m.slice_id = $1`, strings.TrimSpace(sliceID)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, storage.ErrNotFound
	}
	return m, err
}

func (s *GitMirrorStore) PutGitMirror(ctx context.Context, m storage.GitMirror) (*storage.GitMirror, error) {
	if strings.TrimSpace(m.SliceID) == "" || strings.TrimSpace(m.URL) == "" {
		return nil, fmt.Errorf("%w: slice and url are required", ErrInvalid)
	}
	if m.Branch == "" {
		m.Branch = "main"
	}
	mode := m.EffectiveMode()
	if _, err := s.db.ExecContext(ctx, `
		insert into slice_git_mirrors(
			slice_id, url, branch, username, token_secret, mode, webhook_secret, poll_interval_seconds,
			mirror_changesets, changeset_ref_prefix, open_pull_requests, created_by
		)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		on conflict (slice_id) do update set
			last_pushed_at = case when slice_git_mirrors.url <> excluded.url or slice_git_mirrors.branch <> excluded.branch then null else slice_git_mirrors.last_pushed_at end,
			last_pushed_commit = case when slice_git_mirrors.url <> excluded.url or slice_git_mirrors.branch <> excluded.branch then '' else slice_git_mirrors.last_pushed_commit end,
			last_pushed_native = case when slice_git_mirrors.url <> excluded.url or slice_git_mirrors.branch <> excluded.branch then '' else slice_git_mirrors.last_pushed_native end,
			url = excluded.url, branch = excluded.branch, username = excluded.username,
			token_secret = excluded.token_secret, mode = excluded.mode, webhook_secret = excluded.webhook_secret,
			poll_interval_seconds = excluded.poll_interval_seconds,
			mirror_changesets = excluded.mirror_changesets,
			changeset_ref_prefix = excluded.changeset_ref_prefix,
			open_pull_requests = excluded.open_pull_requests, created_by = excluded.created_by, updated_at = now(),
			pending_seq = slice_git_mirrors.pending_seq + 1, next_attempt_at = now(), lease_until = null, failures = 0, last_error = ''
	`, m.SliceID, m.URL, m.Branch, m.Username, m.TokenSecret, mode, m.WebhookSecret, m.PollIntervalSeconds, m.MirrorChangesets, m.ChangesetRefPrefix, m.OpenPullRequests, m.CreatedBy); err != nil {
		return nil, err
	}
	return s.GetGitMirror(ctx, m.SliceID)
}

func (s *GitMirrorStore) DeleteGitMirror(ctx context.Context, sliceID string) error {
	_, err := s.db.ExecContext(ctx, `delete from slice_git_mirrors where slice_id = $1`, strings.TrimSpace(sliceID))
	return err
}

func (s *GitMirrorStore) ListGitMirrors(ctx context.Context) ([]storage.GitMirror, error) {
	rows, err := s.db.QueryContext(ctx, `select `+gitMirrorColumns+gitMirrorFrom+` order by accounts.slug, slices.slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.GitMirror
	for rows.Next() {
		m, err := scanGitMirror(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

func (s *GitMirrorStore) MarkGitMirrorsPending(ctx context.Context, sliceIDs []string, now bool) error {
	if len(sliceIDs) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		update slice_git_mirrors set pending_seq = pending_seq + 1,
			next_attempt_at = case when $2 then now() else next_attempt_at end,
			failures = case when $2 then 0 else failures end
		where slice_id = any($1)
	`, sliceIDs, now)
	return err
}

func (s *GitMirrorStore) ClaimDueGitMirrors(ctx context.Context, limit int, lease time.Duration) ([]storage.GitMirror, error) {
	if limit <= 0 {
		limit = 10
	}
	now := time.Now().UTC()
	leaseUntil := now.Add(lease)
	rows, err := s.db.QueryContext(ctx, `
		with due as (
			select m.slice_id
			from slice_git_mirrors m
			join slices s on s.id = m.slice_id
			where m.pending_seq > m.pushed_seq and m.next_attempt_at <= $3
				and (m.lease_until is null or m.lease_until < $3)
				and s.deleted_at is null and s.archived_at is null
			order by m.next_attempt_at
			limit $1
			for update of m skip locked
		)
		update slice_git_mirrors m set lease_until = $2
		from due where m.slice_id = due.slice_id
		returning m.slice_id
	`, limit, leaseUntil, now)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []storage.GitMirror
	for _, id := range ids {
		m, err := s.GetGitMirror(ctx, id)
		if errors.Is(err, storage.ErrNotFound) {
			continue // its slice was deleted
		}
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, nil
}

func (s *GitMirrorStore) FinishGitMirror(ctx context.Context, sliceID string, push storage.GitMirrorPush) error {
	at := push.At
	if at.IsZero() {
		at = time.Now()
	}
	if push.OK {
		_, err := s.db.ExecContext(ctx, `
			update slice_git_mirrors set lease_until = null, last_attempt_at = $2,
				pushed_seq = greatest(pushed_seq, $3), failures = 0, last_error = '', next_attempt_at = $2,
				last_pushed_at = case when $4 <> '' then $2 else last_pushed_at end,
				last_pushed_commit = case when $4 <> '' then $4 else last_pushed_commit end,
				last_pushed_native = case when $4 <> '' then $5 else last_pushed_native end
			where slice_id = $1
		`, sliceID, at, push.Seq, push.Commit, push.Native)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		update slice_git_mirrors set lease_until = null, last_attempt_at = $2,
			failures = failures + 1, last_error = $3, next_attempt_at = $4
		where slice_id = $1
	`, sliceID, at, push.Error, push.NextAttemptAt)
	return err
}

func (s *GitMirrorStore) ReleaseGitMirrorLease(ctx context.Context, sliceID string) error {
	_, err := s.db.ExecContext(ctx, `
		update slice_git_mirrors
		set lease_until = null
		where slice_id = $1
	`, sliceID)
	return err
}

func scanGitMirrorChangesetTask(row scanner) (*storage.GitMirrorChangesetTask, error) {
	var t storage.GitMirrorChangesetTask
	var lease sql.NullTime
	if err := row.Scan(
		&t.SliceID, &t.Account, &t.Slice, &t.ChangesetID, &t.PatchsetID, &t.Action, &t.Ref,
		&t.PendingSeq, &t.PushedSeq, &t.NextAttemptAt, &lease, &t.Failures,
		&t.LastGitSHA, &t.LastPatchsetID, &t.LastError,
		&t.PRNumber, &t.PRURL, &t.PRState, &t.PRMergeCommitSHA,
		&t.UpdatedAt,
	); err != nil {
		return nil, err
	}
	t.LeaseUntil = lease.Time
	return &t, nil
}

func (s *GitMirrorStore) EnqueueChangesetMirror(ctx context.Context, sliceID, changesetID, patchsetID, action string) error {
	sliceID = strings.TrimSpace(sliceID)
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	action = strings.TrimSpace(action)
	if sliceID == "" || changesetID == "" {
		return fmt.Errorf("%w: slice_id and changeset_id are required", ErrInvalid)
	}
	if action != storage.GitMirrorChangesetActionPush && action != storage.GitMirrorChangesetActionDelete {
		return fmt.Errorf("%w: action must be %q or %q", ErrInvalid, storage.GitMirrorChangesetActionPush, storage.GitMirrorChangesetActionDelete)
	}
	_, err := s.db.ExecContext(ctx, `
		insert into git_mirror_changeset_refs(
			slice_id, changeset_id, patchset_id, action, pending_seq, pushed_seq, next_attempt_at, updated_at
		)
		select m.slice_id, $2, $3, $4, 1, 0, now(), now()
		from slice_git_mirrors m
		where m.slice_id = $1
		on conflict (slice_id, changeset_id) do update set
			patchset_id = case when excluded.patchset_id <> '' then excluded.patchset_id else git_mirror_changeset_refs.patchset_id end,
			action = excluded.action,
			pending_seq = git_mirror_changeset_refs.pending_seq + 1,
			next_attempt_at = now(),
			failures = 0,
			updated_at = now()
	`, sliceID, changesetID, patchsetID, action)
	return err
}

func (s *GitMirrorStore) ClaimDueChangesetMirrors(ctx context.Context, limit int, lease time.Duration) ([]storage.GitMirrorChangesetTask, error) {
	if limit <= 0 {
		limit = 10
	}
	now := time.Now().UTC()
	leaseUntil := now.Add(lease)
	rows, err := s.db.QueryContext(ctx, `
		with due as (
			select t.slice_id, t.changeset_id, a.slug as account_slug, s.slug as slice_slug
			from git_mirror_changeset_refs t
			join slice_git_mirrors m on m.slice_id = t.slice_id
			join slices s on s.id = m.slice_id
			join accounts a on a.id = s.account_id
			where t.pending_seq > t.pushed_seq and t.next_attempt_at <= $3
				and (t.lease_until is null or t.lease_until < $3)
				and s.deleted_at is null and s.archived_at is null
			order by t.next_attempt_at, t.slice_id, t.changeset_id
			limit $1
			for update of t skip locked
		)
		update git_mirror_changeset_refs t
		set lease_until = $2, updated_at = $3
		from due
		where t.slice_id = due.slice_id and t.changeset_id = due.changeset_id
		returning t.slice_id, due.account_slug, due.slice_slug, t.changeset_id, t.patchset_id, t.action, t.ref,
			t.pending_seq, t.pushed_seq, t.next_attempt_at, t.lease_until, t.failures,
			t.last_git_sha, t.last_patchset_id, t.last_error,
			t.pr_number, t.pr_url, t.pr_state, t.pr_merge_commit_sha, t.updated_at
	`, limit, leaseUntil, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.GitMirrorChangesetTask
	for rows.Next() {
		t, err := scanGitMirrorChangesetTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *GitMirrorStore) FinishChangesetMirror(ctx context.Context, sliceID, changesetID string, seq int64, ok bool, gitSHA, patchsetID, ref, errMsg string, nextAttemptAt time.Time) error {
	sliceID = strings.TrimSpace(sliceID)
	changesetID = strings.TrimSpace(changesetID)
	at := time.Now().UTC()
	if ok {
		_, err := s.db.ExecContext(ctx, `
			update git_mirror_changeset_refs
			set lease_until = null,
				pushed_seq = greatest(pushed_seq, $3),
				failures = 0,
				last_error = '',
				next_attempt_at = $4,
				last_git_sha = case when $5 <> '' then $5 else last_git_sha end,
				last_patchset_id = case when $6 <> '' then $6 else last_patchset_id end,
				ref = case when $7 <> '' then $7 else ref end,
				updated_at = $4
			where slice_id = $1 and changeset_id = $2
		`, sliceID, changesetID, seq, at, gitSHA, patchsetID, ref)
		return err
	}
	if nextAttemptAt.IsZero() {
		nextAttemptAt = at
	}
	_, err := s.db.ExecContext(ctx, `
		update git_mirror_changeset_refs
		set lease_until = null,
			failures = failures + 1,
			last_error = $3,
			next_attempt_at = $4,
			ref = case when $5 <> '' then $5 else ref end,
			updated_at = $6
		where slice_id = $1 and changeset_id = $2
	`, sliceID, changesetID, errMsg, nextAttemptAt, ref, at)
	return err
}

func (s *GitMirrorStore) ReleaseChangesetMirrorLease(ctx context.Context, sliceID, changesetID string) error {
	_, err := s.db.ExecContext(ctx, `
		update git_mirror_changeset_refs
		set lease_until = null
		where slice_id = $1 and changeset_id = $2
	`, strings.TrimSpace(sliceID), strings.TrimSpace(changesetID))
	return err
}

func (s *GitMirrorStore) ListChangesetMirrors(ctx context.Context, sliceID string) ([]storage.GitMirrorChangesetTask, error) {
	rows, err := s.db.QueryContext(ctx, `
		select t.slice_id, a.slug, s.slug, t.changeset_id, t.patchset_id, t.action, t.ref,
			t.pending_seq, t.pushed_seq, t.next_attempt_at, t.lease_until, t.failures,
			t.last_git_sha, t.last_patchset_id, t.last_error,
			t.pr_number, t.pr_url, t.pr_state, t.pr_merge_commit_sha, t.updated_at
		from git_mirror_changeset_refs t
		join slices s on s.id = t.slice_id and s.deleted_at is null
		join accounts a on a.id = s.account_id
		where t.slice_id = $1
		order by t.changeset_id asc
	`, strings.TrimSpace(sliceID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.GitMirrorChangesetTask
	for rows.Next() {
		t, err := scanGitMirrorChangesetTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *GitMirrorStore) SetChangesetMirrorPR(ctx context.Context, sliceID, changesetID string, pr storage.GitMirrorChangesetPR) error {
	sliceID = strings.TrimSpace(sliceID)
	changesetID = strings.TrimSpace(changesetID)
	if sliceID == "" || changesetID == "" {
		return fmt.Errorf("%w: slice_id and changeset_id are required", ErrInvalid)
	}
	_, err := s.db.ExecContext(ctx, `
		update git_mirror_changeset_refs
		set pr_number = case when $3 > 0 then $3 else pr_number end,
			pr_url = case when $4 <> '' then $4 else pr_url end,
			pr_state = case when $5 <> '' then $5 else pr_state end,
			pr_merge_commit_sha = case when $6 <> '' then $6 else pr_merge_commit_sha end,
			updated_at = now()
		where slice_id = $1 and changeset_id = $2
	`, sliceID, changesetID, pr.Number, strings.TrimSpace(pr.URL), strings.TrimSpace(pr.State), strings.TrimSpace(pr.MergeCommitSHA))
	return err
}

func (s *GitMirrorStore) GetChangesetMirrorByChangeset(ctx context.Context, changesetID string) (*storage.GitMirrorChangesetTask, error) {
	changesetID = strings.TrimSpace(changesetID)
	if changesetID == "" {
		return nil, storage.ErrNotFound
	}
	t, err := scanGitMirrorChangesetTask(s.db.QueryRowContext(ctx, `
		select t.slice_id, a.slug, s.slug, t.changeset_id, t.patchset_id, t.action, t.ref,
			t.pending_seq, t.pushed_seq, t.next_attempt_at, t.lease_until, t.failures,
			t.last_git_sha, t.last_patchset_id, t.last_error,
			t.pr_number, t.pr_url, t.pr_state, t.pr_merge_commit_sha, t.updated_at
		from git_mirror_changeset_refs t
		join slices s on s.id = t.slice_id and s.deleted_at is null
		join accounts a on a.id = s.account_id
		where t.changeset_id = $1
		order by t.updated_at desc
		limit 1
	`, changesetID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, storage.ErrNotFound
	}
	return t, err
}

func (s *GitMirrorStore) GetChangesetMirrorsByChangesets(ctx context.Context, changesetIDs []string) (map[string]storage.GitMirrorChangesetTask, error) {
	out := make(map[string]storage.GitMirrorChangesetTask)
	if len(changesetIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		select distinct on (t.changeset_id)
			t.slice_id, a.slug, s.slug, t.changeset_id, t.patchset_id, t.action, t.ref,
			t.pending_seq, t.pushed_seq, t.next_attempt_at, t.lease_until, t.failures,
			t.last_git_sha, t.last_patchset_id, t.last_error,
			t.pr_number, t.pr_url, t.pr_state, t.pr_merge_commit_sha, t.updated_at
		from git_mirror_changeset_refs t
		join slices s on s.id = t.slice_id and s.deleted_at is null
		join accounts a on a.id = s.account_id
		where t.changeset_id = any($1)
		order by t.changeset_id, t.updated_at desc
	`, changesetIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		t, err := scanGitMirrorChangesetTask(rows)
		if err != nil {
			return nil, err
		}
		out[t.ChangesetID] = *t
	}
	return out, rows.Err()
}
