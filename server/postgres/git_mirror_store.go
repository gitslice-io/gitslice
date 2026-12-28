package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

// GitMirrorStore keeps slice Git mirrors (design/35_git_mirrors.md).
type GitMirrorStore struct {
	db *sql.DB
}

const gitMirrorColumns = `m.slice_id, accounts.slug, slices.slug, m.url, m.branch, m.username, m.token_secret,
	m.mode, m.webhook_secret, m.poll_interval_seconds,
	m.mirror_changesets, m.changeset_ref_prefix, m.open_pull_requests, m.pr_identity, m.require_user_identity, m.created_by,
	m.created_at, m.updated_at, m.pending_seq, m.pushed_seq, m.next_attempt_at, m.lease_until, m.failures,
	m.last_attempt_at, m.last_pushed_at, m.last_pushed_commit, m.last_pushed_native, coalesce(m.last_error, ''),
	m.paused, coalesce(m.alert_dismissed_reason, ''), m.alert_dismissed_at`

const gitMirrorFrom = ` from slice_git_mirrors m
	join slices on slices.id = m.slice_id and slices.deleted_at is null
	join accounts on accounts.id = slices.account_id`

func scanGitMirror(row scanner) (*storage.GitMirror, error) {
	var m storage.GitMirror
	var lease, attempted, pushed, dismissedAt sql.NullTime
	if err := row.Scan(&m.SliceID, &m.Account, &m.Slice, &m.URL, &m.Branch, &m.Username, &m.TokenSecret,
		&m.Mode, &m.WebhookSecret, &m.PollIntervalSeconds,
		&m.MirrorChangesets, &m.ChangesetRefPrefix, &m.OpenPullRequests, &m.PRIdentity, &m.RequireUserIdentity, &m.CreatedBy,
		&m.CreatedAt, &m.UpdatedAt, &m.PendingSeq, &m.PushedSeq, &m.NextAttemptAt, &lease, &m.Failures,
		&attempted, &pushed, &m.LastPushedCommit, &m.LastPushedNative, &m.LastError,
		&m.Paused, &m.AlertDismissedReason, &dismissedAt); err != nil {
		return nil, err
	}
	m.Mode = m.EffectiveMode()
	m.PRIdentity = m.EffectivePRIdentity()
	m.LeaseUntil, m.LastAttemptAt, m.LastPushedAt, m.AlertDismissedAt = lease.Time, attempted.Time, pushed.Time, dismissedAt.Time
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
	prIdentity := m.EffectivePRIdentity()
	seedCommit := strings.TrimSpace(m.LastPushedCommit)
	seedNative := strings.TrimSpace(m.LastPushedNative)
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := verifyExpectedAccountRefFromContextTx(ctx, tx, s.db, m.Account); err != nil {
			return err
		}
		var existingURL, existingBranch, existingCommit, existingNative string
		err := tx.QueryRowContext(ctx, `
			select url, branch, last_pushed_commit, last_pushed_native from slice_git_mirrors where slice_id = $1 for update
		`, m.SliceID).Scan(&existingURL, &existingBranch, &existingCommit, &existingNative)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = tx.ExecContext(ctx, `
				insert into slice_git_mirrors(
					slice_id, url, branch, username, token_secret, mode, webhook_secret, poll_interval_seconds,
					mirror_changesets, changeset_ref_prefix, open_pull_requests, pr_identity, require_user_identity, created_by,
					last_pushed_commit, last_pushed_native
				)
				values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
			`, m.SliceID, m.URL, m.Branch, m.Username, m.TokenSecret, mode, m.WebhookSecret, m.PollIntervalSeconds, m.MirrorChangesets, m.ChangesetRefPrefix, m.OpenPullRequests, prIdentity, m.RequireUserIdentity, m.CreatedBy, seedCommit, seedNative)
			return err
		}
		if err != nil {
			return err
		}
		targetChanged := existingURL != m.URL || existingBranch != m.Branch
		nextCommit := existingCommit
		nextNative := existingNative
		if targetChanged {
			nextCommit = seedCommit
			nextNative = seedNative
		} else if existingCommit == "" && seedCommit != "" {
			nextCommit = seedCommit
			nextNative = seedNative
		}
		_, err = tx.ExecContext(ctx, `
			update slice_git_mirrors set
				last_pushed_at = case when $15 then null else last_pushed_at end,
				last_pushed_commit = $16,
				last_pushed_native = $17,
				url = $2, branch = $3, username = $4,
				token_secret = $5, mode = $6, webhook_secret = $7,
				poll_interval_seconds = $8,
				mirror_changesets = $9,
				changeset_ref_prefix = $10,
				open_pull_requests = $11,
				pr_identity = $12,
				require_user_identity = $13,
				created_by = $14, updated_at = now(),
				pending_seq = pending_seq + 1, next_attempt_at = now(), lease_until = null, failures = 0, last_error = '',
				alert_dismissed_reason = '', alert_dismissed_at = null
			where slice_id = $1
		`, m.SliceID, m.URL, m.Branch, m.Username, m.TokenSecret, mode, m.WebhookSecret, m.PollIntervalSeconds, m.MirrorChangesets, m.ChangesetRefPrefix, m.OpenPullRequests, prIdentity, m.RequireUserIdentity, m.CreatedBy, targetChanged, nextCommit, nextNative)
		return err
	}); err != nil {
		return nil, err
	}
	return s.GetGitMirror(ctx, m.SliceID)
}

func (s *GitMirrorStore) DeleteGitMirror(ctx context.Context, sliceID string) error {
	if _, _, hasGuard := storage.ExpectedAccountRefFrom(ctx); hasGuard {
		return execInTx(ctx, s.db, func(tx *sql.Tx) error {
			if err := verifyExpectedAccountRefFromContextTx(ctx, tx, s.db, ""); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `delete from slice_git_mirrors where slice_id = $1`, strings.TrimSpace(sliceID))
			return err
		})
	}
	_, err := s.db.ExecContext(ctx, `delete from slice_git_mirrors where slice_id = $1`, strings.TrimSpace(sliceID))
	return err
}

func (s *GitMirrorStore) ListGitMirrors(ctx context.Context) ([]storage.GitMirror, error) {
	return s.listMirrors(ctx, "")
}

func (s *GitMirrorStore) ListFailedPushMirrors(ctx context.Context, subjectID string) ([]storage.GitMirror, error) {
	return s.listMirrors(ctx, ` where slices.archived_at is null and m.mode = 'push'
        and m.paused = false and m.last_error <> '' and exists (
          select 1 from account_memberships am
          where am.account_id = accounts.id and am.subject_id = $1 and am.role in ('owner','admin')
        )`, subjectID)
}

func (s *GitMirrorStore) listMirrors(ctx context.Context, filter string, args ...any) ([]storage.GitMirror, error) {
	rows, err := s.db.QueryContext(ctx, `select `+gitMirrorColumns+gitMirrorFrom+filter+` order by accounts.slug, slices.slug`, args...)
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
	inSQL, inArgs := inClauseStrings(2, sliceIDs)
	args := append([]any{now}, inArgs...)
	_, err := s.db.ExecContext(ctx, `
		update slice_git_mirrors set pending_seq = pending_seq + 1,
			next_attempt_at = case when $1 then now() else next_attempt_at end,
			failures = case when $1 then 0 else failures end,
			alert_dismissed_reason = case when $1 then '' else alert_dismissed_reason end,
			alert_dismissed_at = case when $1 then null else alert_dismissed_at end
		where slice_id in (`+inSQL+`)
	`, args...)
	return err
}

func (s *GitMirrorStore) ClaimDueGitMirrors(ctx context.Context, limit int, lease time.Duration) ([]storage.GitMirror, error) {
	if limit <= 0 {
		limit = 10
	}
	now := time.Now().UTC()
	leaseUntil := now.Add(lease)
	ids, err := inTx(ctx, s.db, func(tx *sql.Tx) ([]string, error) {
		ids, err := querySlice(ctx, tx, scanString, `
			select m.slice_id
			from slice_git_mirrors m
			where m.paused = false and m.pending_seq > m.pushed_seq and m.next_attempt_at <= $2
				and (m.lease_until is null or m.lease_until < $2)
				and exists (
					select 1 from slices s
					where s.id = m.slice_id and s.deleted_at is null and s.archived_at is null
				)
			order by m.next_attempt_at
			limit $1
			for update skip locked
		`, limit, now)
		if err != nil || len(ids) == 0 {
			return nil, err
		}
		inSQL, inArgs := inClauseStrings(2, ids)
		updArgs := append([]any{leaseUntil}, inArgs...)
		if _, err := tx.ExecContext(ctx, `
			update slice_git_mirrors set lease_until = $1 where slice_id in (`+inSQL+`)
		`, updArgs...); err != nil {
			return nil, err
		}
		return ids, nil
	})
	if err != nil {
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
				alert_dismissed_reason = '', alert_dismissed_at = null,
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

func (s *GitMirrorStore) SetGitMirrorPaused(ctx context.Context, sliceID string, paused bool) (*storage.GitMirror, error) {
	sliceID = strings.TrimSpace(sliceID)
	var (
		res sql.Result
		err error
	)
	if paused {
		res, err = s.db.ExecContext(ctx, `
			update slice_git_mirrors
			set paused = true, lease_until = null, updated_at = now()
			where slice_id = $1
		`, sliceID)
	} else {
		res, err = s.db.ExecContext(ctx, `
			update slice_git_mirrors
			set paused = false,
				alert_dismissed_reason = '',
				alert_dismissed_at = null,
				pending_seq = pending_seq + 1,
				next_attempt_at = now(),
				failures = 0,
				lease_until = null,
				updated_at = now()
			where slice_id = $1
		`, sliceID)
	}
	if err != nil {
		return nil, err
	}
	if affected, aErr := res.RowsAffected(); aErr == nil && affected == 0 {
		return nil, storage.ErrNotFound
	}
	return s.GetGitMirror(ctx, sliceID)
}

func (s *GitMirrorStore) DismissGitMirrorAlert(ctx context.Context, sliceID, reason string) (*storage.GitMirror, error) {
	sliceID = strings.TrimSpace(sliceID)
	reason = strings.TrimSpace(reason)
	var dismissedAt any
	if reason != "" {
		dismissedAt = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `
		update slice_git_mirrors
		set alert_dismissed_reason = $2,
			alert_dismissed_at = $3,
			updated_at = now()
		where slice_id = $1
	`, sliceID, reason, dismissedAt)
	if err != nil {
		return nil, err
	}
	if affected, aErr := res.RowsAffected(); aErr == nil && affected == 0 {
		return nil, storage.ErrNotFound
	}
	return s.GetGitMirror(ctx, sliceID)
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
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var mirrorExists bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from slice_git_mirrors where slice_id = $1)`, sliceID).Scan(&mirrorExists); err != nil {
			return err
		}
		if !mirrorExists {
			return nil
		}
		var existingPatchset string
		err := tx.QueryRowContext(ctx, `
			select patchset_id from git_mirror_changeset_refs where slice_id = $1 and changeset_id = $2 for update
		`, sliceID, changesetID).Scan(&existingPatchset)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = tx.ExecContext(ctx, `
				insert into git_mirror_changeset_refs(
					slice_id, changeset_id, patchset_id, action, pending_seq, pushed_seq, next_attempt_at, updated_at
				)
				values ($1, $2, $3, $4, 1, 0, now(), now())
			`, sliceID, changesetID, patchsetID, action)
			return err
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			update git_mirror_changeset_refs set
				patchset_id = case when $3 <> '' then $3 else patchset_id end,
				action = $4,
				pending_seq = pending_seq + 1,
				next_attempt_at = now(),
				failures = 0,
				updated_at = now()
			where slice_id = $1 and changeset_id = $2
		`, sliceID, changesetID, patchsetID, action)
		return err
	})
}

func (s *GitMirrorStore) ClaimDueChangesetMirrors(ctx context.Context, limit int, lease time.Duration) ([]storage.GitMirrorChangesetTask, error) {
	if limit <= 0 {
		limit = 10
	}
	now := time.Now().UTC()
	leaseUntil := now.Add(lease)
	return inTx(ctx, s.db, func(tx *sql.Tx) ([]storage.GitMirrorChangesetTask, error) {
		type key struct {
			sliceID     string
			changesetID string
		}
		keys, err := querySlice(ctx, tx, func(rows *sql.Rows) (key, error) {
			var k key
			err := rows.Scan(&k.sliceID, &k.changesetID)
			return k, err
		}, `
			select t.slice_id, t.changeset_id
			from git_mirror_changeset_refs t
			where t.pending_seq > t.pushed_seq and t.next_attempt_at <= $2
				and (t.lease_until is null or t.lease_until < $2)
				and exists (
					select 1
					from slice_git_mirrors m
					join slices s on s.id = m.slice_id
					where m.slice_id = t.slice_id and m.paused = false and s.deleted_at is null and s.archived_at is null
				)
			order by t.next_attempt_at, t.slice_id, t.changeset_id
			limit $1
			for update skip locked
		`, limit, now)
		if err != nil || len(keys) == 0 {
			return nil, err
		}
		out := make([]storage.GitMirrorChangesetTask, 0, len(keys))
		for _, k := range keys {
			if _, err := tx.ExecContext(ctx, `
				update git_mirror_changeset_refs
				set lease_until = $3, updated_at = $4
				where slice_id = $1 and changeset_id = $2
			`, k.sliceID, k.changesetID, leaseUntil, now); err != nil {
				return nil, err
			}
			t, err := scanGitMirrorChangesetTask(tx.QueryRowContext(ctx, `
				select t.slice_id, a.slug, s.slug, t.changeset_id, t.patchset_id, t.action, t.ref,
					t.pending_seq, t.pushed_seq, t.next_attempt_at, t.lease_until, t.failures,
					t.last_git_sha, t.last_patchset_id, coalesce(t.last_error, ''),
					t.pr_number, t.pr_url, t.pr_state, t.pr_merge_commit_sha, t.updated_at
				from git_mirror_changeset_refs t
				join slices s on s.id = t.slice_id
				join accounts a on a.id = s.account_id
				where t.slice_id = $1 and t.changeset_id = $2
			`, k.sliceID, k.changesetID))
			if err != nil {
				return nil, err
			}
			out = append(out, *t)
		}
		return out, nil
	})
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

func (s *GitMirrorStore) RenewChangesetMirrorLease(ctx context.Context, sliceID, changesetID string, lease time.Duration) error {
	leaseUntil := time.Now().UTC().Add(lease)
	_, err := s.db.ExecContext(ctx, `
		update git_mirror_changeset_refs
		set lease_until = $3
		where slice_id = $1 and changeset_id = $2 and lease_until is not null
	`, strings.TrimSpace(sliceID), strings.TrimSpace(changesetID), leaseUntil)
	return err
}

func (s *GitMirrorStore) ResetPendingChangesetMirrors(ctx context.Context, sliceID string) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		update git_mirror_changeset_refs
		set next_attempt_at = $2,
			failures = 0,
			lease_until = null,
			updated_at = $2
		where slice_id = $1 and pending_seq > pushed_seq
	`, strings.TrimSpace(sliceID), now)
	return err
}

func (s *GitMirrorStore) ListChangesetMirrors(ctx context.Context, sliceID string) ([]storage.GitMirrorChangesetTask, error) {
	rows, err := s.db.QueryContext(ctx, `
		select t.slice_id, a.slug, s.slug, t.changeset_id, t.patchset_id, t.action, t.ref,
			t.pending_seq, t.pushed_seq, t.next_attempt_at, t.lease_until, t.failures,
			t.last_git_sha, t.last_patchset_id, coalesce(t.last_error, ''),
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
			t.last_git_sha, t.last_patchset_id, coalesce(t.last_error, ''),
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
	inSQL, inArgs := inClauseStrings(1, changesetIDs)
	rows, err := s.db.QueryContext(ctx, `
		select
			t.slice_id, a.slug, s.slug, t.changeset_id, t.patchset_id, t.action, t.ref,
			t.pending_seq, t.pushed_seq, t.next_attempt_at, t.lease_until, t.failures,
			t.last_git_sha, t.last_patchset_id, coalesce(t.last_error, ''),
			t.pr_number, t.pr_url, t.pr_state, t.pr_merge_commit_sha, t.updated_at
		from git_mirror_changeset_refs t
		join slices s on s.id = t.slice_id and s.deleted_at is null
		join accounts a on a.id = s.account_id
		where t.changeset_id in (`+inSQL+`)
		order by t.changeset_id, t.updated_at desc
	`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		t, err := scanGitMirrorChangesetTask(rows)
		if err != nil {
			return nil, err
		}
		if _, exists := out[t.ChangesetID]; !exists {
			out[t.ChangesetID] = *t
		}
	}
	return out, rows.Err()
}
